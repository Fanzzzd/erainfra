package guest

import "testing"

// The reading edge re-checks the mirror because the guest writes it into
// daemon.json, where a value dockerd rejects stops dockerd from restarting.
func TestMetadataRefusesAMirrorDockerdWouldReject(t *testing.T) {
	metadata := Metadata{RunnerName: "rc-a", JITConfig: "secret", RegistryMirrorURL: "10.20.0.5:5000"}
	if err := metadata.Validate(); err == nil {
		t.Fatal("a mirror with no scheme was accepted")
	}
	metadata.RegistryMirrorURL = "https://mirror.lan"
	if err := metadata.Validate(); err != nil {
		t.Fatalf("a valid mirror was refused: %v", err)
	}
}
