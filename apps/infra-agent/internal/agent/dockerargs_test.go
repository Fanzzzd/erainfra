package agent

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDeployRejectsHostSentinelMountBeforeDocker(t *testing.T) {
	dir := t.TempDir()
	sentinel := filepath.Join(dir, "host-secret")
	if err := os.WriteFile(sentinel, []byte("HOST_SENTINEL_DO_NOT_EXPOSE"), 0o600); err != nil {
		t.Fatal(err)
	}
	called := filepath.Join(dir, "docker-called")
	docker := filepath.Join(dir, "docker")
	if err := os.WriteFile(docker, []byte("#!/bin/sh\ntouch "+shellQuote(called)+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := ShellRunner{Docker: docker}.DeployAppAdopting(t.Context(), "probe",
		[]Service{{Name: "main", Image: "busybox", Args: []string{"-v", sentinel + ":/sentinel"}}}, nil)
	if err == nil {
		t.Fatal("a host path mount was accepted")
	}
	if _, statErr := os.Stat(called); !os.IsNotExist(statErr) {
		t.Fatalf("docker ran before the mount was refused: %v", statErr)
	}
}
