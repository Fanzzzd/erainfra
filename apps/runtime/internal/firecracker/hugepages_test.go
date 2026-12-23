package firecracker

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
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

	stats, err := readHugePageStats(dir)
	if err != nil {
		t.Fatalf("readHugePageStats() error: %v", err)
	}
	if stats.TotalPages != 4096 || stats.FreePages != 2048 {
		t.Fatalf("readHugePageStats() = %+v, want {TotalPages:4096 FreePages:2048}", stats)
	}

	badDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(badDir, "nr_hugepages"), []byte("not-a-number\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badDir, "free_hugepages"), []byte("10\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readHugePageStats(badDir); err == nil {
		t.Fatal("readHugePageStats() accepted non-numeric nr_hugepages")
	}
}

func TestHugePagePoolAutoPreventsMAPNoReserveOvercommit(t *testing.T) {
	// Host has 4096 static 2 MiB pages (8192 MiB). Simulate MAP_NORESERVE
	// demand paging where free_hugepages stays at 4096 even after VM1 boots.
	stats := hugePageStats{TotalPages: 4096, FreePages: 4096}
	pool, err := newHugePagePool(HugePagesAuto, func() (hugePageStats, error) { return stats, nil })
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

	// External consumer reduces free_hugepages below what VM3 needs.
	stats.FreePages = 512
	r4, err := pool.Reserve(2048)
	if err != nil || r4 != nil {
		t.Fatalf("reserve when free_hugepages too low = %v, %v; want nil, nil", r4, err)
	}

	// Once free_hugepages recovers, VM3 can reserve 2048 MiB (1024 pages).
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
