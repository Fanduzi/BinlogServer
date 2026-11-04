//go:build linux

// Package main runs a fixed disk-full child inside the owned private VM only.
// input: read-only boot config, owned vdb ext4 mount and fixed file names.
// output: raw bounded disk-full/reclamation facts and a real process exit.
// pos: Linux descriptor adapter for diskfull_core.go; never a host disk tool.
// note: keep README.md and DISKFULL_PLAN.md synchronized with these guards.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

type linuxDiskFS struct {
	dir    *os.File
	device uint64
	run    string
}

type linuxDiskFile struct {
	file   *os.File
	device uint64
}

func (f *linuxDiskFile) Allocate(offset, size int64) error {
	return unix.Fallocate(int(f.file.Fd()), 0, offset, size)
}
func (f *linuxDiskFile) Write(data []byte) (int, error) { return f.file.Write(data) }
func (f *linuxDiskFile) ReadAt(data []byte, off int64) (int, error) {
	return f.file.ReadAt(data, off)
}
func (f *linuxDiskFile) Sync() error               { return f.file.Sync() }
func (f *linuxDiskFile) Truncate(size int64) error { return f.file.Truncate(size) }
func (f *linuxDiskFile) Close() error              { return f.file.Close() }
func (f *linuxDiskFile) Stat() (diskInode, error) {
	var st unix.Stat_t
	err := unix.Fstat(int(f.file.Fd()), &st)
	if err != nil {
		return diskInode{}, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Dev != f.device || st.Nlink != 1 || st.Uid != 0 {
		return diskInode{}, errors.New("owned file type, device, link count or owner changed")
	}
	return diskInode{Device: st.Dev, Inode: st.Ino, Bytes: st.Size, Blocks: st.Blocks}, nil
}

func (fs *linuxDiskFS) allowed(name string) bool {
	return name == ".soak-diskfull-"+fs.run || name == ".soak-exhaustion-"+fs.run ||
		name == ".soak-reclaim-"+fs.run
}
func (fs *linuxDiskFS) Space() (diskSpace, error) {
	var st unix.Statfs_t
	if err := unix.Fstatfs(int(fs.dir.Fd()), &st); err != nil {
		return diskSpace{}, err
	}
	if st.Type != 0xef53 || st.Bsize <= 0 || st.Blocks > diskLimit/uint64(st.Bsize) ||
		st.Bfree > st.Blocks || st.Bavail > st.Bfree {
		return diskSpace{}, errors.New("descriptor is not a bounded private ext4 filesystem")
	}
	block := uint64(st.Bsize)
	s := diskSpace{Capacity: st.Blocks * block, Free: st.Bfree * block,
		Avail: st.Bavail * block, Block: block}
	return s, checkedSpace(s)
}
func (fs *linuxDiskFS) Create(name string) (diskFile, error) {
	if !fs.allowed(name) {
		return nil, errors.New("refusing a non-owned test name")
	}
	fd, err := unix.Openat(int(fs.dir.Fd()), name,
		unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_DSYNC, 0o600)
	if err != nil {
		return nil, err
	}
	return &linuxDiskFile{file: os.NewFile(uintptr(fd), name), device: fs.device}, nil
}
func (fs *linuxDiskFS) Remove(name string, expected diskInode) error {
	if !fs.allowed(name) || expected.Device != fs.device || expected.Inode == 0 {
		return errors.New("refusing removal without owned inode identity")
	}
	var st unix.Stat_t
	if err := unix.Fstatat(int(fs.dir.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Dev != expected.Device ||
		st.Ino != expected.Inode || st.Nlink != 1 || st.Uid != 0 {
		return errors.New("owned removal name was replaced")
	}
	return unix.Unlinkat(int(fs.dir.Fd()), name, 0)
}
func (fs *linuxDiskFS) Sync() error {
	return errors.Join(fs.dir.Sync(), unix.Syncfs(int(fs.dir.Fd())))
}

type diskContext struct {
	Run        string `json:"run"`
	BootID     string `json:"boot_id"`
	RootSerial string `json:"root_serial"`
	ASerial    string `json:"a_serial"`
	BSerial    string `json:"b_serial"`
	Device     uint64 `json:"device"`
}

func ownedBlock(run, letter, suffix string) (uint64, string, error) {
	raw, err := os.ReadFile("/sys/block/vd" + letter + "/serial")
	serial := strings.Trim(string(raw), "\x00 \t\n")
	if err != nil || serial != "soak-"+run+"-"+suffix {
		return 0, serial, errors.Join(errors.New("block serial does not match run"), err)
	}
	var st unix.Stat_t
	if err := unix.Stat("/dev/vd"+letter, &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFBLK {
		return 0, serial, errors.Join(errors.New("owned block node unavailable"), err)
	}
	if suffix != "r" {
		raw, err := os.ReadFile("/sys/block/vd" + letter + "/size")
		sectors, parseErr := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64)
		if err != nil || parseErr != nil || sectors != diskLimit/512 {
			return 0, serial, errors.Join(errors.New("owned block capacity is not 128MiB"), err, parseErr)
		}
		file, err := os.Open("/dev/vd" + letter)
		if err != nil {
			return 0, serial, err
		}
		super := make([]byte, 256)
		_, readErr := file.ReadAt(super, 1024)
		closeErr := file.Close()
		if readErr != nil || closeErr != nil {
			return 0, serial, errors.Join(readErr, closeErr)
		}
		label := strings.TrimRight(string(super[120:136]), "\x00")
		if super[56] != 0x53 || super[57] != 0xef ||
			label != "SOAK-"+run+"-"+strings.ToUpper(suffix) {
			return 0, serial, errors.New("owned block ext4 label does not match run")
		}
	}
	return st.Rdev, serial, nil
}

func emitDiskRecord(ctx diskContext, stage string, facts diskFaultFacts, runErr error) error {
	var mono unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC_RAW, &mono); err != nil {
		return err
	}
	message := ""
	if runErr != nil {
		message = runErr.Error()
	}
	record := struct {
		diskContext
		Stage  string         `json:"stage"`
		MonoNS int64          `json:"monotonic_ns"`
		WallNS int64          `json:"realtime_ns"`
		Facts  diskFaultFacts `json:"facts"`
		Error  string         `json:"error"`
	}{ctx, stage, mono.Nano(), time.Now().UnixNano(), facts, message}
	raw, err := json.Marshal(record)
	if err != nil {
		return err
	}
	prefix := "SOAK_DISKFULL_EVENT"
	if stage == "result" {
		prefix = "SOAK_DISKFULL_RESULT"
	}
	_, err = fmt.Fprintf(os.Stdout, "%s %s\n", prefix, raw)
	return err
}

func runDiskProbe(ctx *diskContext) (facts diskFaultFacts, retErr error) {
	cfg, err := loadAgentConfig("/etc/soak/agent.json")
	if err != nil || cfg.Fault != "diskfull" {
		return facts, errors.Join(errors.New("diskfull boot selection is required"), err)
	}
	ctx.Run = cfg.Run
	raw, err := os.ReadFile("/proc/cmdline")
	if err != nil || !cmdlineHasRun(string(raw), cfg.Run) {
		return facts, errors.Join(errors.New("cmdline run differs from diskfull config"), err)
	}
	raw, err = os.ReadFile("/proc/sys/kernel/random/boot_id")
	ctx.BootID = strings.TrimSpace(string(raw))
	if err != nil || !validBootID(ctx.BootID) {
		return facts, errors.Join(errors.New("boot identity unavailable"), err)
	}
	var root unix.Statfs_t
	if err := unix.Statfs("/", &root); err != nil || root.Flags&1 == 0 {
		return facts, errors.Join(errors.New("root must be read-only"), err)
	}
	rootDev, rootSerial, err := ownedBlock(cfg.Run, "a", "r")
	ctx.RootSerial = rootSerial
	if err != nil {
		return facts, err
	}
	aDev, aSerial, err := ownedBlock(cfg.Run, "b", "a")
	ctx.Device, ctx.ASerial = aDev, aSerial
	if err != nil {
		return facts, err
	}
	bDev, bSerial, err := ownedBlock(cfg.Run, "c", "b")
	ctx.BSerial = bSerial
	if err != nil || aDev == rootDev || aDev == bDev || bDev == rootDev {
		return facts, errors.Join(errors.New("owned block devices are not distinct"), err)
	}
	fd, err := unix.Open("/data-a", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return facts, err
	}
	dir := os.NewFile(uintptr(fd), "/data-a")
	defer func() { retErr = errors.Join(retErr, dir.Close()) }()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil || st.Dev != aDev {
		return facts, errors.Join(errors.New("mount descriptor is not owned data A"), err)
	}
	markerFD, err := unix.Openat(fd, ".soak-worker-owner", unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return facts, err
	}
	marker := os.NewFile(uintptr(markerFD), "owner")
	markerStatErr := unix.Fstat(markerFD, &st)
	markerRaw, readErr := io.ReadAll(io.LimitReader(marker, 16))
	closeErr := marker.Close()
	if markerStatErr != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Dev != aDev ||
		st.Size != 7 || st.Nlink != 1 || st.Uid != 0 || string(markerRaw) != cfg.Run+"\n" {
		return facts, errors.Join(errors.New("regular owned run marker is invalid"), markerStatErr, readErr, closeErr)
	}
	if err := errors.Join(readErr, closeErr); err != nil {
		return facts, err
	}
	fs := &linuxDiskFS{dir: dir, device: aDev, run: cfg.Run}
	return exerciseDiskFull(fs, cfg.Run, func() error {
		time.Sleep(10 * time.Second)
		return nil
	}, func(stage string, current diskFaultFacts) error {
		return emitDiskRecord(*ctx, stage, current, nil)
	})
}

func main() {
	var ctx diskContext
	facts, err := runDiskProbe(&ctx)
	err = errors.Join(err, emitDiskRecord(ctx, "result", facts, err))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
