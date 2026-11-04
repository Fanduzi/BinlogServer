package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"
	"time"
)

func emit(prefix string, value any) {
	data, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	fmt.Printf("%s %s\n", prefix, data)
}

func exercise(result map[string]any) (retErr error) {
	raw, err := os.ReadFile("/proc/cmdline")
	if err != nil {
		return err
	}
	run := ""
	for _, field := range strings.Fields(string(raw)) {
		if strings.HasPrefix(field, "soak_run=") {
			run = strings.TrimPrefix(field, "soak_run=")
		}
	}
	serial, err := os.ReadFile("/sys/block/vda/serial")
	if err != nil || len(run) != 6 ||
		strings.Trim(string(serial), "\x00 \n") != "soak-"+run+"-r" {
		return errors.New("not the owned private VM root device")
	}
	var root syscall.Statfs_t
	if err := syscall.Statfs("/", &root); err != nil || root.Flags&1 == 0 {
		return errors.New("owned VM root must be read-only")
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return err
	}
	result["run"] = run
	result["boot_id"] = strings.TrimSpace(string(boot))
	start := time.Now()
	wall := start.UnixNano()
	setOffset := func(offset time.Duration) error {
		target := wall + time.Since(start).Nanoseconds() + int64(offset)
		tv := syscall.NsecToTimeval(target)
		return syscall.Settimeofday(&tv)
	}
	defer func() { retErr = errors.Join(retErr, setOffset(0)) }()
	for _, step := range []struct {
		name   string
		offset time.Duration
		hold   time.Duration
	}{
		{"baseline", 0, 4 * time.Second},
		{"forward", 300 * time.Second, 6 * time.Second},
		{"backward", -300 * time.Second, 6 * time.Second},
		{"restored", 0, 4 * time.Second},
	} {
		if step.name != "baseline" {
			if err := setOffset(step.offset); err != nil {
				return err
			}
		}
		now := time.Now()
		elapsed := time.Since(start).Nanoseconds()
		actual := now.UnixNano() - wall - elapsed
		delta := actual - int64(step.offset)
		if delta < -int64(time.Second) || delta > int64(time.Second) {
			return errors.New("guest wall clock did not take the requested jump")
		}
		emit("SOAK_CLOCK_EVENT", map[string]any{
			"run": run, "stage": step.name, "wall_ns": now.UnixNano(),
			"elapsed_ns": elapsed, "offset_ns": actual,
		})
		time.Sleep(step.hold)
	}
	result["restored"] = true
	return nil
}

func main() {
	result := map[string]any{}
	err := exercise(result)
	result["passed"] = err == nil
	if err != nil {
		result["error"] = err.Error()
	}
	emit("SOAK_CLOCK_RESULT", result)
	if err != nil {
		os.Exit(1)
	}
}
