package firecracker

import (
	"strings"
	"testing"
)

// guestNetworkWith is the state of the given guests, each complete, with leases
// for the named ones only.
func guestNetworkWith(guests map[string]string, leased ...string) guestNetwork {
	network := guestNetwork{leased: make(map[string]struct{})}
	for id, ip := range guests {
		network.reservations = append(network.reservations, cniReservation{IP: ip, ContainerID: id})
		network.nat = append(network.nat, natRule{ContainerID: id, IP: ip})
		network.forward = append(network.forward, forwardRule{IP: ip}, forwardRule{IP: ip})
	}
	for _, id := range leased {
		network.leased[id] = struct{}{}
	}
	return network
}

func TestCheckGuestNetworkToleratesAGuestThatEndsBetweenTheReads(t *testing.T) {
	both := map[string]string{"a": "10.241.0.2", "b": "10.241.0.3"}
	onlyRules := guestNetworkWith(both, "a")
	onlyRules.reservations = onlyRules.reservations[:0]
	onlyRules.reservations = append(onlyRules.reservations, cniReservation{IP: "10.241.0.2", ContainerID: "a"})
	for name, first := range map[string]guestNetwork{
		"reservation and rules seen before the lease went": guestNetworkWith(both, "a"),
		"only rules seen before the lease went":            onlyRules,
	} {
		t.Run(name, func(t *testing.T) {
			readings := []guestNetwork{first, guestNetworkWith(map[string]string{"a": "10.241.0.2"}, "a")}
			detail, err := checkGuestNetwork(func() (guestNetwork, error) {
				reading := readings[0]
				readings = readings[1:]
				return reading, nil
			})
			if err != nil {
				t.Fatalf("checkGuestNetwork = %v, want nil: b finished a clean teardown", err)
			}
			if want := "1 guest addresses reserved for 1 running microVMs, no stray rules"; detail != want {
				t.Fatalf("detail = %q, want %q", detail, want)
			}
		})
	}
}

func TestCheckGuestNetworkFailsOnStateThatStays(t *testing.T) {
	both := map[string]string{"a": "10.241.0.2", "b": "10.241.0.3"}
	leakedRules := guestNetworkWith(both, "a")
	leakedRules.reservations = nil
	for name, test := range map[string]struct {
		network guestNetwork
		want    string
	}{
		"reservation": {guestNetworkWith(both, "a"), "2 guest addresses reserved for 1 running microVMs"},
		"rules":       {leakedRules, "iptables rules belong to microVMs that no longer exist"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := checkGuestNetwork(func() (guestNetwork, error) { return test.network, nil })
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("checkGuestNetwork = %v, want an error with %q", err, test.want)
			}
		})
	}
}

func TestCheckGuestNetworkFindsALeakBehindAGuestThatStarts(t *testing.T) {
	leak := map[string]string{"a": "10.241.0.2", "leaked": "10.241.0.3"}
	first := guestNetworkWith(leak, "a")
	// c takes its lease between the readings, so the numbers match again.
	second := guestNetworkWith(leak, "a", "c")
	first.nat, first.forward, second.nat, second.forward = nil, nil, nil, nil
	readings := []guestNetwork{first, second}
	_, err := checkGuestNetwork(func() (guestNetwork, error) {
		reading := readings[0]
		readings = readings[1:]
		return reading, nil
	})
	if want := "2 guest addresses reserved for 1 running microVMs"; err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("checkGuestNetwork = %v, want an error with %q", err, want)
	}
}

func TestCheckGuestNetworkToleratesTwoGuestsThatEndDuringTheReadings(t *testing.T) {
	readings := []guestNetwork{
		guestNetworkWith(map[string]string{"a": "10.241.0.2", "b": "10.241.0.3", "c": "10.241.0.4"}, "a", "c"),
		guestNetworkWith(map[string]string{"a": "10.241.0.2", "c": "10.241.0.4"}, "a"),
	}
	_, err := checkGuestNetwork(func() (guestNetwork, error) {
		reading := readings[0]
		readings = readings[1:]
		return reading, nil
	})
	if err != nil {
		t.Fatalf("checkGuestNetwork = %v, want nil: b and c each finished a clean teardown", err)
	}
}

// A reservation file that cannot be read names no guest, so only the numbers
// can tell whether it is a leak.
func TestCheckGuestNetworkCountsReservationsWithoutAnOwner(t *testing.T) {
	for name, test := range map[string]struct {
		leased []string
		leak   bool
	}{
		"a lease for each address": {[]string{"a", "b"}, false},
		"more addresses":           {[]string{"a"}, true},
	} {
		t.Run(name, func(t *testing.T) {
			network := guestNetworkWith(map[string]string{"a": "10.241.0.2"}, test.leased...)
			network.reservations = append(network.reservations, cniReservation{IP: "10.241.0.3"})
			_, err := checkGuestNetwork(func() (guestNetwork, error) { return network, nil })
			if (err != nil) != test.leak {
				t.Fatalf("checkGuestNetwork = %v, want a leak: %v", err, test.leak)
			}
		})
	}
}
