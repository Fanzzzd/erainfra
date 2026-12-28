//go:build linux

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
)

const (
	procSysRoot    = "/proc/sys"
	sysfsRoot      = "/sys"
	thpEnabledPath = "/sys/kernel/mm/transparent_hugepage/enabled"
)

type sysctlSetting struct {
	key   string
	value string
}

// guestNetSysctls tunes the guest TCP and socket defaults for short-lived CI
// workloads making many bursty connections (npm/pnpm, git, container pulls,
// cache transfers). The same entries live in
// images/ubuntu-24.04-js/sysctl-hosted-parity.conf (verified by
// tuning_linux_test.go).
var guestNetSysctls = []sysctlSetting{
	{"net.ipv4.tcp_slow_start_after_idle", "0"},
	{"net.ipv4.tcp_fastopen", "3"},
	{"net.core.somaxconn", "4096"},
	{"net.core.rmem_max", "16777216"},
	{"net.core.wmem_max", "16777216"},
	{"net.ipv4.tcp_rmem", "4096 131072 16777216"},
	{"net.ipv4.tcp_wmem", "4096 65536 16777216"},
}

type mountFunc func(source, target, fstype string, flags uintptr, data string) error

// configureGuestTuning applies best-effort boot-time VFS, memory, virtio-blk
// queue, and network tuning. Each step logs a warning on error and leaves the
// guest running with kernel defaults for whatever could not be applied.
func configureGuestTuning() {
	if err := remountRoot(unix.Mount); err != nil {
		fmt.Fprintf(os.Stderr, "runner-center-guest: remount /: %v; keeping boot VFS mount flags\n", err)
	}
	if err := configureTransparentHugepage(thpEnabledPath); err != nil {
		fmt.Fprintf(os.Stderr, "runner-center-guest: transparent hugepages: %v\n", err)
	}
	if err := configureVirtioBlkQueues(sysfsRoot); err != nil {
		fmt.Fprintf(os.Stderr, "runner-center-guest: virtio-blk queue tuning: %v\n", err)
	}
	if err := configureNetworkSysctls(procSysRoot); err != nil {
		fmt.Fprintf(os.Stderr, "runner-center-guest: network sysctl tuning: %v\n", err)
	}
}

// remountRoot updates VFS mount flags on / to skip access-time updates and
// defer timestamp writes. Passing an empty data string preserves the ext4
// superblock options passed through rootflags= (nobarrier, data=writeback,
// journal_async_commit, commit=30, noauto_da_alloc), which cannot carry VFS
// flags themselves.
// If the kernel rejects MS_LAZYTIME with EINVAL, it retries with noatime and
// nodiratime alone.
func remountRoot(mount mountFunc) error {
	baseFlags := uintptr(unix.MS_REMOUNT | unix.MS_NOATIME | unix.MS_NODIRATIME)
	err := mount("", "/", "", baseFlags|unix.MS_LAZYTIME, "")
	if err == nil {
		return nil
	}
	if errors.Is(err, unix.EINVAL) {
		return mount("", "/", "", baseFlags, "")
	}
	return err
}

// configureTransparentHugepage switches THP to madvise when the kernel exposes
// the control file. Missing sysfs files (kernels built without THP) are
// ignored without error.
func configureTransparentHugepage(path string) error {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	fields := strings.Fields(string(raw))
	if slices.Contains(fields, "[madvise]") {
		return nil
	}
	if !slices.Contains(fields, "madvise") {
		return nil
	}
	if err := writeExisting(path, "madvise\n"); err != nil {
		return fmt.Errorf("set transparent_hugepage=madvise: %w", err)
	}
	return nil
}

// configureVirtioBlkQueues tunes every virtio-blk queue under
// <sysRoot>/block/vd*/queue:
//   - scheduler=none: avoid double I/O scheduling on top of host blk-mq/io_uring
//   - add_random=0: skip entropy mixing on every block completion
//   - rq_affinity=2: complete I/O on the submitting vCPU
//   - read_ahead_kb=256: match typical sequential reads without over-reading
func configureVirtioBlkQueues(sysRoot string) error {
	queues, err := filepath.Glob(filepath.Join(sysRoot, "block", "vd*", "queue"))
	if err != nil {
		return err
	}
	var errs []error
	for _, queueDir := range queues {
		if err := setSchedulerNone(filepath.Join(queueDir, "scheduler")); err != nil {
			errs = append(errs, err)
		}
		for _, attr := range []struct {
			name  string
			value string
		}{
			{"add_random", "0"},
			{"rq_affinity", "2"},
			{"read_ahead_kb", "256"},
		} {
			path := filepath.Join(queueDir, attr.name)
			if err := writeExistingIfPresent(path, attr.value+"\n"); err != nil {
				errs = append(errs, fmt.Errorf("set %s=%s: %w", path, attr.value, err))
			}
		}
	}
	return errors.Join(errs...)
}

func setSchedulerNone(path string) error {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	fields := strings.Fields(string(raw))
	if slices.Contains(fields, "[none]") {
		return nil
	}
	if !slices.Contains(fields, "none") {
		return nil
	}
	if err := writeExisting(path, "none\n"); err != nil {
		return fmt.Errorf("set %s=none: %w", path, err)
	}
	return nil
}

func writeExistingIfPresent(path, value string) error {
	err := writeExisting(path, value)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// configureNetworkSysctls applies guestNetSysctls under procSys (normally
// /proc/sys), and enables fq + bbr when the guest kernel advertises bbr in
// net.ipv4.tcp_available_congestion_control.
func configureNetworkSysctls(procSys string) error {
	var errs []error
	for _, setting := range guestNetSysctls {
		path := sysctlPath(procSys, setting.key)
		if err := writeExisting(path, setting.value+"\n"); err != nil {
			errs = append(errs, fmt.Errorf("set %s=%s: %w", setting.key, setting.value, err))
		}
	}

	availPath := sysctlPath(procSys, "net.ipv4.tcp_available_congestion_control")
	avail, err := os.ReadFile(availPath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("read %s: %w", availPath, err))
		}
		return errors.Join(errs...)
	}
	if slices.Contains(strings.Fields(string(avail)), "bbr") {
		for _, setting := range []sysctlSetting{
			{"net.core.default_qdisc", "fq"},
			{"net.ipv4.tcp_congestion_control", "bbr"},
		} {
			path := sysctlPath(procSys, setting.key)
			if err := writeExisting(path, setting.value+"\n"); err != nil {
				errs = append(errs, fmt.Errorf("set %s=%s: %w", setting.key, setting.value, err))
			}
		}
	}
	return errors.Join(errs...)
}

func sysctlPath(procSys, key string) string {
	parts := append([]string{procSys}, strings.Split(key, ".")...)
	return filepath.Join(parts...)
}
