//go:build linux

package firecracker

import (
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

const (
	defaultSysfsRoot = "/sys"
	defaultProcRoot  = "/proc"

	fixedCPUSetLimit = 1024
)

// pinProcessCPUs pins a Linux process or thread ID to the given CPU list via
// sched_setaffinity.
func pinProcessCPUs(pid int, cpus []int) error {
	if pid <= 0 {
		return fmt.Errorf("invalid pid %d", pid)
	}
	if len(cpus) == 0 {
		return errors.New("CPU list is empty")
	}
	maxCPU := 0
	for _, cpu := range cpus {
		if cpu < 0 {
			return fmt.Errorf("invalid negative CPU id %d", cpu)
		}
		if cpu > maxCPU {
			maxCPU = cpu
		}
	}
	if maxCPU < fixedCPUSetLimit {
		var set unix.CPUSet
		for _, cpu := range cpus {
			set.Set(cpu)
		}
		return unix.SchedSetaffinity(pid, &set)
	}
	set := unix.NewCPUSet(maxCPU + 1)
	for _, cpu := range cpus {
		set.Set(cpu)
	}
	return unix.SchedSetaffinityDynamic(pid, set)
}
