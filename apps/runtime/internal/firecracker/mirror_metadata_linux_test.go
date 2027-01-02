//go:build linux

package firecracker

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/Fanzzzd/erainfra/apps/runtime/internal/executor"
	"github.com/Fanzzzd/erainfra/apps/runtime/internal/guest"
)

// The host writes MMDS as a map and the guest reads it into guest.Metadata.
// The field names are the seam between two binaries, so the test crosses it:
// whatever metadataFor writes must come back out of the guest's decoder intact.
func TestMetadataRoundTripsIntoTheGuestsDecoder(t *testing.T) {
	spec := executor.Spec{
		Kind:              "ci",
		RunnerName:        "rc-a",
		JITConfig:         "secret",
		Command:           []string{"node", "--version"},
		ResultToken:       "result-token",
		CacheURL:          "https://cache.internal:8080",
		CacheServiceV2:    "false",
		CacheServiceURL:   "https://cache.internal:8721",
		CacheRunnerToken:  "erainfra-cache-runner-v1.payload.signature",
		RegistryMirrorURL: "http://10.20.0.5:5000",
		AptMirrorURL:      "http://10.20.0.7:3142",
		GitMirror:         true,
	}
	tree := metadataFor(spec)
	encoded, err := json.Marshal(tree["latest"].(map[string]any)["meta-data"].(map[string]any)["runner-center"])
	if err != nil {
		t.Fatal(err)
	}
	var decoded guest.Metadata
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	if err := decoded.Validate(); err != nil {
		t.Fatalf("the guest refused what the host wrote: %v", err)
	}
	want := guest.Metadata{
		Kind: spec.Kind, RunnerName: spec.RunnerName, JITConfig: spec.JITConfig,
		Command: spec.Command, ResultToken: spec.ResultToken,
		CacheURL: spec.CacheURL, CacheServiceV2: spec.CacheServiceV2,
		CacheServiceURL: spec.CacheServiceURL, CacheRunnerToken: spec.CacheRunnerToken,
		RegistryMirrorURL: spec.RegistryMirrorURL, AptMirrorURL: spec.AptMirrorURL,
		GitMirror: true, ShutdownOnExit: true,
	}
	if !reflect.DeepEqual(decoded, want) {
		t.Fatalf("round trip lost a field: got %+v, want %+v", decoded, want)
	}

	// A fleet without a mirror writes an empty value, which the guest reads
	// as no mirror at all. The cache service needs neither a mirror nor CacheURL.
	tree = metadataFor(executor.Spec{Kind: "ci", RunnerName: "rc-a", JITConfig: "secret", CacheServiceURL: spec.CacheServiceURL})
	encoded, _ = json.Marshal(tree["latest"].(map[string]any)["meta-data"].(map[string]any)["runner-center"])
	decoded = guest.Metadata{}
	if err := json.Unmarshal(encoded, &decoded); err != nil || decoded.RegistryMirrorURL != "" ||
		decoded.CacheServiceURL != spec.CacheServiceURL || decoded.Validate() != nil {
		t.Fatalf("no-mirror metadata: %+v, %v", decoded, err)
	}
}
