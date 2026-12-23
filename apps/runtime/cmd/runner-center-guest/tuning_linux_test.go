//go:build linux

package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestRemountRootUsesLazytimeAndFallsBackOnEINVAL(t *testing.T) {
	wantLazy := uintptr(unix.MS_REMOUNT | unix.MS_NOATIME | unix.MS_NODIRATIME | unix.MS_LAZYTIME)
	wantFallback := uintptr(unix.MS_REMOUNT | unix.MS_NOATIME | unix.MS_NODIRATIME)

	t.Run("lazytime succeeds", func(t *testing.T) {
		var calls []uintptr
		err := remountRoot(func(source, target, fstype string, flags uintptr, data string) error {
			if source != "" || target != "/" || fstype != "" || data != "" {
				t.Fatalf("unexpected mount args (%q, %q, %q, %q)", source, target, fstype, data)
			}
			calls = append(calls, flags)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(calls) != 1 || calls[0] != wantLazy {
			t.Fatalf("mount flags = %#x, want [%#x]", calls, wantLazy)
		}
	})

	t.Run("EINVAL falls back without lazytime", func(t *testing.T) {
		var calls []uintptr
		err := remountRoot(func(_, _ string, _ string, flags uintptr, _ string) error {
			calls = append(calls, flags)
			if len(calls) == 1 {
				return unix.EINVAL
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(calls) != 2 || calls[0] != wantLazy || calls[1] != wantFallback {
			t.Fatalf("mount flags = %#x, want [%#x %#x]", calls, wantLazy, wantFallback)
		}
	})

	t.Run("non-EINVAL error does not retry", func(t *testing.T) {
		calls := 0
		err := remountRoot(func(_, _, _ string, _ uintptr, _ string) error {
			calls++
			return unix.EPERM
		})
		if !errors.Is(err, unix.EPERM) || calls != 1 {
			t.Fatalf("err = %v, calls = %d; want EPERM in 1 call", err, calls)
		}
	})
}

func TestConfigureTransparentHugepage(t *testing.T) {
	t.Run("missing file is a no-op", func(t *testing.T) {
		if err := configureTransparentHugepage(filepath.Join(t.TempDir(), "enabled")); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("switches always to madvise", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "enabled")
		if err := os.WriteFile(path, []byte("[always] madvise never\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := configureTransparentHugepage(path); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != "madvise\n" {
			t.Fatalf("thp enabled = %q, want %q", got, "madvise\n")
		}
	})

	t.Run("already madvise skips write", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "enabled")
		orig := "always [madvise] never\n"
		if err := os.WriteFile(path, []byte(orig), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := configureTransparentHugepage(path); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != orig {
			t.Fatalf("thp enabled rewritten to %q, want untouched %q", got, orig)
		}
	})
}

func TestConfigureVirtioBlkQueues(t *testing.T) {
	sysRoot := t.TempDir()
	// vda offers mq-deadline and none; vdb is already [none]; vdc lacks none;
	// sda is not a virtio-blk device and must be untouched.
	devices := map[string]map[string]string{
		"vda": {
			"scheduler":     "[mq-deadline] kyber none\n",
			"add_random":    "1\n",
			"rq_affinity":   "1\n",
			"read_ahead_kb": "128\n",
		},
		"vdb": {
			"scheduler":     "[none]\n",
			"add_random":    "1\n",
			"rq_affinity":   "1\n",
			"read_ahead_kb": "128\n",
		},
		"vdc": {
			"scheduler":     "[mq-deadline] kyber\n",
			"rq_affinity":   "1\n",
			"read_ahead_kb": "128\n",
		},
		"sda": {
			"scheduler":     "[mq-deadline] none\n",
			"add_random":    "1\n",
			"rq_affinity":   "1\n",
			"read_ahead_kb": "128\n",
		},
	}
	for dev, files := range devices {
		qDir := filepath.Join(sysRoot, "block", dev, "queue")
		if err := os.MkdirAll(qDir, 0o755); err != nil {
			t.Fatal(err)
		}
		for name, content := range files {
			if err := os.WriteFile(filepath.Join(qDir, name), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}

	if err := configureVirtioBlkQueues(sysRoot); err != nil {
		t.Fatal(err)
	}

	assertFile := func(dev, name, want string) {
		t.Helper()
		got, err := os.ReadFile(filepath.Join(sysRoot, "block", dev, "queue", name))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want {
			t.Errorf("%s/queue/%s = %q, want %q", dev, name, got, want)
		}
	}

	assertFile("vda", "scheduler", "none\n")
	assertFile("vda", "add_random", "0\n")
	assertFile("vda", "rq_affinity", "2\n")
	assertFile("vda", "read_ahead_kb", "256\n")

	assertFile("vdb", "scheduler", "[none]\n")
	assertFile("vdb", "add_random", "0\n")
	assertFile("vdb", "rq_affinity", "2\n")
	assertFile("vdb", "read_ahead_kb", "256\n")

	// vdc has no "none" scheduler and no add_random; scheduler stays untouched
	// while remaining tunables apply cleanly.
	assertFile("vdc", "scheduler", "[mq-deadline] kyber\n")
	assertFile("vdc", "rq_affinity", "2\n")
	assertFile("vdc", "read_ahead_kb", "256\n")

	// Non-virtio device sda is untouched.
	assertFile("sda", "scheduler", "[mq-deadline] none\n")
	assertFile("sda", "add_random", "1\n")
	assertFile("sda", "rq_affinity", "1\n")
	assertFile("sda", "read_ahead_kb", "128\n")
}

func TestConfigureNetworkSysctlsWithAndWithoutBBR(t *testing.T) {
	setupProcSys := func(t *testing.T, availableCC string) string {
		t.Helper()
		procSys := t.TempDir()
		keys := []string{
			"net.ipv4.tcp_slow_start_after_idle",
			"net.ipv4.tcp_fastopen",
			"net.core.somaxconn",
			"net.core.rmem_max",
			"net.core.wmem_max",
			"net.ipv4.tcp_rmem",
			"net.ipv4.tcp_wmem",
			"net.core.default_qdisc",
			"net.ipv4.tcp_congestion_control",
		}
		for _, key := range keys {
			p := sysctlPath(procSys, key)
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte("default\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if availableCC != "" {
			availPath := sysctlPath(procSys, "net.ipv4.tcp_available_congestion_control")
			if err := os.WriteFile(availPath, []byte(availableCC+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return procSys
	}

	readKey := func(t *testing.T, procSys, key string) string {
		t.Helper()
		got, err := os.ReadFile(sysctlPath(procSys, key))
		if err != nil {
			t.Fatal(err)
		}
		return string(got)
	}

	t.Run("bbr available enables fq and bbr", func(t *testing.T) {
		procSys := setupProcSys(t, "reno cubic bbr")
		if err := configureNetworkSysctls(procSys); err != nil {
			t.Fatal(err)
		}
		for _, setting := range guestNetSysctls {
			if got := readKey(t, procSys, setting.key); got != setting.value+"\n" {
				t.Errorf("%s = %q, want %q", setting.key, got, setting.value+"\n")
			}
		}
		if got := readKey(t, procSys, "net.core.default_qdisc"); got != "fq\n" {
			t.Errorf("net.core.default_qdisc = %q, want %q", got, "fq\n")
		}
		if got := readKey(t, procSys, "net.ipv4.tcp_congestion_control"); got != "bbr\n" {
			t.Errorf("net.ipv4.tcp_congestion_control = %q, want %q", got, "bbr\n")
		}
	})

	t.Run("bbr absent leaves qdisc and congestion control untouched", func(t *testing.T) {
		procSys := setupProcSys(t, "reno cubic")
		if err := configureNetworkSysctls(procSys); err != nil {
			t.Fatal(err)
		}
		for _, setting := range guestNetSysctls {
			if got := readKey(t, procSys, setting.key); got != setting.value+"\n" {
				t.Errorf("%s = %q, want %q", setting.key, got, setting.value+"\n")
			}
		}
		if got := readKey(t, procSys, "net.core.default_qdisc"); got != "default\n" {
			t.Errorf("net.core.default_qdisc changed to %q without bbr", got)
		}
		if got := readKey(t, procSys, "net.ipv4.tcp_congestion_control"); got != "default\n" {
			t.Errorf("net.ipv4.tcp_congestion_control changed to %q without bbr", got)
		}
	})
}

func TestGuestNetSysctlsMatchImageSysctlParityFile(t *testing.T) {
	data, err := os.ReadFile("../../../../images/ubuntu-24.04-js/sysctl-hosted-parity.conf")
	if err != nil {
		t.Fatal(err)
	}
	confNet := map[string]string{}
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)
		if strings.HasPrefix(key, "net.") {
			confNet[key] = val
		}
	}
	for _, setting := range guestNetSysctls {
		if got, ok := confNet[setting.key]; !ok || got != setting.value {
			t.Errorf("sysctl-hosted-parity.conf %s = %q (present=%v), want %q", setting.key, got, ok, setting.value)
		}
	}
	if len(confNet) != len(guestNetSysctls) {
		t.Fatalf("sysctl-hosted-parity.conf has %d net.* entries, guestNetSysctls has %d", len(confNet), len(guestNetSysctls))
	}
}
