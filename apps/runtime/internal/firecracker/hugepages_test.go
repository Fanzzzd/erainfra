package firecracker

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestNormalizeHugePagesMode(t *testing.T) {
	valid := map[string]string{
		"":       HugePagesAuto,
		"auto":   HugePagesAuto,
		" AUTO ": HugePagesAuto,
		"2m":     HugePages2M,
		"2M":     HugePages2M,
		"off":    HugePagesOff,
		"OFF":    HugePagesOff,
	}
	for input, want := range valid {
		got, err := normalizeHugePagesMode(input)
		if err != nil || got != want {
			t.Errorf("normalizeHugePagesMode(%q) = %q, %v; want %q, nil", input, got, err, want)
		}
	}
	for _, bad := range []string{"1g", "yes", "true", "4k", "none"} {
		if _, err := normalizeHugePagesMode(bad); err == nil {
			t.Errorf("normalizeHugePagesMode(%q) succeeded, want error", bad)
		}
	}
}

func TestReadHugePageStats(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "nr_hugepages"), []byte("4096\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "free_hugepages"), []byte("2048\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "resv_hugepages"), []byte("128\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	stats, err := readHugePageStats(dir)
	if err != nil {
		t.Fatalf("readHugePageStats() error: %v", err)
	}
	if stats.TotalPages != 4096 || stats.FreePages != 2048 || stats.ResvPages != 128 {
		t.Fatalf("readHugePageStats() = %+v, want {TotalPages:4096 FreePages:2048 ResvPages:128}", stats)
	}

	badDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(badDir, "nr_hugepages"), []byte("not-a-number\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badDir, "free_hugepages"), []byte("10\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badDir, "resv_hugepages"), []byte("0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readHugePageStats(badDir); err == nil {
		t.Fatal("readHugePageStats() accepted non-numeric nr_hugepages")
	}

	missingResvDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(missingResvDir, "nr_hugepages"), []byte("10\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(missingResvDir, "free_hugepages"), []byte("10\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readHugePageStats(missingResvDir); err == nil {
		t.Fatal("readHugePageStats() succeeded without resv_hugepages")
	}
}

func TestReadHugePageStatsReadsResvBeforeFree(t *testing.T) {
	// Simulate an external consumer that holds 256 reserved pages out of 1024
	// total (true usable free = 768) and faults all 256 pages right after the
	// first counter read (dropping both free_hugepages and resv_hugepages from
	// 1024/256 to 768/0). Reading resv_hugepages before free_hugepages must
	// never overestimate usable free pages (> 768).
	freePages := int64(1024)
	resvPages := int64(256)
	var readOrder []string
	faulted := false

	stats, err := readHugePageStatsWith("/fake", func(path string) (int64, error) {
		name := filepath.Base(path)
		readOrder = append(readOrder, name)
		switch name {
		case "nr_hugepages":
			return 1024, nil
		case "resv_hugepages":
			val := resvPages
			if !faulted {
				// External consumer faults all 256 reserved pages immediately
				// after resv_hugepages is read.
				freePages -= 256
				resvPages -= 256
				faulted = true
			}
			return val, nil
		case "free_hugepages":
			val := freePages
			if !faulted {
				freePages -= 256
				resvPages -= 256
				faulted = true
			}
			return val, nil
		default:
			return 0, errors.New("unexpected file: " + name)
		}
	})
	if err != nil {
		t.Fatalf("readHugePageStatsWith() error: %v", err)
	}
	if len(readOrder) != 3 || readOrder[1] != "resv_hugepages" || readOrder[2] != "free_hugepages" {
		t.Fatalf("read order = %v, want [nr_hugepages resv_hugepages free_hugepages]", readOrder)
	}
	usableFree := max(stats.FreePages-stats.ResvPages, 0)
	if usableFree > 768 {
		t.Fatalf("usableFree = %d (free=%d resv=%d), overestimated true 768", usableFree, stats.FreePages, stats.ResvPages)
	}
}

func TestHugePagePoolAutoPreventsMAPNoReserveOvercommit(t *testing.T) {
	// Host has 4096 static 2 MiB pages (8192 MiB). Simulate MAP_NORESERVE
	// demand paging where free_hugepages stays at 4096 even after VM1 boots.
	stats := hugePageStats{TotalPages: 4096, FreePages: 4096}
	faulted := map[int]int64{}
	pool, err := newHugePagePoolWithFaultReader(
		HugePagesAuto,
		func() (hugePageStats, error) { return stats, nil },
		func(pid int) int64 { return faulted[pid] },
	)
	if err != nil {
		t.Fatal(err)
	}

	r1, err := pool.Reserve(4096)
	if err != nil || r1 == nil {
		t.Fatalf("first 4096 MiB reserve = %v, %v; want reservation", r1, err)
	}
	if r1.Pages() != 2048 || pool.CommittedPages() != 2048 {
		t.Fatalf("committed = %d, pages = %d; want 2048", pool.CommittedPages(), r1.Pages())
	}

	r2, err := pool.Reserve(4096)
	if err != nil || r2 == nil {
		t.Fatalf("second 4096 MiB reserve = %v, %v; want reservation", r2, err)
	}
	if pool.CommittedPages() != 4096 {
		t.Fatalf("committed = %d, want 4096", pool.CommittedPages())
	}

	// Pool is now fully committed even though free_hugepages still reads 4096.
	// A third VM must NOT receive hugepages (preventing mid-job SIGBUS), and
	// in auto mode falls back cleanly to 4 KiB / THP (nil reservation, nil err).
	r3, err := pool.Reserve(2048)
	if err != nil || r3 != nil {
		t.Fatalf("overcommitted auto reserve = %v, %v; want nil, nil", r3, err)
	}

	// Release is idempotent and returns capacity once the VMM exits.
	r1.Release()
	r1.Release()
	if pool.CommittedPages() != 2048 {
		t.Fatalf("committed after idempotent release = %d, want 2048", pool.CommittedPages())
	}

	// Simulate r2 faulting all 2048 pages (free_hugepages drops to 2048) while
	// an external consumer also holds 1536 pages (free_hugepages = 512).
	r2.SetPID(200)
	faulted[200] = 2048
	stats.FreePages = 512
	r4, err := pool.Reserve(2048)
	if err != nil || r4 != nil {
		t.Fatalf("reserve when free_hugepages too low = %v, %v; want nil, nil", r4, err)
	}

	// Once external consumer frees 512 pages (free_hugepages = 1024), VM3 can
	// reserve 2048 MiB (1024 pages) because r2's 2048 pages are already faulted.
	stats.FreePages = 1024
	r5, err := pool.Reserve(2048)
	if err != nil || r5 == nil {
		t.Fatalf("reserve after free_hugepages recovery = %v, %v; want reservation", r5, err)
	}
	r2.Release()
	r5.Release()
	if pool.CommittedPages() != 0 {
		t.Fatalf("committed after all releases = %d, want 0", pool.CommittedPages())
	}
}

func TestHugePagePoolAccountsForExternalReservedAndUnfaultedTogether(t *testing.T) {
	// 1,024 total pages, 256 consumed externally -> 768 free pages.
	// Two unfaulted 512-page VMs must NOT both succeed.
	stats := hugePageStats{TotalPages: 1024, FreePages: 768, ResvPages: 0}
	faulted := map[int]int64{}
	pool, err := newHugePagePoolWithFaultReader(
		HugePagesAuto,
		func() (hugePageStats, error) { return stats, nil },
		func(pid int) int64 { return faulted[pid] },
	)
	if err != nil {
		t.Fatal(err)
	}

	r1, err := pool.Reserve(1024) // 512 pages
	if err != nil || r1 == nil {
		t.Fatalf("first 512-page reserve = %v, %v; want reservation", r1, err)
	}
	r1.SetPID(101)

	// VM1 has faulted 0 pages; 512 unfaulted + 512 new = 1024 > 768 free.
	if r2, err := pool.Reserve(1024); err != nil || r2 != nil {
		t.Fatalf("second unfaulted 512-page reserve = %v, %v; want nil, nil (SIGBUS prevention)", r2, err)
	}

	// Even if VM1 faults 200 pages (free drops from 768 to 568), remaining
	// unfaulted (312) + new (512) = 824 > 568 free -> still rejected.
	faulted[101] = 200
	stats.FreePages = 568
	if r2, err := pool.Reserve(1024); err != nil || r2 != nil {
		t.Fatalf("second 512-page reserve with partial faults = %v, %v; want nil, nil", r2, err)
	}

	// Kernel resv_hugepages also reduces usable free capacity.
	// With 568 free and 128 reserved, usableFree = 440; 312 unfaulted leaves 128 pages (256 MiB).
	stats.ResvPages = 128
	if rTooBig, err := pool.Reserve(258); err != nil || rTooBig != nil {
		t.Fatalf("reserve exceeding free-resv = %v, %v; want nil, nil", rTooBig, err)
	}
	if rTooBig, err := pool.Reserve(512); err != nil || rTooBig != nil {
		t.Fatalf("256-page reserve exceeding usableFree(440)-unfaulted(312) = %v, %v; want nil, nil", rTooBig, err)
	}
	rFit, err := pool.Reserve(256) // 128 pages -> 312 + 128 = 440 <= 440
	if err != nil || rFit == nil {
		t.Fatalf("128-page reserve fitting usableFree = %v, %v; want reservation", rFit, err)
	}

	rFit.Release()
	r1.Release()
	if pool.CommittedPages() != 0 {
		t.Fatalf("committed after release = %d, want 0", pool.CommittedPages())
	}
}

func TestHugePagePoolModesAndValidation(t *testing.T) {
	t.Run("off skips reader and returns nil", func(t *testing.T) {
		called := false
		pool, err := newHugePagePool(HugePagesOff, func() (hugePageStats, error) {
			called = true
			return hugePageStats{TotalPages: 4096, FreePages: 4096}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		res, err := pool.Reserve(4096)
		if err != nil || res != nil || called {
			t.Fatalf("off mode Reserve = %v, %v (called=%v); want nil, nil, false", res, err, called)
		}
	})

	t.Run("odd memoryMiB falls back in auto and fails in 2m", func(t *testing.T) {
		reader := func() (hugePageStats, error) { return hugePageStats{TotalPages: 4096, FreePages: 4096}, nil }
		autoPool, _ := newHugePagePool(HugePagesAuto, reader)
		if res, err := autoPool.Reserve(513); err != nil || res != nil {
			t.Fatalf("auto odd MemoryMiB = %v, %v; want nil, nil", res, err)
		}
		strictPool, _ := newHugePagePool(HugePages2M, reader)
		if res, err := strictPool.Reserve(513); err == nil || res != nil {
			t.Fatalf("2m odd MemoryMiB = %v, %v; want error", res, err)
		}
	})

	t.Run("2m fails on sysfs error or insufficient pages", func(t *testing.T) {
		errPool, _ := newHugePagePool(HugePages2M, func() (hugePageStats, error) {
			return hugePageStats{}, errors.New("no sysfs")
		})
		if _, err := errPool.Reserve(1024); err == nil {
			t.Fatal("2m mode must fail when sysfs is unreadable")
		}

		autoErrPool, _ := newHugePagePool(HugePagesAuto, func() (hugePageStats, error) {
			return hugePageStats{}, errors.New("no sysfs")
		})
		if res, err := autoErrPool.Reserve(1024); err != nil || res != nil {
			t.Fatalf("auto mode on sysfs error = %v, %v; want nil, nil", res, err)
		}

		smallPool, _ := newHugePagePool(HugePages2M, func() (hugePageStats, error) {
			return hugePageStats{TotalPages: 256, FreePages: 256}, nil
		})
		if _, err := smallPool.Reserve(1024); err == nil {
			t.Fatal("2m mode must fail when pool is smaller than MemoryMiB")
		}
	})
}

func TestHugePagePoolConcurrentSafety(t *testing.T) {
	const totalPages int64 = 1024 // 2048 MiB total -> at most 4 VMs of 512 MiB
	pool, err := newHugePagePool(HugePagesAuto, func() (hugePageStats, error) {
		return hugePageStats{TotalPages: totalPages, FreePages: totalPages}, nil
	})
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				res, reserveErr := pool.Reserve(512)
				if reserveErr != nil {
					t.Errorf("unexpected error: %v", reserveErr)
					return
				}
				if committed := pool.CommittedPages(); committed > totalPages {
					t.Errorf("committed %d exceeded totalPages %d", committed, totalPages)
				}
				if res != nil {
					res.Release()
				}
			}
		}()
	}
	wg.Wait()
	if got := pool.CommittedPages(); got != 0 {
		t.Fatalf("committed after concurrent churn = %d, want 0", got)
	}
}

func TestReleaseOnVMMExit(t *testing.T) {
	pool, err := newHugePagePool(HugePagesAuto, func() (hugePageStats, error) {
		return hugePageStats{TotalPages: 1024, FreePages: 1024}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	cpus := newCPUAllocator(cpuTopology{
		nodes: []numaNode{{id: 0, cores: []coreGroup{{cpus: []int{0, 1}}, {cpus: []int{2, 3}}}}},
	})

	t.Run("confirmed exit releases synchronously without calling waitFn", func(t *testing.T) {
		hpRes, err := pool.Reserve(512)
		if err != nil || hpRes == nil {
			t.Fatalf("Reserve(512) = %v, %v", hpRes, err)
		}
		cpuRes := cpus.Reserve(2)
		if cpuRes == nil {
			t.Fatal("cpus.Reserve(2) = nil")
		}
		waitCalled := false
		releaseOnVMMExit(true, func() error {
			waitCalled = true
			return nil
		}, hpRes.Release, cpuRes.Release)
		if waitCalled {
			t.Fatal("waitFn should not run when vmmExited is true")
		}
		if pool.CommittedPages() != 0 {
			t.Fatalf("committed = %d, want 0", pool.CommittedPages())
		}
		if next := cpus.Reserve(4); next == nil {
			t.Fatal("CPUs were not released synchronously")
		} else {
			next.Release()
		}
	})

	t.Run("unconfirmed exit holds reservations until waitFn completes", func(t *testing.T) {
		hpRes, err := pool.Reserve(512)
		if err != nil || hpRes == nil {
			t.Fatalf("Reserve(512) = %v, %v", hpRes, err)
		}
		cpuRes := cpus.Reserve(2)
		if cpuRes == nil {
			t.Fatal("cpus.Reserve(2) = nil")
		}

		vmmDone := make(chan struct{})
		released := make(chan struct{})
		releaseOnVMMExit(false, func() error {
			<-vmmDone
			return nil
		}, hpRes.Release, cpuRes.Release, func() { close(released) })

		// While the VMM is still running, both reservations must remain held.
		if pool.CommittedPages() != 256 {
			t.Fatalf("committed while VMM alive = %d, want 256", pool.CommittedPages())
		}
		if full := cpus.Reserve(4); full != nil {
			t.Fatalf("CPUs released while VMM still alive: %v", full.CPUs())
		}

		// Once the VMM finally exits, both reservations are freed (no permanent leak).
		close(vmmDone)
		select {
		case <-released:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for deferred release after VMM exit")
		}
		if pool.CommittedPages() != 0 {
			t.Fatalf("committed after delayed VMM exit = %d, want 0", pool.CommittedPages())
		}
		if full := cpus.Reserve(4); full == nil {
			t.Fatal("CPUs were not released after delayed VMM exit")
		} else {
			full.Release()
		}
	})
}
