// Package main tests disk-full safety without writing any host filesystem.
// input: in-memory descriptor adapter and injected allocation/cleanup failures.
// output: bounded-ENOSPC, retained cleanup-error and exact readback assertions.
// pos: portable tests at diskfull_core.go's internal filesystem seam.
// note: keep failure variants and README.md synchronized with the mechanism.
package main

import (
	"errors"
	"io"
	"reflect"
	"strings"
	"syscall"
	"testing"
)

type fakeDisk struct {
	t             *testing.T
	fail          string
	files         map[string]*fakeDiskFile
	all           []*fakeDiskFile
	next          uint64
	full          bool
	spaceOverride *diskSpace
}

type fakeDiskFile struct {
	fs     *fakeDisk
	name   string
	inode  uint64
	blocks int64
	size   int64
	data   []byte
	closed bool
}

func newFakeDisk(t *testing.T, fail string) *fakeDisk {
	return &fakeDisk{t: t, fail: fail, files: map[string]*fakeDiskFile{}, next: 20}
}
func (fs *fakeDisk) Space() (diskSpace, error) {
	if fs.spaceOverride != nil {
		return *fs.spaceOverride, nil
	}
	used := uint64(0)
	for _, f := range fs.files {
		used += uint64(f.blocks) * 512
	}
	free := uint64(120 << 20)
	if used <= free {
		free -= used
	} else {
		free = 0
	}
	if fs.full && fs.fail == "free-not-reclaimed" {
		free = 0
	}
	return diskSpace{124 << 20, free, free, 4096}, nil
}
func (fs *fakeDisk) Create(name string) (diskFile, error) {
	if _, exists := fs.files[name]; exists {
		return nil, syscall.EEXIST
	}
	if strings.Contains(name, "exhaustion") && fs.fail == "ordinary-create-enospc" {
		return nil, syscall.ENOSPC
	}
	fs.next++
	file := &fakeDiskFile{fs: fs, name: name, inode: fs.next}
	fs.files[name] = file
	fs.all = append(fs.all, file)
	return file, nil
}
func (fs *fakeDisk) Remove(name string, expected diskInode) error {
	file, exists := fs.files[name]
	if !exists || expected.Device != 9 || expected.Inode != file.inode || !file.closed {
		return errors.New("remove without retained identity or close")
	}
	if fs.fail == "remove" {
		return syscall.EIO
	}
	delete(fs.files, name)
	return nil
}
func (fs *fakeDisk) Sync() error {
	if fs.fail == "directory-sync" {
		return syscall.EIO
	}
	return nil
}
func (f *fakeDiskFile) Allocate(offset, size int64) error {
	if offset < 0 || size <= 0 || uint64(offset+size) > diskLimit {
		f.fs.t.Fatalf("unbounded allocation: %d %d", offset, size)
	}
	if f.fs.fail == "allocation-io" {
		return syscall.EIO
	}
	if offset+size > 120<<20 && f.fs.fail != "no-enospc" {
		f.fs.full = true
		return syscall.ENOSPC
	}
	f.size, f.blocks = offset+size, (offset+size)/512
	return nil
}
func (f *fakeDiskFile) Write(data []byte) (int, error) {
	if strings.Contains(f.name, "exhaustion") {
		if f.fs.fail == "ordinary-write-success" {
			return len(data), nil
		}
		return 0, syscall.ENOSPC
	}
	if f.fs.fail == "short-recovery-write" {
		return 0, nil
	}
	f.data = append(f.data, data...)
	f.size = int64(len(f.data))
	f.blocks = ((f.size + 4095) / 4096) * 8
	return len(data), nil
}
func (f *fakeDiskFile) ReadAt(data []byte, off int64) (int, error) {
	if off != 0 {
		return 0, syscall.EINVAL
	}
	n := copy(data, f.data)
	if f.fs.fail == "corrupt-readback" && n > 0 {
		data[0] ^= 1
	}
	if n != len(data) {
		return n, io.EOF
	}
	return n, nil
}
func (f *fakeDiskFile) Sync() error {
	if f.fs.fail == "file-sync" {
		return syscall.EIO
	}
	return nil
}
func (f *fakeDiskFile) Truncate(size int64) error {
	if size != 0 {
		f.fs.t.Fatal("cleanup may only truncate to zero")
	}
	if f.fs.fail == "truncate" {
		return syscall.EIO
	}
	f.size, f.data = 0, nil
	if f.fs.fail != "blocks-retained" {
		f.blocks = 0
	}
	return nil
}
func (f *fakeDiskFile) Stat() (diskInode, error) {
	if f.fs.fail == "stat" {
		return diskInode{}, syscall.EIO
	}
	return diskInode{9, f.inode, f.size, f.blocks}, nil
}
func (f *fakeDiskFile) Close() error {
	f.closed = true
	if f.fs.fail == "close" {
		return syscall.EIO
	}
	return nil
}

func TestDiskFullReclaimsHeldInodesAndActuallyReadsBack(t *testing.T) {
	for _, variant := range []string{"", "ordinary-create-enospc"} {
		fs := newFakeDisk(t, variant)
		stages := []string{}
		facts, err := exerciseDiskFull(fs, "df0001", func() error {
			if !fs.full {
				t.Fatal("plateau began before actual ENOSPC")
			}
			return nil
		}, func(stage string, facts diskFaultFacts) error {
			stages = append(stages, stage)
			return nil
		})
		if err != nil || !reflect.DeepEqual(stages, []string{"baseline", "full", "reclaimed", "complete"}) {
			t.Fatalf("sequence=%v err=%v", stages, err)
		}
		if facts.AllocationErrno != 28 || facts.OrdinaryErrno != 28 ||
			facts.AllocatedBytes != 120<<20 || facts.Filler.BeforeBlocks*512 != 120<<20 ||
			facts.Filler.AfterBlocks != 0 || !facts.Filler.Truncated || !facts.Filler.Synced ||
			!facts.Filler.Closed || !facts.Filler.Removed || len(fs.files) != 0 {
			t.Fatalf("filler was not fully deallocated: %+v", facts)
		}
		if facts.WrittenBytes != reclaimSize || len(facts.ReadbackSHA256) != 64 ||
			facts.Final != facts.Baseline || !facts.RecoveryProbe.Removed {
			t.Fatalf("fresh readback/reclamation incomplete: %+v", facts)
		}
	}
}

func TestDiskFullRejectsEveryIncompleteFailurePathAndClosesDescriptors(t *testing.T) {
	for _, variant := range []string{"allocation-io", "no-enospc", "ordinary-write-success",
		"truncate", "blocks-retained", "file-sync", "close", "remove", "stat",
		"directory-sync", "free-not-reclaimed", "short-recovery-write", "corrupt-readback",
		"hold", "emit"} {
		t.Run(variant, func(t *testing.T) {
			fs := newFakeDisk(t, variant)
			_, err := exerciseDiskFull(fs, "df0001", func() error {
				if variant == "hold" {
					return errors.New("hold failed")
				}
				return nil
			}, func(stage string, facts diskFaultFacts) error {
				if variant == "emit" && stage == "full" {
					return errors.New("console failed")
				}
				return nil
			})
			if err == nil {
				t.Fatalf("unsafe variant accepted: %s", variant)
			}
			for _, file := range fs.all {
				if !file.closed {
					t.Fatalf("owned descriptor leaked: %s", file.name)
				}
			}
		})
	}
}

func TestDiskFullRefusesUnboundedOrMalformedSpaceBeforeCreatingAnyFile(t *testing.T) {
	for _, space := range []diskSpace{
		{1 << 40, 10, 10, 4096}, {128 << 20, 1 << 40, 0, 4096},
		{128 << 20, 4096, 8192, 4096}, {128 << 20, 1, 1, 4096},
		{128 << 20, 4096, 4096, 0}, {128 << 20, 4096, 4096, 8192},
	} {
		fs := newFakeDisk(t, "")
		fs.spaceOverride = &space
		_, err := exerciseDiskFull(fs, "df0001", func() error { return nil },
			func(string, diskFaultFacts) error { return nil })
		if err == nil || len(fs.all) != 0 {
			t.Fatalf("invalid space accepted: %+v", space)
		}
	}
}

func TestDiskFullNeverUnlinksAReplacedName(t *testing.T) {
	fs := newFakeDisk(t, "")
	name := ".soak-diskfull-df0001"
	foreign := &fakeDiskFile{fs: fs, name: name, inode: 999, data: []byte("foreign"), blocks: 8}
	_, err := exerciseDiskFull(fs, "df0001", func() error {
		fs.files[name] = foreign
		return nil
	}, func(string, diskFaultFacts) error { return nil })
	if err == nil || fs.files[name] != foreign || foreign.closed ||
		string(foreign.data) != "foreign" || foreign.blocks != 8 {
		t.Fatalf("replaced name was touched: err=%v file=%+v", err, foreign)
	}
}

func TestDiskFullNeverTouchesAPreexistingFile(t *testing.T) {
	fs := newFakeDisk(t, "")
	name := ".soak-diskfull-df0001"
	foreign := &fakeDiskFile{fs: fs, name: name, inode: 999, data: []byte("foreign"), blocks: 8}
	fs.files[name] = foreign
	_, err := exerciseDiskFull(fs, "df0001", func() error { return nil },
		func(string, diskFaultFacts) error { return nil })
	if !errors.Is(err, syscall.EEXIST) || len(fs.all) != 0 || foreign.closed ||
		string(foreign.data) != "foreign" || foreign.blocks != 8 {
		t.Fatalf("existing file was touched: err=%v file=%+v", err, foreign)
	}
}
