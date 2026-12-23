//go:build !windows

package meshclient_test

import (
	"crypto/ed25519"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/Fanzzzd/erainfra/apps/infra-agent/internal/meshclient"
	"github.com/Fanzzzd/erainfra/apps/infra-agent/internal/meshclient/meshtest"
)

func TestReconcilerSidecarBatchAndV1Fallback(t *testing.T) {
	peerA := "1111111111111111111111111111111111111111111111111111111111111111"
	peerB := "2222222222222222222222222222222222222222222222222222222222222222"

	desired1 := meshclient.Desired{
		V: 1,
		Fleet: []meshclient.Peer{
			{ID: peerA, RelayURLs: []string{"https://relay.example.com/"}, DirectAddrs: []string{"203.0.113.1:41641"}},
		},
		Relays: meshclient.Relays{
			List: []meshclient.Relay{{URL: "https://relay.example.com", QUICPort: 443}},
		},
		Exposures: []meshclient.Exposure{
			{Name: "db", Target: "127.0.0.1:5432", AllowedPeers: []string{peerA}},
			{Name: "cache", Target: "127.0.0.1:6379"},
		},
		Links: []meshclient.Link{
			{Name: "api-db", Peer: peerA, Service: "db", Listen: "127.0.0.1:15432"},
		},
	}
	desired2 := meshclient.Desired{
		V: 1,
		Fleet: []meshclient.Peer{
			{ID: peerB, RelayURLs: []string{"https://relay.example.com/"}, DirectAddrs: []string{"203.0.113.2:41641"}},
		},
		Relays: desired1.Relays,
		Exposures: []meshclient.Exposure{
			{Name: "db", Target: "127.0.0.1:5432", AllowedPeers: []string{peerB}},
		},
		Links: []meshclient.Link{
			{Name: "api-redis", Peer: peerB, Service: "redis", Listen: "127.0.0.1:16379"},
		},
	}

	for _, legacy := range []bool{false, true} {
		name := "batch_reconcile"
		if legacy {
			name = "v1_fallback"
		}
		t.Run(name, func(t *testing.T) {
			sidecar := meshtest.Start(t)
			sidecar.SetDisableReconcile(legacy)
			client := meshclient.New(sidecar.Socket)
			t.Cleanup(func() { _ = client.Close() })
			r := &meshclient.Reconciler{Client: client}

			ctx := t.Context()
			st, err := r.Apply(ctx, desired1)
			if err != nil {
				t.Fatalf("first Apply: %v", err)
			}
			if len(st.Exposures) != 2 || len(st.Links) != 1 {
				t.Fatalf("first status: exposures=%d links=%d", len(st.Exposures), len(st.Links))
			}
			if legacy {
				if sidecar.Ops("reconcile") != 1 || sidecar.Ops("expose") != 2 || sidecar.Ops("link") != 1 {
					t.Fatalf("legacy first ops: reconcile=%d expose=%d link=%d",
						sidecar.Ops("reconcile"), sidecar.Ops("expose"), sidecar.Ops("link"))
				}
			} else {
				if sidecar.Ops("reconcile") != 1 || sidecar.Ops("expose") != 0 || sidecar.Ops("link") != 0 {
					t.Fatalf("batch first ops: reconcile=%d expose=%d link=%d",
						sidecar.Ops("reconcile"), sidecar.Ops("expose"), sidecar.Ops("link"))
				}
			}

			// No-op poll: 0 mutating RPCs in both modes.
			recBefore := sidecar.Ops("reconcile")
			expBefore := sidecar.Ops("expose")
			fleetBefore := sidecar.Ops("set_fleet")
			if _, err := r.Apply(ctx, desired1); err != nil {
				t.Fatalf("no-op Apply: %v", err)
			}
			if sidecar.Ops("reconcile") != recBefore || sidecar.Ops("expose") != expBefore || sidecar.Ops("set_fleet") != fleetBefore {
				t.Fatalf("no-op Apply sent mutating RPCs")
			}

			// Mutate: revoke cache + api-db, update db peer grant, add api-redis.
			st, err = r.Apply(ctx, desired2)
			if err != nil {
				t.Fatalf("second Apply: %v", err)
			}
			if len(st.Exposures) != 1 || st.Exposures[0].Name != "db" || len(st.Links) != 1 || st.Links[0].Name != "api-redis" {
				t.Fatalf("second status: %+v", st)
			}
			if legacy && sidecar.Ops("reconcile") != 1 {
				t.Fatalf("legacy mode retried reconcile: %d", sidecar.Ops("reconcile"))
			}

			// Drift recovery after sidecar loses state.
			sidecar.Forget()
			st, err = r.Apply(ctx, desired2)
			if err != nil {
				t.Fatalf("drift Apply: %v", err)
			}
			if len(st.Exposures) != 1 || len(st.Links) != 1 || len(sidecar.Fleet()) != 1 {
				t.Fatalf("drift not fully recovered: exposures=%d links=%d fleet=%d",
					len(st.Exposures), len(st.Links), len(sidecar.Fleet()))
			}
		})
	}
}

func TestReconcilerInvalidatesCacheOnPartialApplyFailure(t *testing.T) {
	peerA := "1111111111111111111111111111111111111111111111111111111111111111"
	peerB := "2222222222222222222222222222222222222222222222222222222222222222"

	relays := meshclient.Relays{
		List: []meshclient.Relay{{URL: "https://relay.example.com", QUICPort: 443}},
	}
	desired1 := meshclient.Desired{
		V: 1,
		Fleet: []meshclient.Peer{
			{ID: peerA, RelayURLs: []string{"https://relay.example.com/"}, DirectAddrs: []string{"203.0.113.1:41641"}},
		},
		Relays: relays,
		Exposures: []meshclient.Exposure{
			{Name: "db", Target: "127.0.0.1:5432", AllowedPeers: []string{peerA}},
		},
		Links: []meshclient.Link{},
	}
	desired2 := meshclient.Desired{
		V: 1,
		Fleet: []meshclient.Peer{
			{ID: peerB, RelayURLs: []string{"https://relay.example.com/"}, DirectAddrs: []string{"203.0.113.2:41641"}},
		},
		Relays:    relays,
		Exposures: []meshclient.Exposure{},
		Links: []meshclient.Link{
			{Name: "api-redis", Peer: peerB, Service: "redis", Listen: "127.0.0.1:16379"},
		},
	}

	for _, legacy := range []bool{false, true} {
		name := "batch_reconcile"
		if legacy {
			name = "v1_fallback"
		}
		t.Run(name, func(t *testing.T) {
			sidecar := meshtest.Start(t)
			sidecar.SetDisableReconcile(legacy)
			client := meshclient.New(sidecar.Socket)
			t.Cleanup(func() { _ = client.Close() })
			r := &meshclient.Reconciler{Client: client}
			ctx := t.Context()

			if _, err := r.Apply(ctx, desired1); err != nil {
				t.Fatalf("first Apply: %v", err)
			}

			// Simulate partial apply failure: revocations apply, then link bind fails.
			sidecar.SetFailLink("api-redis", true)
			if _, err := r.Apply(ctx, desired2); err == nil {
				t.Fatal("expected partial Apply failure when link bind is blocked")
			}
			if exps := sidecar.Exposures(); len(exps) != 0 {
				t.Fatalf("revoked exposure remained after partial apply: %+v", exps)
			}

			// Simulate sidecar losing relays/fleet too before the retry; invalidated cache must
			// re-send relays and fleet even though desired2.Relays matched desired1.Relays.
			sidecar.ForgetAll()
			sidecar.SetFailLink("api-redis", false)

			st, err := r.Apply(ctx, desired2)
			if err != nil {
				t.Fatalf("retry Apply: %v", err)
			}
			if len(st.Exposures) != 0 || len(st.Links) != 1 || st.Links[0].Name != "api-redis" {
				t.Fatalf("retry status = %+v", st)
			}
			if fleet := sidecar.Fleet(); len(fleet) != 1 || fleet[0].ID != peerB {
				t.Fatalf("retry did not re-converge fleet: %+v", fleet)
			}
			if gotRelays := sidecar.Relays(); len(gotRelays.List) != 1 || gotRelays.List[0].URL != "https://relay.example.com" {
				t.Fatalf("retry did not re-converge relays: %+v", gotRelays)
			}
			if !legacy {
				last := sidecar.LastReconcile()
				if last.Relays == nil || last.Fleet == nil {
					t.Fatalf("batch retry skipped cached sections after failure: relays=%v fleet=%v", last.Relays != nil, last.Fleet != nil)
				}
			}
		})
	}
}

// BenchmarkReconcileRealSidecar compares atomic batch reconcile against legacy v1 per-item RPCs
// (50 exposures + 50 links + fleet + relays) against a real erainfra-mesh binary when
// ERAINFRA_MESH_BIN is set.
func BenchmarkReconcileRealSidecar(b *testing.B) {
	bin := os.Getenv("ERAINFRA_MESH_BIN")
	if bin == "" {
		b.Skip("set ERAINFRA_MESH_BIN to benchmark against a real erainfra-mesh binary")
	}
	dir, err := os.MkdirTemp("", "mb-")
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = os.RemoveAll(dir) })
	if err := os.Chmod(dir, 0o700); err != nil {
		b.Fatal(err)
	}
	ctx := b.Context()
	sup, err := meshclient.Start(ctx, meshclient.SupervisorConfig{
		Binary: bin,
		Dir:    filepath.Join(dir, "state"),
		Socket: filepath.Join(dir, "m.sock"),
	})
	if err != nil {
		b.Fatalf("start erainfra-mesh: %v", err)
	}
	b.Cleanup(func() { _ = sup.Close() })

	peers := make([]meshclient.Peer, 20)
	for i := range peers {
		var seed [ed25519.SeedSize]byte
		seed[0] = byte(i + 1)
		key := ed25519.NewKeyFromSeed(seed[:])
		pub := key.Public().(ed25519.PublicKey)
		peers[i] = meshclient.Peer{
			ID:          hex.EncodeToString(pub),
			RelayURLs:   []string{},
			DirectAddrs: []string{fmt.Sprintf("203.0.113.%d:41641", i+1)},
		}
	}
	makeDesired := func(epoch int) meshclient.Desired {
		exps := make([]meshclient.Exposure, 50)
		links := make([]meshclient.Link, 50)
		for i := range 50 {
			peer := peers[(i+epoch)%len(peers)].ID
			exps[i] = meshclient.Exposure{
				Name:         fmt.Sprintf("svc-%02d", i),
				Target:       fmt.Sprintf("127.0.0.1:%d", 20000+i),
				AllowedPeers: []string{peer},
			}
			links[i] = meshclient.Link{
				Name:    fmt.Sprintf("lnk-%02d", i),
				Peer:    peer,
				Service: fmt.Sprintf("svc-%02d", i),
				Listen:  fmt.Sprintf("127.0.0.1:%d", 30000+(epoch%2)*100+i),
			}
		}
		return meshclient.Desired{
			V:         1,
			Fleet:     peers,
			Relays:    meshclient.Relays{List: []meshclient.Relay{}},
			Exposures: exps,
			Links:     links,
		}
	}

	b.Run("batch_reconcile_50exp_50link", func(b *testing.B) {
		r := &meshclient.Reconciler{Client: sup.Client}
		dA, dB := makeDesired(0), makeDesired(1)
		// Warm up.
		if _, err := r.Apply(ctx, dA); err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := range b.N {
			d := dB
			if i%2 == 1 {
				d = dA
			}
			if _, err := r.Apply(ctx, d); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("v1_individual_105_rpcs_50exp_50link", func(b *testing.B) {
		dA, dB := makeDesired(0), makeDesired(1)
		applyV1Manual := func(d meshclient.Desired) error {
			if _, err := sup.Client.Status(ctx); err != nil {
				return err
			}
			if err := sup.Client.SetRelays(ctx, d.Relays); err != nil {
				return err
			}
			if err := sup.Client.SetFleet(ctx, d.Fleet); err != nil {
				return err
			}
			for _, e := range d.Exposures {
				if err := sup.Client.Expose(ctx, e); err != nil {
					return err
				}
			}
			for _, l := range d.Links {
				if _, err := sup.Client.Link(ctx, l); err != nil {
					return err
				}
			}
			_, err := sup.Client.Status(ctx)
			return err
		}
		if err := applyV1Manual(dA); err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := range b.N {
			d := dB
			if i%2 == 1 {
				d = dA
			}
			if err := applyV1Manual(d); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("noop_poll_50exp_50link", func(b *testing.B) {
		r := &meshclient.Reconciler{Client: sup.Client}
		d := makeDesired(0)
		if _, err := r.Apply(ctx, d); err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			if _, err := r.Apply(ctx, d); err != nil {
				b.Fatal(err)
			}
		}
	})
}
