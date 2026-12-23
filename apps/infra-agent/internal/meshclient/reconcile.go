package meshclient

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// Desired is the whole mesh view for one Node. Convex builds it from declared links
// (convexnode.decodeSnapshot). Grants come only from declared consumer links.
type Desired struct {
	V         int        `json:"v"`
	Fleet     []Peer     `json:"fleet"`
	Relays    Relays     `json:"relays"`
	Exposures []Exposure `json:"exposures"`
	Links     []Link     `json:"links"`
}

func validName(s string) bool {
	if len(s) < 1 || len(s) > 64 {
		return false
	}
	for _, c := range s {
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("._-", c)
		if !ok {
			return false
		}
	}
	return true
}
func (d Desired) Validate() error {
	if d.V != 1 {
		return errors.New("mesh desired state must be v1")
	}
	if len(d.Fleet) > 4096 || len(d.Exposures) > 128 || len(d.Links) > 128 || len(d.Relays.List) > 16 {
		return errors.New("mesh desired state exceeds fleet/service/link limits")
	}
	for _, r := range d.Relays.List {
		if r.URL == "" || r.NoQUIC && r.QUICPort != 0 {
			return errors.New("invalid mesh relay entry")
		}
	}
	ids := map[string]bool{}
	for _, p := range d.Fleet {
		if !ValidID(p.ID) || ids[p.ID] || len(p.DirectAddrs) > 32 || len(p.RelayURLs) > 16 {
			return errors.New("invalid or duplicate fleet endpoint")
		}
		ids[p.ID] = true
	}
	names := map[string]bool{}
	for _, e := range d.Exposures {
		if !validName(e.Name) || names[e.Name] || len(e.AllowedPeers) > 4096 {
			return errors.New("invalid or duplicate mesh exposure")
		}
		names[e.Name] = true
		host, port, err := net.SplitHostPort(e.Target)
		p, eport := strconv.Atoi(port)
		if err != nil || eport != nil || p < 1 || p > 65535 || net.ParseIP(host) == nil || !net.ParseIP(host).IsLoopback() {
			return fmt.Errorf("exposure %s must target loopback", e.Name)
		}
		for _, peer := range e.AllowedPeers {
			if !ValidID(peer) {
				return errors.New("invalid exposure peer grant")
			}
		}
	}
	names = map[string]bool{}
	for _, l := range d.Links {
		if !validName(l.Name) || names[l.Name] || !validName(l.Service) || !ValidID(l.Peer) || l.Listen == "" {
			return errors.New("invalid or duplicate mesh link")
		}
		names[l.Name] = true
	}
	return nil
}

type Reconciler struct {
	Client *Client
	mu     sync.Mutex
}

// defaultMaxConnections matches erainfra-mesh's DEFAULT_MAX_CONNECTIONS (apps/mesh/src/api.rs).
const defaultMaxConnections uint32 = 256

func effectiveMaxConnections(v *uint32) uint32 {
	if v == nil {
		return defaultMaxConnections
	}
	return *v
}

func samePeerSet(a, b []string) bool {
	if len(a) == 0 && len(b) == 0 {
		return true
	}
	x := slices.Clone(a)
	y := slices.Clone(b)
	slices.Sort(x)
	slices.Sort(y)
	return slices.Equal(slices.Compact(x), slices.Compact(y))
}

func sameExposure(got ExposureStatus, want Exposure) bool {
	return got.Name == want.Name &&
		got.Target == want.Target &&
		effectiveMaxConnections(got.MaxConnections) == effectiveMaxConnections(want.MaxConnections) &&
		samePeerSet(got.AllowedPeers, want.AllowedPeers)
}

func sameLink(got LinkStatus, want Link) bool {
	return got.Name == want.Name &&
		got.Peer == want.Peer &&
		got.Service == want.Service &&
		got.Listen == want.Listen &&
		effectiveMaxConnections(got.MaxConnections) == effectiveMaxConnections(want.MaxConnections)
}

// Apply authoritatively removes absent names. It revokes old grants first, updates relays and
// fleet, applies changed provider grants, then opens changed consumer listeners.
func (r *Reconciler) Apply(ctx context.Context, d Desired) (Status, error) {
	if err := d.Validate(); err != nil {
		return Status{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	current, err := r.Client.Status(ctx)
	if err != nil {
		return Status{}, err
	}
	mutated := false
	wantedExp := make(map[string]bool, len(d.Exposures))
	for _, e := range d.Exposures {
		wantedExp[e.Name] = true
	}
	currentExp := make(map[string]ExposureStatus, len(current.Exposures))
	// Revocation does not wait for a subsequent connect operation or a daemon restart.
	for _, e := range current.Exposures {
		if !wantedExp[e.Name] {
			if err := r.Client.Unexpose(ctx, e.Name); err != nil {
				return Status{}, err
			}
			mutated = true
		} else {
			currentExp[e.Name] = e
		}
	}
	wantedLinks := make(map[string]bool, len(d.Links))
	for _, l := range d.Links {
		wantedLinks[l.Name] = true
	}
	currentLinks := make(map[string]LinkStatus, len(current.Links))
	for _, l := range current.Links {
		if !wantedLinks[l.Name] {
			if err := r.Client.Unlink(ctx, l.Name); err != nil {
				return Status{}, err
			}
			mutated = true
		} else {
			currentLinks[l.Name] = l
		}
	}
	relaysChanged, err := r.Client.setRelays(ctx, d.Relays)
	if err != nil {
		return Status{}, err
	}
	if err := r.Client.SetFleet(ctx, d.Fleet); err != nil {
		return Status{}, err
	}
	for _, e := range d.Exposures {
		if got, ok := currentExp[e.Name]; ok && sameExposure(got, e) {
			continue
		}
		if err := r.Client.Expose(ctx, e); err != nil {
			return Status{}, err
		}
		mutated = true
	}
	for _, l := range d.Links {
		if got, ok := currentLinks[l.Name]; ok && sameLink(got, l) {
			continue
		}
		if _, err := r.Client.Link(ctx, l); err != nil {
			return Status{}, err
		}
		mutated = true
	}
	if !mutated && !relaysChanged {
		return current, nil
	}
	return r.Client.Status(ctx)
}
