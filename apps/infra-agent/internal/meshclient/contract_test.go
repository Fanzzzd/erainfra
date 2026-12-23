package meshclient

import (
	"bytes"
	"encoding/json"
	"sync"
	"testing"
)

// The Convex Node API (packages/backend/convex/infra/nodeState.ts desired(), Go side
// convexnode.DesiredMesh) emits this snapshot shape. It must decode into Desired with no
// unknown fields, so connect-convex needs no adapter of its own, and an omitted allowed_peers must
// stay deny-all.
const convexSnapshot = `{"v":1,
	  "fleet":[{"id":"` + testID + `","relay_urls":["https://relay.example.com/"],"direct_addrs":["203.0.113.7:41641"]}],
	  "relays":{"relays":["https://relay.example.com"],"n0_fallback":false},
	  "exposures":[{"name":"db","target":"127.0.0.1:5432","allowed_peers":["` + testID + `"]},{"name":"cache","target":"127.0.0.1:6379"}],
	  "links":[{"name":"api-db","peer":"` + testID + `","service":"db","listen":"127.0.0.1:15432"}]}`

func TestConvexSnapshotDecodesStrictly(t *testing.T) {
	snapshot := convexSnapshot
	dec := json.NewDecoder(bytes.NewReader([]byte(snapshot)))
	dec.DisallowUnknownFields()
	var d Desired
	if err := dec.Decode(&d); err != nil {
		t.Fatalf("Convex snapshot does not match meshclient.Desired: %v", err)
	}
	if err := d.Validate(); err != nil {
		t.Fatal(err)
	}
	if len(d.Exposures[1].AllowedPeers) != 0 {
		t.Fatal("an omitted grant list must be deny-all")
	}
	if d.Relays.AuthToken != "" {
		t.Fatal("phase 2b snapshots carry no relay token")
	}
}

// The same snapshot, fed to the Reconciler, reaches the sidecar as the NDJSON v1 requests the
// sidecar accepts — both via the atomic batch reconcile RPC and via automatic v1 fallback on
// older daemons: an omitted allowed_peers list stays an explicit [], and empty auth_token is omitted.
func TestReconcilerAppliesTheConvexSnapshot(t *testing.T) {
	var d Desired
	if err := json.Unmarshal([]byte(convexSnapshot), &d); err != nil {
		t.Fatal(err)
	}

	t.Run("batch_reconcile", func(t *testing.T) {
		var mu sync.Mutex
		byOp := map[string][]map[string]any{}
		c := fakeClient(t, func(r map[string]any) any {
			mu.Lock()
			defer mu.Unlock()
			op := r["op"].(string)
			byOp[op] = append(byOp[op], r)
			if op == "status" {
				return testStatus()
			}
			return map[string]any{"changed": true}
		})
		if _, err := (&Reconciler{Client: c}).Apply(t.Context(), d); err != nil {
			t.Fatal(err)
		}
		if len(byOp["reconcile"]) != 1 {
			t.Fatalf("reconcile calls = %d, want 1", len(byOp["reconcile"]))
		}
		rec := byOp["reconcile"][0]
		fleet := rec["fleet"].([]any)[0].(map[string]any)
		if fleet["id"] != testID || fleet["relay_urls"].([]any)[0] != "https://relay.example.com/" || fleet["direct_addrs"].([]any)[0] != "203.0.113.7:41641" {
			t.Fatalf("reconcile fleet peer: %v", fleet)
		}
		relays := rec["relays"].(map[string]any)
		if relays["relays"].([]any)[0] != "https://relay.example.com" || relays["n0_fallback"] != false {
			t.Fatalf("reconcile relays: %v", relays)
		}
		if _, ok := relays["auth_token"]; ok {
			t.Fatal("an empty relay token must be omitted, not sent")
		}
		exposed := rec["exposures"].([]any)
		exp0 := exposed[0].(map[string]any)
		exp1 := exposed[1].(map[string]any)
		if len(exposed) != 2 || exp0["name"] != "db" || exp0["allowed_peers"].([]any)[0] != testID {
			t.Fatalf("reconcile exposures: %v", exposed)
		}
		if grants, ok := exp1["allowed_peers"].([]any); !ok || len(grants) != 0 {
			t.Fatalf("an omitted grant list must reach the sidecar as an explicit []: %v", exp1)
		}
		links := rec["links"].([]any)
		l0 := links[0].(map[string]any)
		if len(links) != 1 || l0["peer"] != testID || l0["service"] != "db" || l0["listen"] != "127.0.0.1:15432" {
			t.Fatalf("reconcile links: %v", links)
		}
	})

	t.Run("v1_fallback", func(t *testing.T) {
		var mu sync.Mutex
		byOp := map[string][]map[string]any{}
		c := fakeClientRaw(t, func(r map[string]any) map[string]any {
			mu.Lock()
			defer mu.Unlock()
			op := r["op"].(string)
			byOp[op] = append(byOp[op], r)
			if op == "reconcile" {
				return map[string]any{"ok": false, "error": map[string]string{"code": "bad_request", "message": "unknown variant `reconcile`, expected one of `status`"}}
			}
			if op == "status" {
				return map[string]any{"ok": true, "result": testStatus()}
			}
			return map[string]any{"ok": true, "result": map[string]any{"changed": true}}
		})
		if _, err := (&Reconciler{Client: c}).Apply(t.Context(), d); err != nil {
			t.Fatal(err)
		}
		fleet := byOp["set_fleet"][0]["peers"].([]any)[0].(map[string]any)
		if fleet["id"] != testID || fleet["relay_urls"].([]any)[0] != "https://relay.example.com/" || fleet["direct_addrs"].([]any)[0] != "203.0.113.7:41641" {
			t.Fatalf("set_fleet peer: %v", fleet)
		}
		if r := byOp["set_relays"][0]; r["relays"].([]any)[0] != "https://relay.example.com" || r["n0_fallback"] != false {
			t.Fatalf("set_relays: %v", r)
		}
		if _, ok := byOp["set_relays"][0]["auth_token"]; ok {
			t.Fatal("an empty relay token must be omitted, not sent")
		}
		exposed := byOp["expose"]
		if len(exposed) != 2 || exposed[0]["name"] != "db" || exposed[0]["allowed_peers"].([]any)[0] != testID {
			t.Fatalf("expose: %v", exposed)
		}
		if grants, ok := exposed[1]["allowed_peers"].([]any); !ok || len(grants) != 0 {
			t.Fatalf("an omitted grant list must reach the sidecar as an explicit []: %v", exposed[1])
		}
		if l := byOp["link"]; len(l) != 1 || l[0]["peer"] != testID || l[0]["service"] != "db" || l[0]["listen"] != "127.0.0.1:15432" {
			t.Fatalf("link: %v", l)
		}
	})
}

// A relay entry with a QUIC address discovery port, as the Hub may now send it, decodes strictly
// and reaches the sidecar as the same object. A plain URL still goes as a string, and an invalid
// entry is refused before anything is sent.
func TestReconcilerSendsRelayQUICPorts(t *testing.T) {
	snapshot := `{"v":1,"fleet":[],"exposures":[],"links":[],
	  "relays":{"relays":[{"url":"https://relay.on99.ai","quic_port":443},"https://relay.example.com",{"url":"https://noqad.example.com","quic":false}],"n0_fallback":false}}`
	dec := json.NewDecoder(bytes.NewReader([]byte(snapshot)))
	dec.DisallowUnknownFields()
	var d Desired
	if err := dec.Decode(&d); err != nil {
		t.Fatal(err)
	}
	want := `[{"quic_port":443,"url":"https://relay.on99.ai"},"https://relay.example.com",{"quic":false,"url":"https://noqad.example.com"}]`
	for _, legacy := range []bool{false, true} {
		var mu sync.Mutex
		var sent []byte
		c := fakeClientRaw(t, func(r map[string]any) map[string]any {
			mu.Lock()
			defer mu.Unlock()
			switch r["op"] {
			case "status":
				return map[string]any{"ok": true, "result": testStatus()}
			case "reconcile":
				if legacy {
					return map[string]any{"ok": false, "error": map[string]string{"code": "bad_request", "message": "unknown variant `reconcile`, expected one of `status`"}}
				}
				sent, _ = json.Marshal(r["relays"].(map[string]any)["relays"])
			case "set_relays":
				sent, _ = json.Marshal(r["relays"])
			}
			return map[string]any{"ok": true, "result": map[string]any{"changed": true}}
		})
		if _, err := (&Reconciler{Client: c}).Apply(t.Context(), d); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		got := string(sent)
		mu.Unlock()
		if got != want {
			t.Fatalf("legacy=%v relays\n got %s\nwant %s", legacy, got, want)
		}
	}
	d.Relays.List = []Relay{{URL: "https://r.example.com", NoQUIC: true, QUICPort: 443}}
	if err := d.Validate(); err == nil {
		t.Fatal("a relay with QUIC address discovery off and a port passed validation")
	}
}
