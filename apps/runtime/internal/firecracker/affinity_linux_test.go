//go:build linux

package firecracker

import "testing"

func TestPinProcessCPUsValidation(t *testing.T) {
	if err := pinProcessCPUs(0, []int{0}); err == nil {
		t.Fatal("pinProcessCPUs accepted pid 0")
	}
	if err := pinProcessCPUs(1, nil); err == nil {
		t.Fatal("pinProcessCPUs accepted empty CPU list")
	}
	if err := pinProcessCPUs(1, []int{-1}); err == nil {
		t.Fatal("pinProcessCPUs accepted negative CPU id")
	}
}
