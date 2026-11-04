// Package main exercises a bounded owned disk through an injected filesystem.
// input: validated private ext4 descriptor, fixed hold, raw-event writer.
// output: actual ENOSPC, inode, reclamation and readback facts; no H1 verdict.
// pos: portable disk-full mechanism; Linux ownership checks stay in the adapter.
// note: synchronize README.md and DISKFULL_PLAN.md when this contract changes.
package main

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"syscall"
)

const diskLimit = uint64(128 << 20)
const reclaimSize = 512 << 10

type diskSpace struct {
	Capacity uint64 `json:"capacity"`
	Free     uint64 `json:"free"`
	Avail    uint64 `json:"available"`
	Block    uint64 `json:"block_size"`
}

func checkedSpace(s diskSpace) error {
	if s.Capacity < 112<<20 || s.Capacity > diskLimit ||
		(s.Block != 1024 && s.Block != 2048 && s.Block != 4096) ||
		s.Free > s.Capacity || s.Avail > s.Free || s.Capacity%s.Block != 0 ||
		s.Free%s.Block != 0 || s.Avail%s.Block != 0 {
		return errors.New("private filesystem space is invalid")
	}
	return nil
}

type diskInode struct {
	Device uint64 `json:"device"`
	Inode  uint64 `json:"inode"`
	Bytes  int64  `json:"bytes"`
	Blocks int64  `json:"blocks_512"`
}

type diskFile interface {
	Allocate(int64, int64) error
	Write([]byte) (int, error)
	ReadAt([]byte, int64) (int, error)
	Sync() error
	Truncate(int64) error
	Stat() (diskInode, error)
	Close() error
}

type diskFS interface {
	Space() (diskSpace, error)
	Create(string) (diskFile, error)
	Remove(string, diskInode) error
	Sync() error
}

type diskOwnedFacts struct {
	Name         string    `json:"name"`
	Identity     diskInode `json:"identity"`
	BeforeBlocks int64     `json:"before_blocks_512"`
	AfterBlocks  int64     `json:"after_blocks_512"`
	Truncated    bool      `json:"truncated"`
	Synced       bool      `json:"synced"`
	Closed       bool      `json:"closed"`
	Removed      bool      `json:"removed"`
}

type diskFaultFacts struct {
	Baseline        diskSpace      `json:"baseline"`
	Full            diskSpace      `json:"full"`
	Reclaimed       diskSpace      `json:"reclaimed"`
	Final           diskSpace      `json:"final"`
	AllocationErrno int            `json:"allocation_errno"`
	OrdinaryErrno   int            `json:"ordinary_errno"`
	OrdinaryOp      string         `json:"ordinary_op"`
	AllocatedBytes  uint64         `json:"allocated_bytes"`
	WrittenBytes    int64          `json:"readback_bytes"`
	ReadbackSHA256  string         `json:"readback_sha256"`
	Filler          diskOwnedFacts `json:"filler"`
	ExhaustionProbe diskOwnedFacts `json:"exhaustion_probe"`
	RecoveryProbe   diskOwnedFacts `json:"recovery_probe"`
}

type ownedDiskFile struct {
	file  diskFile
	facts *diskOwnedFacts
}

func createDiskFile(fs diskFS, name string, facts *diskOwnedFacts) (*ownedDiskFile, error) {
	facts.Name, facts.AfterBlocks = name, -1
	file, err := fs.Create(name)
	if err != nil {
		return nil, err
	}
	owned := &ownedDiskFile{file: file, facts: facts}
	facts.Identity, err = file.Stat()
	if err != nil || facts.Identity.Inode == 0 || facts.Identity.Device == 0 {
		return owned, errors.Join(errors.New("created inode identity unavailable"), err)
	}
	return owned, nil
}

// Every retained descriptor is truncated and closed even on a failed stage.
// Removal still checks the original inode; a replaced name is never removed.
func (f *ownedDiskFile) cleanup(fs diskFS) error {
	if f == nil || f.file == nil {
		return nil
	}
	file := f.file
	f.file = nil
	before, statErr := file.Stat()
	f.facts.BeforeBlocks = before.Blocks
	truncErr := file.Truncate(0)
	f.facts.Truncated = truncErr == nil
	syncErr := file.Sync()
	f.facts.Synced = syncErr == nil
	after, afterErr := file.Stat()
	if afterErr == nil {
		f.facts.AfterBlocks = after.Blocks
		if after.Device != f.facts.Identity.Device || after.Inode != f.facts.Identity.Inode ||
			after.Bytes != 0 || after.Blocks != 0 {
			afterErr = errors.New("truncated inode retains blocks or changed identity")
		}
	}
	closeErr := file.Close()
	f.facts.Closed = closeErr == nil
	removeErr := fs.Remove(f.facts.Name, f.facts.Identity)
	f.facts.Removed = removeErr == nil
	return errors.Join(statErr, truncErr, syncErr, afterErr, closeErr, removeErr, fs.Sync())
}

func allocateToENOSPC(file diskFile) (uint64, error) {
	step, offset := int64(1<<20), int64(0)
	for offset < int64(diskLimit) {
		if offset+step > int64(diskLimit) {
			step = 4096
		}
		if offset+step > int64(diskLimit) {
			break
		}
		err := file.Allocate(offset, step)
		if errors.Is(err, syscall.ENOSPC) && step > 4096 {
			step = 4096
			continue
		}
		if errors.Is(err, syscall.ENOSPC) {
			if err := file.Sync(); err != nil {
				return 0, err
			}
			info, err := file.Stat()
			if err != nil || info.Blocks <= 0 || uint64(info.Blocks) > diskLimit/512 {
				return 0, errors.Join(errors.New("allocated block count is invalid"), err)
			}
			return uint64(info.Blocks) * 512, nil
		}
		if err != nil {
			return 0, err
		}
		offset += step
	}
	return 0, errors.New("bounded private allocation did not reach ENOSPC")
}

func exerciseDiskFull(fs diskFS, run string, hold func() error,
	emit func(string, diskFaultFacts) error) (facts diskFaultFacts, retErr error) {
	var filler, exhaustion, recovery *ownedDiskFile
	defer func() {
		retErr = errors.Join(retErr, filler.cleanup(fs), exhaustion.cleanup(fs), recovery.cleanup(fs))
	}()
	var err error
	facts.Baseline, err = fs.Space()
	if err != nil || checkedSpace(facts.Baseline) != nil {
		return facts, errors.Join(errors.New("baseline space unavailable"), err)
	}
	if err := emit("baseline", facts); err != nil {
		return facts, err
	}
	filler, err = createDiskFile(fs, ".soak-diskfull-"+run, &facts.Filler)
	if err != nil {
		return facts, err
	}
	facts.AllocatedBytes, err = allocateToENOSPC(filler.file)
	if err != nil {
		return facts, err
	}
	facts.AllocationErrno = int(syscall.ENOSPC)
	exhaustion, err = createDiskFile(fs, ".soak-exhaustion-"+run, &facts.ExhaustionProbe)
	if errors.Is(err, syscall.ENOSPC) {
		facts.OrdinaryErrno, facts.OrdinaryOp = int(syscall.ENOSPC), "create"
	} else if err != nil {
		return facts, err
	} else {
		n, writeErr := exhaustion.file.Write(make([]byte, 4096))
		if !errors.Is(writeErr, syscall.ENOSPC) || n == 4096 {
			return facts, errors.Join(errors.New("ordinary write did not reach ENOSPC"), writeErr)
		}
		facts.OrdinaryErrno, facts.OrdinaryOp = int(syscall.ENOSPC), "write"
	}
	facts.Full, err = fs.Space()
	if err != nil || checkedSpace(facts.Full) != nil ||
		facts.Full.Capacity != facts.Baseline.Capacity || facts.Full.Free >= facts.Baseline.Free {
		return facts, errors.Join(errors.New("full space did not fall on private filesystem"), err)
	}
	if err := emit("full", facts); err != nil {
		return facts, err
	}
	if err := hold(); err != nil {
		return facts, err
	}
	if err := errors.Join(filler.cleanup(fs), exhaustion.cleanup(fs)); err != nil {
		return facts, err
	}
	facts.Reclaimed, err = fs.Space()
	if err != nil || checkedSpace(facts.Reclaimed) != nil ||
		facts.Reclaimed.Capacity != facts.Baseline.Capacity || facts.Reclaimed.Free <= facts.Full.Free {
		return facts, errors.Join(errors.New("space did not increase after owned reclamation"), err)
	}
	if err := emit("reclaimed", facts); err != nil {
		return facts, err
	}
	recovery, err = createDiskFile(fs, ".soak-reclaim-"+run, &facts.RecoveryProbe)
	if err != nil {
		return facts, err
	}
	pattern := []byte("reclaim:" + run + "\n")
	payload := bytes.Repeat(pattern, reclaimSize/len(pattern)+1)[:reclaimSize]
	facts.WrittenBytes, err = io.Copy(recovery.file, bytes.NewReader(payload))
	if err != nil || facts.WrittenBytes != reclaimSize {
		return facts, errors.Join(errors.New("recovery write incomplete"), err)
	}
	if err := recovery.file.Sync(); err != nil {
		return facts, err
	}
	actual := make([]byte, reclaimSize)
	n, err := recovery.file.ReadAt(actual, 0)
	if err != nil || n != reclaimSize || !bytes.Equal(actual, payload) {
		return facts, errors.Join(errors.New("recovery readback differs"), err)
	}
	facts.ReadbackSHA256 = fmt.Sprintf("%x", sha256.Sum256(actual))
	if err := recovery.cleanup(fs); err != nil {
		return facts, err
	}
	facts.Final, err = fs.Space()
	if err != nil || checkedSpace(facts.Final) != nil || facts.Final.Capacity != facts.Baseline.Capacity {
		return facts, errors.Join(errors.New("final space unavailable"), err)
	}
	return facts, emit("complete", facts)
}
