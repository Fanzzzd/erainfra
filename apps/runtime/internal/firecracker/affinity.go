package firecracker

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
)

const maxCPUListID = 65535

type coreGroup struct {
	cpus []int
}

type numaNode struct {
	id    int
	cores []coreGroup
}

type cpuTopology struct {
	nodes []numaNode
}

// parseCPUList parses Linux sysfs cpulist syntax such as "0-3,8,10-11" into a
// deduplicated, ascending slice of CPU IDs.
func parseCPUList(raw string) ([]int, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	seen := make(map[int]struct{})
	for _, token := range strings.Split(trimmed, ",") {
		part := strings.TrimSpace(token)
		if part == "" {
			return nil, fmt.Errorf("empty entry in cpulist %q", raw)
		}
		startStr, endStr, isRange := strings.Cut(part, "-")
		start, err := strconv.Atoi(strings.TrimSpace(startStr))
		if err != nil || start < 0 || start > maxCPUListID {
			return nil, fmt.Errorf("invalid CPU id %q in cpulist %q", startStr, raw)
		}
		end := start
		if isRange {
			end, err = strconv.Atoi(strings.TrimSpace(endStr))
			if err != nil || end < start || end > maxCPUListID {
				return nil, fmt.Errorf("invalid CPU range %q in cpulist %q", part, raw)
			}
		}
		for cpu := start; cpu <= end; cpu++ {
			seen[cpu] = struct{}{}
		}
	}
	cpus := make([]int, 0, len(seen))
	for cpu := range seen {
		cpus = append(cpus, cpu)
	}
	sort.Ints(cpus)
	return cpus, nil
}

// discoverCPUTopology reads NUMA node cpulists and per-CPU SMT sibling groups
// from sysfsRoot (normally "/sys"). When sysfs topology is absent or unreadable
// it falls back to flat CPUs [0..fallbackCPUs-1] on a single node.
func discoverCPUTopology(sysfsRoot string, fallbackCPUs int) cpuTopology {
	onlineSet := readOnlineCPUSet(sysfsRoot)
	nodes := readNUMANodes(sysfsRoot, onlineSet)
	if len(nodes) == 0 {
		var flat []int
		if len(onlineSet) > 0 {
			for cpu := range onlineSet {
				flat = append(flat, cpu)
			}
			sort.Ints(flat)
		} else if fallbackCPUs > 0 {
			flat = make([]int, fallbackCPUs)
			for i := range fallbackCPUs {
				flat[i] = i
			}
		}
		if len(flat) == 0 {
			return cpuTopology{}
		}
		return cpuTopology{
			nodes: []numaNode{{
				id:    0,
				cores: groupSMTSiblings(sysfsRoot, flat),
			}},
		}
	}
	result := make([]numaNode, 0, len(nodes))
	for _, node := range nodes {
		result = append(result, numaNode{
			id:    node.id,
			cores: groupSMTSiblings(sysfsRoot, node.cpus),
		})
	}
	return cpuTopology{nodes: result}
}

type rawNUMANode struct {
	id   int
	cpus []int
}

func readOnlineCPUSet(sysfsRoot string) map[int]struct{} {
	raw, err := os.ReadFile(filepath.Join(sysfsRoot, "devices", "system", "cpu", "online"))
	if err != nil {
		return nil
	}
	cpus, err := parseCPUList(string(raw))
	if err != nil || len(cpus) == 0 {
		return nil
	}
	set := make(map[int]struct{}, len(cpus))
	for _, cpu := range cpus {
		set[cpu] = struct{}{}
	}
	return set
}

func readNUMANodes(sysfsRoot string, onlineSet map[int]struct{}) []rawNUMANode {
	nodeDir := filepath.Join(sysfsRoot, "devices", "system", "node")
	entries, err := os.ReadDir(nodeDir)
	if err != nil {
		return nil
	}
	var nodes []rawNUMANode
	for _, entry := range entries {
		suffix, ok := strings.CutPrefix(entry.Name(), "node")
		if !ok || suffix == "" {
			continue
		}
		nodeID, err := strconv.Atoi(suffix)
		if err != nil || nodeID < 0 {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(nodeDir, entry.Name(), "cpulist"))
		if err != nil {
			continue
		}
		cpus, err := parseCPUList(string(raw))
		if err != nil || len(cpus) == 0 {
			continue
		}
		if len(onlineSet) > 0 {
			filtered := cpus[:0]
			for _, cpu := range cpus {
				if _, online := onlineSet[cpu]; online {
					filtered = append(filtered, cpu)
				}
			}
			cpus = filtered
		}
		if len(cpus) == 0 {
			continue
		}
		nodes = append(nodes, rawNUMANode{id: nodeID, cpus: cpus})
	}
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].id < nodes[j].id })
	return nodes
}

func groupSMTSiblings(sysfsRoot string, nodeCPUs []int) []coreGroup {
	memberSet := make(map[int]struct{}, len(nodeCPUs))
	for _, cpu := range nodeCPUs {
		memberSet[cpu] = struct{}{}
	}
	assigned := make(map[int]struct{}, len(nodeCPUs))
	var cores []coreGroup
	for _, cpu := range nodeCPUs {
		if _, done := assigned[cpu]; done {
			continue
		}
		path := filepath.Join(
			sysfsRoot, "devices", "system", "cpu",
			fmt.Sprintf("cpu%d", cpu), "topology", "thread_siblings_list",
		)
		var group []int
		if raw, err := os.ReadFile(path); err == nil {
			if parsed, parseErr := parseCPUList(string(raw)); parseErr == nil {
				for _, sibling := range parsed {
					if _, inNode := memberSet[sibling]; !inNode {
						continue
					}
					if _, taken := assigned[sibling]; taken {
						continue
					}
					group = append(group, sibling)
				}
			}
		}
		if len(group) == 0 || !slices.Contains(group, cpu) {
			group = []int{cpu}
		}
		sort.Ints(group)
		for _, sibling := range group {
			assigned[sibling] = struct{}{}
		}
		cores = append(cores, coreGroup{cpus: group})
	}
	sort.Slice(cores, func(i, j int) bool { return cores[i].cpus[0] < cores[j].cpus[0] })
	return cores
}

// readHostSMTActive reads <sysfsRoot>/devices/system/cpu/smt/active and
// returns true only when Linux explicitly reports "1".
func readHostSMTActive(sysfsRoot string) bool {
	raw, err := os.ReadFile(filepath.Join(sysfsRoot, "devices", "system", "cpu", "smt", "active"))
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(raw)) == "1"
}

// shouldEnableGuestSMT reports whether Firecracker's MachineCfg.Smt should be
// enabled. Firecracker supports SMT only on x86_64 with an even vCPU count >= 2,
// and enabling it is only meaningful when host SMT is active.
func shouldEnableGuestSMT(goarch string, vcpus int64, hostSMTActive bool) bool {
	return goarch == "amd64" && vcpus >= 2 && vcpus%2 == 0 && hostSMTActive
}

// cpuAllocator assigns disjoint, single-NUMA, SMT-sibling-aligned CPU sets to
// concurrent Firecracker VMs. When the host is oversubscribed it returns nil so
// the caller boots the VM unpinned rather than failing the Attempt.
type cpuAllocator struct {
	topology cpuTopology

	mu   sync.Mutex
	used map[int]bool
}

func newCPUAllocator(topology cpuTopology) *cpuAllocator {
	return &cpuAllocator{
		topology: topology,
		used:     make(map[int]bool),
	}
}

// Reserve allocates vcpus disjoint logical CPUs on a single NUMA node, picking
// the tightest-fit node with free >= vcpus and packing whole SMT cores first.
// Returns nil when no single NUMA node has enough free CPUs.
func (a *cpuAllocator) Reserve(vcpus int) *cpuReservation {
	if a == nil || vcpus <= 0 || len(a.topology.nodes) == 0 {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()

	bestIdx := -1
	bestFree := 0
	for i, node := range a.topology.nodes {
		free := a.freeCountLocked(node)
		if free < vcpus {
			continue
		}
		if bestIdx == -1 || free < bestFree {
			bestIdx = i
			bestFree = free
		}
	}
	if bestIdx == -1 {
		return nil
	}

	node := a.topology.nodes[bestIdx]
	chosen := a.pickNodeCPUsLocked(node, vcpus)
	for _, cpu := range chosen {
		a.used[cpu] = true
	}
	sort.Ints(chosen)
	return &cpuReservation{
		alloc:  a,
		nodeID: node.id,
		cpus:   chosen,
	}
}

func (a *cpuAllocator) freeCountLocked(node numaNode) int {
	free := 0
	for _, core := range node.cores {
		for _, cpu := range core.cpus {
			if !a.used[cpu] {
				free++
			}
		}
	}
	return free
}

func (a *cpuAllocator) pickNodeCPUsLocked(node numaNode, vcpus int) []int {
	type coreAvail struct {
		idle bool
		free []int
	}
	avail := make([]coreAvail, 0, len(node.cores))
	for _, core := range node.cores {
		var free []int
		for _, cpu := range core.cpus {
			if !a.used[cpu] {
				free = append(free, cpu)
			}
		}
		if len(free) == 0 {
			continue
		}
		avail = append(avail, coreAvail{
			idle: len(free) == len(core.cpus),
			free: free,
		})
	}

	chosen := make([]int, 0, vcpus)
	remaining := vcpus

	// Pass 1: claim completely idle physical cores whose full sibling group fits.
	for i := range avail {
		if remaining == 0 {
			break
		}
		if avail[i].idle && len(avail[i].free) <= remaining {
			chosen = append(chosen, avail[i].free...)
			remaining -= len(avail[i].free)
			avail[i].free = nil
		}
	}
	// Pass 2: if a remainder stays, take from an idle physical core so this VM
	// does not share L1/L2 cache with another VM when an idle core exists.
	for i := range avail {
		if remaining == 0 {
			break
		}
		if avail[i].idle && len(avail[i].free) > 0 {
			take := min(remaining, len(avail[i].free))
			chosen = append(chosen, avail[i].free[:take]...)
			avail[i].free = avail[i].free[take:]
			remaining -= take
		}
	}
	// Pass 3: fall back to partially used cores, largest contiguous sibling group
	// first to minimize cross-core spread.
	if remaining > 0 {
		var partial []int
		for i := range avail {
			if len(avail[i].free) > 0 {
				partial = append(partial, i)
			}
		}
		sort.SliceStable(partial, func(i, j int) bool {
			return len(avail[partial[i]].free) > len(avail[partial[j]].free)
		})
		for _, idx := range partial {
			if remaining == 0 {
				break
			}
			take := min(remaining, len(avail[idx].free))
			chosen = append(chosen, avail[idx].free[:take]...)
			remaining -= take
		}
	}
	return chosen
}

// cpuReservation holds the disjoint CPUs reserved for one Firecracker VM.
type cpuReservation struct {
	alloc  *cpuAllocator
	nodeID int
	cpus   []int
	once   sync.Once
}

// NodeID returns the NUMA node that owns the reserved CPUs.
func (r *cpuReservation) NodeID() int {
	if r == nil {
		return -1
	}
	return r.nodeID
}

// CPUs returns a copy of the reserved CPU IDs.
func (r *cpuReservation) CPUs() []int {
	if r == nil {
		return nil
	}
	return slices.Clone(r.cpus)
}

// Release frees the reserved CPUs back to the allocator exactly once.
func (r *cpuReservation) Release() {
	if r == nil || r.alloc == nil {
		return
	}
	r.once.Do(func() {
		r.alloc.mu.Lock()
		for _, cpu := range r.cpus {
			delete(r.alloc.used, cpu)
		}
		r.alloc.mu.Unlock()
	})
}

// pinVCPUThreads walks <procRoot>/<pid>/task/*/comm and best-effort pins every
// fc_vcpu* thread to cpus. It returns the number of threads pinned.
func pinVCPUThreads(procRoot string, pid int, cpus []int, setAffinity func(int, []int) error) int {
	if pid <= 0 || len(cpus) == 0 || setAffinity == nil {
		return 0
	}
	taskDir := filepath.Join(procRoot, strconv.Itoa(pid), "task")
	entries, err := os.ReadDir(taskDir)
	if err != nil {
		return 0
	}
	pinned := 0
	for _, entry := range entries {
		tid, err := strconv.Atoi(entry.Name())
		if err != nil || tid <= 0 {
			continue
		}
		rawComm, err := os.ReadFile(filepath.Join(taskDir, entry.Name(), "comm"))
		if err != nil {
			continue
		}
		comm := strings.TrimSpace(string(rawComm))
		if !strings.HasPrefix(comm, "fc_vcpu") {
			continue
		}
		if err := setAffinity(tid, cpus); err != nil {
			slog.Warn("could not pin Firecracker vCPU thread", "pid", pid, "tid", tid, "comm", comm, "cpus", cpus, "error", err)
			continue
		}
		pinned++
	}
	return pinned
}
