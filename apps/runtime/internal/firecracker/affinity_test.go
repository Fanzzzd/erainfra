package firecracker

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
)

func TestParseCPUList(t *testing.T) {
	cases := []struct {
		input string
		want  []int
	}{
		{"", nil},
		{"  \n", nil},
		{"0", []int{0}},
		{"0-3", []int{0, 1, 2, 3}},
		{"0,16", []int{0, 16}},
		{"8-10,0-2,1", []int{0, 1, 2, 8, 9, 10}},
	}
	for _, tc := range cases {
		got, err := parseCPUList(tc.input)
		if err != nil {
			t.Errorf("parseCPUList(%q) unexpected error: %v", tc.input, err)
			continue
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("parseCPUList(%q) = %v, want %v", tc.input, got, tc.want)
		}
	}

	for _, bad := range []string{"-1", "5-2", "0,,2", "abc", "0-1-2"} {
		if _, err := parseCPUList(bad); err == nil {
			t.Errorf("parseCPUList(%q) succeeded, want error", bad)
		}
	}
}

func writeFakeSysfsFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// buildTwoNodeSMTSysfs creates a 2-NUMA-node 16-CPU sysfs tree:
//   - node0: cores [0,8], [1,9], [2,10], [3,11]
//   - node1: cores [4,12], [5,13], [6,14], [7,15]
func buildTwoNodeSMTSysfs(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	writeFakeSysfsFile(t, root, "devices/system/node/node0/cpulist", "0-3,8-11\n")
	writeFakeSysfsFile(t, root, "devices/system/node/node1/cpulist", "4-7,12-15\n")
	for core := range 8 {
		pair := fmt.Sprintf("%d,%d\n", core, core+8)
		writeFakeSysfsFile(t, root, fmt.Sprintf("devices/system/cpu/cpu%d/topology/thread_siblings_list", core), pair)
		writeFakeSysfsFile(t, root, fmt.Sprintf("devices/system/cpu/cpu%d/topology/thread_siblings_list", core+8), pair)
	}
	return root
}

func TestDiscoverCPUTopologyNUMASMTAndFallback(t *testing.T) {
	root := buildTwoNodeSMTSysfs(t)
	topo := discoverCPUTopology(root, 4)
	if len(topo.nodes) != 2 {
		t.Fatalf("got %d NUMA nodes, want 2", len(topo.nodes))
	}
	wantNode0 := []coreGroup{{cpus: []int{0, 8}}, {cpus: []int{1, 9}}, {cpus: []int{2, 10}}, {cpus: []int{3, 11}}}
	if topo.nodes[0].id != 0 || !reflect.DeepEqual(topo.nodes[0].cores, wantNode0) {
		t.Fatalf("node0 = %+v, want %+v", topo.nodes[0], wantNode0)
	}
	wantNode1 := []coreGroup{{cpus: []int{4, 12}}, {cpus: []int{5, 13}}, {cpus: []int{6, 14}}, {cpus: []int{7, 15}}}
	if topo.nodes[1].id != 1 || !reflect.DeepEqual(topo.nodes[1].cores, wantNode1) {
		t.Fatalf("node1 = %+v, want %+v", topo.nodes[1], wantNode1)
	}

	// Online mask filters offline CPUs out of NUMA nodes.
	writeFakeSysfsFile(t, root, "devices/system/cpu/online", "0-3,8-11\n")
	filtered := discoverCPUTopology(root, 4)
	if len(filtered.nodes) != 1 || filtered.nodes[0].id != 0 {
		t.Fatalf("filtered topology = %+v, want only node0", filtered.nodes)
	}

	// Empty sysfs falls back to flat CPUs on a single synthetic node.
	empty := t.TempDir()
	flat := discoverCPUTopology(empty, 4)
	wantFlat := []coreGroup{{cpus: []int{0}}, {cpus: []int{1}}, {cpus: []int{2}}, {cpus: []int{3}}}
	if len(flat.nodes) != 1 || !reflect.DeepEqual(flat.nodes[0].cores, wantFlat) {
		t.Fatalf("flat fallback = %+v, want %+v", flat.nodes, wantFlat)
	}
}

func TestCPUAllocatorTightestFitNUMAAndSMTSiblingGrouping(t *testing.T) {
	topo := discoverCPUTopology(buildTwoNodeSMTSysfs(t), 16)
	alloc := newCPUAllocator(topo)

	// First 2-vCPU VM takes an SMT sibling pair on node0.
	r1 := alloc.Reserve(2)
	if r1 == nil || r1.NodeID() != 0 || !reflect.DeepEqual(r1.CPUs(), []int{0, 8}) {
		t.Fatalf("r1 = node %d cpus %v; want node 0 [0 8]", r1.NodeID(), r1.CPUs())
	}

	// Node0 now has 6 free, node1 has 8 free. Tightest-fit places the next
	// 4-vCPU VM on node0 (keeping node1 completely free for an 8-vCPU VM).
	r2 := alloc.Reserve(4)
	if r2 == nil || r2.NodeID() != 0 || !reflect.DeepEqual(r2.CPUs(), []int{1, 2, 9, 10}) {
		t.Fatalf("r2 = node %d cpus %v; want node 0 [1 2 9 10]", r2.NodeID(), r2.CPUs())
	}

	// An 8-vCPU VM still fits cleanly on a single NUMA node (node1).
	r3 := alloc.Reserve(8)
	if r3 == nil || r3.NodeID() != 1 || len(r3.CPUs()) != 8 {
		t.Fatalf("r3 = node %d cpus %v; want node 1 with 8 CPUs", r3.NodeID(), r3.CPUs())
	}

	// Only 2 CPUs remain on node0; requesting 4 CPUs must NOT span nodes and
	// must gracefully degrade to unpinned (nil).
	if oversub := alloc.Reserve(4); oversub != nil {
		t.Fatalf("oversubscribed 4-vCPU reserve = %+v, want nil", oversub)
	}

	// A 2-vCPU VM still fits on the last pair of node0.
	r4 := alloc.Reserve(2)
	if r4 == nil || r4.NodeID() != 0 || !reflect.DeepEqual(r4.CPUs(), []int{3, 11}) {
		t.Fatalf("r4 = node %d cpus %v; want node 0 [3 11]", r4.NodeID(), r4.CPUs())
	}

	// Fully subscribed host degrades to nil.
	if full := alloc.Reserve(1); full != nil {
		t.Fatalf("fully subscribed reserve = %+v, want nil", full)
	}

	// Release is idempotent and returns CPUs for reuse.
	r2.Release()
	r2.Release()
	r5 := alloc.Reserve(4)
	if r5 == nil || r5.NodeID() != 0 || !reflect.DeepEqual(r5.CPUs(), []int{1, 2, 9, 10}) {
		t.Fatalf("r5 after release = node %d cpus %v; want node 0 [1 2 9 10]", r5.NodeID(), r5.CPUs())
	}
	r1.Release()
	r3.Release()
	r4.Release()
	r5.Release()
}

func TestCPUAllocatorAvoidsSharingCoreWhenIdleCoreExists(t *testing.T) {
	topo := discoverCPUTopology(buildTwoNodeSMTSysfs(t), 16)
	alloc := newCPUAllocator(topo)

	// 1-vCPU VM takes CPU 0 from core [0,8].
	r1 := alloc.Reserve(1)
	if r1 == nil || !reflect.DeepEqual(r1.CPUs(), []int{0}) {
		t.Fatalf("r1 = %v, want [0]", r1.CPUs())
	}
	// Next 2-vCPU VM takes whole idle core [1,9], not [8] + [1].
	r2 := alloc.Reserve(2)
	if r2 == nil || !reflect.DeepEqual(r2.CPUs(), []int{1, 9}) {
		t.Fatalf("r2 = %v, want [1 9]", r2.CPUs())
	}
	// Next 1-vCPU VM takes CPU 2 from idle core [2,10], avoiding L1/L2 sharing with r1.
	r3 := alloc.Reserve(1)
	if r3 == nil || !reflect.DeepEqual(r3.CPUs(), []int{2}) {
		t.Fatalf("r3 = %v, want [2]", r3.CPUs())
	}
	r1.Release()
	r2.Release()
	r3.Release()
}

func TestCPUAllocatorConcurrentDisjoint(t *testing.T) {
	topo := discoverCPUTopology(buildTwoNodeSMTSysfs(t), 16)
	alloc := newCPUAllocator(topo)

	var (
		mu     sync.Mutex
		inUse  = make(map[int]bool)
		wg     sync.WaitGroup
		vsizes = []int{1, 2, 4, 2}
	)
	for i := range 16 {
		wg.Add(1)
		vcpus := vsizes[i%len(vsizes)]
		go func() {
			defer wg.Done()
			for range 50 {
				res := alloc.Reserve(vcpus)
				if res == nil {
					continue
				}
				mu.Lock()
				for _, cpu := range res.CPUs() {
					if inUse[cpu] {
						t.Errorf("CPU %d double-allocated concurrently", cpu)
					}
					inUse[cpu] = true
				}
				mu.Unlock()

				mu.Lock()
				for _, cpu := range res.CPUs() {
					delete(inUse, cpu)
				}
				mu.Unlock()
				res.Release()
			}
		}()
	}
	wg.Wait()
}

func TestGuestSMTDecision(t *testing.T) {
	root := t.TempDir()
	if readHostSMTActive(root) {
		t.Fatal("missing smt/active must report false")
	}
	writeFakeSysfsFile(t, root, "devices/system/cpu/smt/active", "0\n")
	if readHostSMTActive(root) {
		t.Fatal("smt/active=0 must report false")
	}
	writeFakeSysfsFile(t, root, "devices/system/cpu/smt/active", "1\n")
	if !readHostSMTActive(root) {
		t.Fatal("smt/active=1 must report true")
	}

	cases := []struct {
		arch      string
		vcpus     int64
		smtActive bool
		want      bool
	}{
		{"amd64", 2, true, true},
		{"amd64", 4, true, true},
		{"amd64", 1, true, false},
		{"amd64", 3, true, false},
		{"amd64", 4, false, false},
		{"arm64", 4, true, false},
		{"arm64", 2, true, false},
	}
	for _, tc := range cases {
		if got := shouldEnableGuestSMT(tc.arch, tc.vcpus, tc.smtActive); got != tc.want {
			t.Errorf("shouldEnableGuestSMT(%q, %d, %v) = %v, want %v", tc.arch, tc.vcpus, tc.smtActive, got, tc.want)
		}
	}
}

func TestPinVCPUThreads(t *testing.T) {
	procRoot := t.TempDir()
	writeFakeSysfsFile(t, procRoot, "4242/task/4242/comm", "firecracker\n")
	writeFakeSysfsFile(t, procRoot, "4242/task/4243/comm", "fc_api\n")
	writeFakeSysfsFile(t, procRoot, "4242/task/4244/comm", "fc_vcpu 0\n")
	writeFakeSysfsFile(t, procRoot, "4242/task/4245/comm", "fc_vcpu 1\n")
	writeFakeSysfsFile(t, procRoot, "4242/task/4246/comm", "fc_vcpu 2\n")

	var pinned []int
	count := pinVCPUThreads(procRoot, 4242, []int{0, 8}, func(tid int, cpus []int) error {
		if !reflect.DeepEqual(cpus, []int{0, 8}) {
			t.Errorf("unexpected cpus %v", cpus)
		}
		if tid == 4246 {
			return errors.New("simulated ESRCH")
		}
		pinned = append(pinned, tid)
		return nil
	})
	if count != 2 || !reflect.DeepEqual(pinned, []int{4244, 4245}) {
		t.Fatalf("pinned count=%d tids=%v; want count=2 tids=[4244 4245]", count, pinned)
	}
}
