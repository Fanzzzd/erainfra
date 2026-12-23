package firecracker

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

const (
	// HugePagesAuto uses 2 MiB hugepages when the host pool has safe unreserved
	// headroom and falls back to 4 KiB pages / THP otherwise.
	HugePagesAuto = "auto"
	// HugePages2M requires 2 MiB hugepages for every VM boot and fails when the
	// host pool cannot safely back the VM's full memory.
	HugePages2M = "2m"
	// HugePagesOff disables explicit 2 MiB hugepage requests.
	HugePagesOff = "off"

	hugePage2MSizeMiB int64 = 2
)

// normalizeHugePagesMode validates and canonicalizes Config.HugePages.
// Empty defaults to HugePagesAuto.
func normalizeHugePagesMode(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", HugePagesAuto:
		return HugePagesAuto, nil
	case HugePages2M:
		return HugePages2M, nil
	case HugePagesOff:
		return HugePagesOff, nil
	default:
		return "", fmt.Errorf("hugepages mode must be %q, %q, or %q, got %q", HugePagesAuto, HugePages2M, HugePagesOff, raw)
	}
}

// hugePageStats holds the 2 MiB static hugepage counters read from sysfs.
type hugePageStats struct {
	TotalPages int64
	FreePages  int64
}

// readHugePageStats reads nr_hugepages and free_hugepages from a Linux sysfs
// hugepage directory such as /sys/kernel/mm/hugepages/hugepages-2048kB.
func readHugePageStats(dir string) (hugePageStats, error) {
	total, err := readSysfsInt64(filepath.Join(dir, "nr_hugepages"))
	if err != nil {
		return hugePageStats{}, fmt.Errorf("read nr_hugepages: %w", err)
	}
	free, err := readSysfsInt64(filepath.Join(dir, "free_hugepages"))
	if err != nil {
		return hugePageStats{}, fmt.Errorf("read free_hugepages: %w", err)
	}
	if total < 0 || free < 0 {
		return hugePageStats{}, fmt.Errorf("invalid hugepage counters: total=%d free=%d", total, free)
	}
	return hugePageStats{TotalPages: total, FreePages: free}, nil
}

func readSysfsInt64(path string) (int64, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	value, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse %s: %w", path, err)
	}
	return value, nil
}

// hugePagePool tracks committed 2 MiB hugepage reservations across all live
// and parked Firecracker VMs on this Worker.
//
// Firecracker maps guest RAM with MAP_NORESERVE when huge_pages is "2M", so
// the kernel does not reserve pages at mmap time: overcommitting the static
// pool lets VMs boot and then die with SIGBUS mid-job when guest demand faults
// exhaust free_hugepages. Accounting full MemoryMiB up front against both
// nr_hugepages and live free_hugepages prevents overcommit.
type hugePagePool struct {
	mode      string
	readStats func() (hugePageStats, error)

	mu             sync.Mutex
	committedPages int64
}

func newHugePagePool(mode string, readStats func() (hugePageStats, error)) (*hugePagePool, error) {
	normalized, err := normalizeHugePagesMode(mode)
	if err != nil {
		return nil, err
	}
	return &hugePagePool{
		mode:      normalized,
		readStats: readStats,
	}, nil
}

// Mode returns the canonical hugepage mode ("auto", "2m", or "off").
func (p *hugePagePool) Mode() string {
	return p.mode
}

// CommittedPages reports how many 2 MiB pages are currently reserved by live
// and parked VMs.
func (p *hugePagePool) CommittedPages() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.committedPages
}

// Reserve attempts to reserve memoryMiB worth of 2 MiB hugepages.
//
// A nil reservation with a nil error means the VM should boot with default
// 4 KiB pages / THP (mode is "off", or mode is "auto" and the pool cannot
// safely back the VM). In "2m" mode any failure returns an error.
func (p *hugePagePool) Reserve(memoryMiB int64) (*hugePageReservation, error) {
	if p.mode == HugePagesOff {
		return nil, nil
	}
	if memoryMiB <= 0 || memoryMiB%hugePage2MSizeMiB != 0 {
		if p.mode == HugePages2M {
			return nil, fmt.Errorf("2 MiB hugepages require memoryMiB to be a positive multiple of %d, got %d", hugePage2MSizeMiB, memoryMiB)
		}
		return nil, nil
	}
	needPages := memoryMiB / hugePage2MSizeMiB

	p.mu.Lock()
	defer p.mu.Unlock()

	if p.readStats == nil {
		if p.mode == HugePages2M {
			return nil, fmt.Errorf("2 MiB hugepage pool reader is not configured")
		}
		return nil, nil
	}
	stats, err := p.readStats()
	if err != nil {
		if p.mode == HugePages2M {
			return nil, fmt.Errorf("read 2 MiB hugepage pool: %w", err)
		}
		return nil, nil
	}
	if stats.TotalPages <= 0 || p.committedPages+needPages > stats.TotalPages || needPages > stats.FreePages {
		if p.mode == HugePages2M {
			return nil, fmt.Errorf(
				"insufficient 2 MiB hugepages for %d MiB (%d pages): total=%d free=%d committed=%d",
				memoryMiB, needPages, stats.TotalPages, stats.FreePages, p.committedPages,
			)
		}
		return nil, nil
	}
	p.committedPages += needPages
	return &hugePageReservation{
		pool:  p,
		pages: needPages,
	}, nil
}

// hugePageReservation represents one VM's committed 2 MiB hugepage slice.
// Release is idempotent and must run only after the VMM process has exited or
// after Firecracker rejected the huge_pages configuration before boot.
type hugePageReservation struct {
	pool  *hugePagePool
	pages int64
	once  sync.Once
}

// Pages returns the number of 2 MiB pages held by this reservation.
func (r *hugePageReservation) Pages() int64 {
	if r == nil {
		return 0
	}
	return r.pages
}

// Release returns the reserved pages to the tracker exactly once.
func (r *hugePageReservation) Release() {
	if r == nil || r.pool == nil {
		return
	}
	r.once.Do(func() {
		r.pool.mu.Lock()
		r.pool.committedPages -= r.pages
		if r.pool.committedPages < 0 {
			r.pool.committedPages = 0
		}
		r.pool.mu.Unlock()
	})
}
