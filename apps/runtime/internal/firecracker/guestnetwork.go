package firecracker

import (
	"fmt"
	"slices"
)

// guestNetwork is one reading of the network state guests hold on this host,
// with the leases that say which guests are live. The parts are read one after
// another, so a reading is not a snapshot.
type guestNetwork struct {
	reservations []cniReservation
	nat          []natRule
	forward      []forwardRule
	// leased holds the container IDs of live and parked guests. It is not read
	// when there is no state to compare it with.
	leased map[string]struct{}
}

func (n guestNetwork) empty() bool {
	return len(n.reservations) == 0 && len(n.nat) == 0 && len(n.forward) == 0
}

// checkGuestNetwork fails when a guest that has no lease still holds a guest
// address or iptables rules.
//
// A guest that starts or ends between the reads of one reading looks the same
// as a leak. Only a leak is still there in a second reading, so state counts
// when both readings show it without a lease. The two are compared guest by
// guest: by numbers, a guest that takes its lease between them would hide a
// leaked address.
func checkGuestNetwork(read func() (guestNetwork, error)) (string, error) {
	network, err := read()
	if err != nil {
		return "", err
	}
	stray := network.stray()
	if stray.empty() {
		return network.summary(), nil
	}
	if network, err = read(); err != nil {
		return "", err
	}
	stray = network.stray().alsoIn(stray)
	if leaked := len(stray.reservations); leaked > 0 {
		return "", fmt.Errorf(
			"%d guest addresses reserved for %d running microVMs; teardown is leaking network state — restart the Worker or runner-center-runtime to reclaim it",
			len(network.reservations), len(network.reservations)-leaked,
		)
	}
	if rules := len(stray.nat) + len(stray.forward); rules > 0 {
		return "", fmt.Errorf(
			"%d iptables rules belong to microVMs that no longer exist (%d masquerade, %d forward); every guest packet walks them — restart runner-center-runtime to reclaim them",
			rules, len(stray.nat), len(stray.forward),
		)
	}
	return network.summary(), nil
}

func (n guestNetwork) summary() string {
	if n.empty() {
		return "no guest addresses reserved"
	}
	return fmt.Sprintf(
		"%d guest addresses reserved for %d running microVMs, no stray rules",
		len(n.reservations), len(n.leased),
	)
}

// stray is the state in one reading that no lease accounts for.
//
// A reservation is created only while its Attempt's lease is held and is
// normally released before the lease, so one without a lease means teardown
// has started leaking network state (#24); failing closed stops the Worker
// from accepting work while the drift grows. Runtime-service startup reclaims
// everything under the single-daemon lock, while Agent reconciliation
// selectively reclaims server-orphaned state.
//
// The rules are compared against leases too, never against reservations: a
// normal teardown releases the reservation a moment before the masquerade
// rule and the lease after both, so only the lease can witness that a guest is
// still being torn down rather than forgotten (#143).
func (n guestNetwork) stray() guestNetwork {
	owned := func(containerID string) bool {
		_, ok := n.leased[containerID]
		return ok
	}
	var stray guestNetwork
	leasedIPs := make(map[string]struct{})
	for _, reservation := range n.reservations {
		switch {
		case owned(reservation.ContainerID):
			leasedIPs[reservation.IP] = struct{}{}
		case reservation.ContainerID != "" || len(n.reservations) > len(n.leased):
			// A reservation that names no guest is a leak only by the numbers.
			stray.reservations = append(stray.reservations, reservation)
		}
	}
	stray.nat, stray.forward = strayGuestRules(n.nat, n.forward, leasedIPs, owned)
	return stray
}

// alsoIn keeps the state that other holds too.
func (n guestNetwork) alsoIn(other guestNetwork) guestNetwork {
	return guestNetwork{
		reservations: slices.DeleteFunc(n.reservations, func(reservation cniReservation) bool {
			return !slices.Contains(other.reservations, reservation)
		}),
		nat: slices.DeleteFunc(n.nat, func(rule natRule) bool {
			return !slices.ContainsFunc(other.nat, func(seen natRule) bool {
				return seen.ContainerID == rule.ContainerID && seen.IP == rule.IP && seen.Chain == rule.Chain
			})
		}),
		forward: slices.DeleteFunc(n.forward, func(rule forwardRule) bool {
			return !slices.ContainsFunc(other.forward, func(seen forwardRule) bool {
				return seen.IP == rule.IP
			})
		}),
	}
}
