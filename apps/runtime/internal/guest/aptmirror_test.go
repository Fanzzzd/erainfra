package guest

import "testing"

// The reading edge re-checks the mirror because its host lands in a shell
// script the guest writes.
func TestMetadataRefusesAnAptMirrorTheScriptCannotTake(t *testing.T) {
	metadata := Metadata{RunnerName: "rc-a", JITConfig: "secret", AptMirrorURL: "http://$(reboot).lan"}
	if err := metadata.Validate(); err == nil {
		t.Fatal("a mirror with shell in its host was accepted")
	}
	metadata.AptMirrorURL = "http://10.20.0.7:3142"
	if err := metadata.Validate(); err != nil {
		t.Fatalf("a valid mirror was refused: %v", err)
	}
}
