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
	ResvPages  int64
}

// readHugePageStats reads nr_hugepages, resv_hugepages, and free_hugepages from
// a Linux sysfs hugepage directory such as /sys/kernel/mm/hugepages/hugepages-2048kB.
//
// resv_hugepages MUST be read before free_hugepages: when an external consumer
// faults reserved pages between reads, both counters decrease together. Reading
// resv_hugepages first can only underestimate free-resv, whereas reading
// free_hugepages first would pair a stale higher free count with a lower resv
// count and overestimate available capacity.
func readHugePageStats(dir string) (hugePageStats, error) {
	return readHugePageStatsWith(dir, readSysfsInt64)
}

func readHugePageStatsWith(dir string, readInt func(path string) (int64, error)) (hugePageStats, error) {
	total, err := readInt(filepath.Join(dir, "nr_hugepages"))
	if err != nil {
		return hugePageStats{}, fmt.Errorf("read nr_hugepages: %w", err)
	}
	resv, err := readInt(filepath.Join(dir, "resv_hugepages"))
	if err != nil {
		return hugePageStats{}, fmt.Errorf("read resv_hugepages: %w", err)
	}
	free, err := readInt(filepath.Join(dir, "free_hugepages"))
	if err != nil {
		return hugePageStats{}, fmt.Errorf("read free_hugepages: %w", err)
	}
	if total < 0 || free < 0 || resv < 0 {
		return hugePageStats{}, fmt.Errorf("invalid hugepage counters: total=%d free=%d resv=%d", total, free, resv)
	}
	return hugePageStats{TotalPages: total, FreePages: free, ResvPages: resv}, nil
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
// the kernel does not add those pages to resv_hugepages at mmap time:
// overcommitting the static pool lets VMs boot and then die with SIGBUS
// mid-job when guest demand faults exhaust unreserved free_hugepages.
//
// For each active reservation r, let faulted(r) be the 2 MiB pages already
// faulted by its VMM process (already subtracted from free_hugepages by the
// kernel). The remaining unfaulted(r) = max(0, r.pages - faulted(r)) pages
// still depend on unreserved free_hugepages (free_hugepages - resv_hugepages).
// Requiring sum(unfaulted(r)) + needPages <= max(0, free_hugepages - resv_hugepages)
// accounts for external consumers, kernel-reserved pages, and all unfaulted
// MAP_NORESERVE VMs together.
type hugePagePool struct {
	mode        string
	readStats   func() (hugePageStats, error)
	readFaulted func(pid int) int64

	mu             sync.Mutex
	committedPages int64
	active         map[*hugePageReservation]struct{}
}

func newHugePagePool(mode string, readStats func() (hugePageStats, error)) (*hugePagePool, error) {
	return newHugePagePoolWithFaultReader(mode, readStats, nil)
}

func newHugePagePoolWithFaultReader(
	mode string,
	readStats func() (hugePageStats, error),
	readFaulted func(pid int) int64,
) (*hugePagePool, error) {
	normalized, err := normalizeHugePagesMode(mode)
	if err != nil {
		return nil, err
	}
	return &hugePagePool{
		mode:        normalized,
		readStats:   readStats,
		readFaulted: readFaulted,
		active:      make(map[*hugePageReservation]struct{}),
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

	// Read each active VM's already-faulted pages BEFORE sampling sysfs
	// free_hugepages. Because guest demand-faulting increases HugetlbPages
	// monotonically, sampling faulted first can only overestimate unfaulted
	// pages, never underestimate them.
	var unfaultedCommitted int64
	for res := range p.active {
		var faulted int64
		if p.readFaulted != nil && res.pid > 0 {
			faulted = p.readFaulted(res.pid)
			if faulted < 0 {
				faulted = 0
			}
			if faulted > res.pages {
				faulted = res.pages
			}
		}
		unfaultedCommitted += res.pages - faulted
	}

	stats, err := p.readStats()
	if err != nil {
		if p.mode == HugePages2M {
			return nil, fmt.Errorf("read 2 MiB hugepage pool: %w", err)
		}
		return nil, nil
	}
	usableFree := max(stats.FreePages-stats.ResvPages, 0)
	if stats.TotalPages <= 0 || p.committedPages+needPages > stats.TotalPages || unfaultedCommitted+needPages > usableFree {
		if p.mode == HugePages2M {
			return nil, fmt.Errorf(
				"insufficient 2 MiB hugepages for %d MiB (%d pages): total=%d free=%d resv=%d usableFree=%d committed=%d unfaulted=%d",
				memoryMiB, needPages, stats.TotalPages, stats.FreePages, stats.ResvPages, usableFree, p.committedPages, unfaultedCommitted,
			)
		}
		return nil, nil
	}
	res := &hugePageReservation{
		pool:  p,
		pages: needPages,
	}
	p.committedPages += needPages
	p.active[res] = struct{}{}
	return res, nil
}

// hugePageReservation represents one VM's committed 2 MiB hugepage slice.
// Release is idempotent and must run only after the VMM process has exited or
// after Firecracker confirmed huge_pages is not enabled before boot.
type hugePageReservation struct {
	pool  *hugePagePool
	pages int64
	pid   int
	once  sync.Once
}

// Pages returns the number of 2 MiB pages held by this reservation.
func (r *hugePageReservation) Pages() int64 {
	if r == nil {
		return 0
	}
	return r.pages
}

// SetPID binds the live VMM process ID to this reservation so subsequent
// capacity checks can observe pages already faulted by this VM without
// double-counting them against free_hugepages.
func (r *hugePageReservation) SetPID(pid int) {
	if r == nil || r.pool == nil || pid <= 0 {
		return
	}
	r.pool.mu.Lock()
	if _, ok := r.pool.active[r]; ok {
		r.pid = pid
	}
	r.pool.mu.Unlock()
}

// Release returns the reserved pages to the tracker exactly once.
func (r *hugePageReservation) Release() {
	if r == nil || r.pool == nil {
		return
	}
	r.once.Do(func() {
		r.pool.mu.Lock()
		delete(r.pool.active, r)
		r.pool.committedPages -= r.pages
		if r.pool.committedPages < 0 {
			r.pool.committedPages = 0
		}
		r.pool.mu.Unlock()
	})
}

// releaseOnVMMExit runs every non-nil release callback immediately when the VMM
// is confirmed gone, or defers them to a background goroutine that waits for
// waitFn to observe VMM exit. This prevents releasing hugepage or CPU
// reservations while a VMM is still running, without leaking them permanently
// when a teardown wait times out.
func releaseOnVMMExit(vmmExited bool, waitFn func() error, releases ...func()) {
	var pending []func()
	for _, fn := range releases {
		if fn != nil {
			pending = append(pending, fn)
		}
	}
	if len(pending) == 0 {
		return
	}
	runAll := func() {
		for _, fn := range pending {
			fn()
		}
	}
	if vmmExited || waitFn == nil {
		runAll()
		return
	}
	go func() {
		_ = waitFn()
		runAll()
	}()
}
