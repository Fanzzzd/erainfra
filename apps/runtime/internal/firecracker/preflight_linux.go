//go:build linux

package firecracker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"github.com/Fanzzzd/erainfra/apps/runtime/internal/executor"
	"github.com/Fanzzzd/erainfra/apps/runtime/internal/netpolicy"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/coreos/go-iptables/iptables"
)

// Preflight proves every prerequisite the isolation boundary depends on, and
// reports each one separately.
//
// It deliberately does not stop at the first failure: an operator provisioning
// a host wants the whole list, and the control plane needs to name the exact
// broken check in the dashboard. The network policy is checked by content
// rather than by existence — a conflist file that is present but no longer
// denies host, RFC1918 and east-west traffic is the failure mode that matters.
//
// The report is for one Profile's egress: its network policy hash and egress
// mode describe what that Profile's guests get on this host, and the
// egress-policy check proves this Worker can enforce it.
func (r *Runtime) Preflight(ctx context.Context, profileEgress netpolicy.ProfileEgress) (executor.Report, error) {
	report, _, err := r.preflightWithRoots(ctx, profileEgress)
	return report, err
}

func (r *Runtime) preflightWithRoots(ctx context.Context, profileEgress netpolicy.ProfileEgress) (executor.Report, []int64, error) {
	network, egressCheck := egressReadiness(
		r.config.Network, profileEgress,
		[]string{r.config.CacheServiceURL, r.config.RegistryMirrorURL, r.config.AptMirrorURL}, r.egress.Health,
	)
	report := executor.Report{
		Isolation: executor.IsolationFirecracker,
		Boundary:  executor.BoundaryGuestKernel,
		Network:   network,
		// Nothing writable outlives an Attempt: the root is a per-Attempt
		// copy-on-write snapshot and no host path is mounted into the guest.
		Cache: executor.Cache{
			Scope:          "immutable-image",
			SharedWritable: false,
			Detail: "Warm state comes from the digest-pinned Image Release. " +
				"No host directory, volume or device is shared between Attempts.",
		},
	}

	if path, err := exec.LookPath(r.config.BinaryPath); err != nil {
		report.Fail(executor.CheckBinary, fmt.Errorf("find Firecracker binary: %w", err))
	} else {
		report.Pass(executor.CheckBinary, path)
	}
	if err := readableRegularFile(r.config.KernelImagePath); err != nil {
		report.Fail(executor.CheckKernelImage, fmt.Errorf("kernel image: %w", err))
	} else {
		report.Pass(executor.CheckKernelImage, r.config.KernelImagePath)
	}
	if err := netpolicy.VerifyKernelArgs(r.config.KernelArgs); err != nil {
		report.Fail(executor.CheckKernelArgs, err)
	} else {
		report.Pass(executor.CheckKernelArgs, r.config.KernelArgs)
	}

	kvmUsable := false
	if kvm, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0); err != nil {
		report.Fail(executor.CheckKVM, fmt.Errorf("open /dev/kvm read-write: %w", err))
	} else {
		_ = kvm.Close()
		kvmUsable = true
		report.Pass(executor.CheckKVM, "/dev/kvm is readable and writable")
	}
	report.Hardware = hostHardware(kvmUsable)

	var missingPlugins []string
	for _, plugin := range netpolicy.RequiredPlugins() {
		if err := executableRegularFile(filepath.Join(r.config.CNIBinDir, plugin)); err != nil {
			missingPlugins = append(missingPlugins, plugin)
		}
	}
	if len(missingPlugins) > 0 {
		report.Fail(executor.CheckCNIPlugins, fmt.Errorf(
			"CNI plugins missing from %s: %s",
			r.config.CNIBinDir,
			strings.Join(missingPlugins, ", "),
		))
	} else {
		report.Pass(executor.CheckCNIPlugins, r.config.CNIBinDir)
	}

	conflist, err := os.ReadFile(r.config.ConflistPath())
	switch {
	case err != nil:
		report.Fail(executor.CheckCNIConfig, fmt.Errorf("read CNI configuration: %w", err))
	default:
		if verifyErr := r.config.Network.VerifyConflist(conflist); verifyErr != nil {
			report.Fail(executor.CheckCNIConfig, verifyErr)
		} else {
			report.Pass(executor.CheckCNIConfig, r.config.ConflistPath())
		}
	}

	// Run independent I/O-bound host probes concurrently and record their
	// results into report in the exact canonical check order afterwards.
	type checkOutcome struct {
		detail string
		err    error
	}
	var (
		netDetail    string
		netRestored  []netpolicy.GuestEgressState
		netErr       error
		snapOutcome  checkOutcome
		addrOutcome  checkOutcome
		storage      executor.Storage
		storageErr   error
		liveWritten  []int64
		zeroingTable []byte
		zeroingErr   error
		probeWG      sync.WaitGroup
	)
	probeWG.Add(5)
	go func() {
		defer probeWG.Done()
		netDetail, netRestored, netErr = verifyAndRestoreNetwork(ctx, r.config.Network, r.readLiveTable(ctx), r.egress, procSysNet)
	}()
	go func() {
		defer probeWG.Done()
		snapOutcome.detail, snapOutcome.err = r.probeSnapshotter(ctx)
	}()
	go func() {
		defer probeWG.Done()
		addrOutcome.detail, addrOutcome.err = r.probeAddressReservations(ctx)
	}()
	go func() {
		defer probeWG.Done()
		// Read what live guests wrote before sampling the pool, so no write
		// made after the sample is credited back to it.
		roots := r.roots.list()
		written := r.rootsWrittenBytes(ctx, roots)
		storage, storageErr = thinPoolStorage(ctx, r.config.Snapshotter, r.config.ThinPoolName)
		storage.PoolReserveMiB = r.config.MinPoolFreeMiB
		if storageErr == nil {
			live := r.roots.stillLive(roots)
			liveWritten = make([]int64, 0, len(live))
			for _, key := range live {
				liveWritten = append(liveWritten, written[key])
			}
			storage.PoolReserveUsedMiB = reserveUsedMiB(liveWritten, r.config.MinPoolFreeMiB)
		}
	}()
	go func() {
		defer probeWG.Done()
		zeroingTable, zeroingErr = exec.CommandContext(ctx, "dmsetup", "table", r.config.ThinPoolName).Output()
	}()
	probeWG.Wait()

	logRestoredGuests(netRestored)
	if netErr != nil {
		report.Fail(executor.CheckNetPolicy, netErr)
	} else {
		report.Pass(executor.CheckNetPolicy, netDetail)
	}
	if egressCheck.Passed {
		report.Pass(egressCheck.Name, egressCheck.Detail)
	} else {
		report.Fail(egressCheck.Name, errors.New(egressCheck.Detail))
	}

	if snapOutcome.err != nil {
		report.Fail(executor.CheckSnapshotter, snapOutcome.err)
	} else {
		report.Pass(executor.CheckSnapshotter, snapOutcome.detail)
	}
	if addrOutcome.err != nil {
		report.Fail(executor.CheckCNIReservations, addrOutcome.err)
	} else {
		report.Pass(executor.CheckCNIReservations, addrOutcome.detail)
	}

	report.Storage = storage
	switch {
	case storageErr != nil:
		report.Fail(executor.CheckStorage, storageErr)
	case storage.PoolFreeMiB < r.config.MinPoolFreeMiB:
		report.Fail(executor.CheckStorage, fmt.Errorf(
			"thin-pool %q has %d MiB free but this Worker requires %d MiB before accepting an Attempt",
			r.config.ThinPoolName, storage.PoolFreeMiB, r.config.MinPoolFreeMiB,
		))
	default:
		report.Pass(executor.CheckStorage, fmt.Sprintf(
			"%d MiB free of %d MiB in thin-pool %q",
			storage.PoolFreeMiB, storage.PoolTotalMiB, r.config.ThinPoolName,
		))
	}

	if zeroingErr != nil {
		report.Fail(executor.CheckBlockZeroing, fmt.Errorf("read thin-pool %q table: %w", r.config.ThinPoolName, zeroingErr))
	} else if err := checkThinPoolZeroing(string(zeroingTable)); err != nil {
		report.Fail(executor.CheckBlockZeroing, err)
	} else {
		report.Pass(executor.CheckBlockZeroing, fmt.Sprintf("thin-pool %q zeroes every new block", r.config.ThinPoolName))
	}

	// Never a failure: Sync is a slower engine, not a broken one. The check
	// exists so the choice is visible on the readiness report instead of being
	// inferred from job timings.
	report.Pass(executor.CheckRootfsIoEngine, r.rootfsIoEngineDetail)

	if report.Cache.SharedWritable {
		report.Fail(executor.CheckCache, errors.New(
			"this Profile shares writable storage between Attempts, which is a cross-job path",
		))
	} else {
		report.Pass(executor.CheckCache, report.Cache.Detail)
	}

	if !report.Ready() {
		return report, liveWritten, errors.New(report.FailureSummary())
	}
	return report, liveWritten, nil
}

// rootsWrittenBytes reads, for each live guest root, the bytes it has mapped
// beyond its image: the devmapper snapshotter's Usage, which is the root's
// mapped sectors minus its parent's. That is at most what deleting the root
// gives back to the pool, because a block the guest overwrote in place is
// exclusive to the root without being counted. A root it cannot read is left
// out, which credits less, never more.
func (r *Runtime) rootsWrittenBytes(ctx context.Context, keys []string) map[string]int64 {
	written := make(map[string]int64, len(keys))
	if len(keys) == 0 {
		return written
	}
	client, err := r.containerdClient()
	if err != nil {
		slog.Warn("could not read guest root usage", "error", err)
		return written
	}
	snapshotter := client.SnapshotService(r.config.Snapshotter)
	namespaced := namespaces.WithNamespace(ctx, r.config.ContainerdNamespace)
	if len(keys) == 1 {
		usage, err := snapshotter.Usage(namespaced, keys[0])
		if err != nil {
			slog.Warn("could not read guest root usage", "error", err, "snapshot", keys[0])
			return written
		}
		written[keys[0]] = usage.Size
		return written
	}
	var (
		mu  sync.Mutex
		wg  sync.WaitGroup
		sem = make(chan struct{}, min(len(keys), 8))
	)
	for _, key := range keys {
		sem <- struct{}{}
		wg.Add(1)
		go func(snapshotKey string) {
			defer func() {
				<-sem
				wg.Done()
			}()
			usage, usageErr := snapshotter.Usage(namespaced, snapshotKey)
			if usageErr != nil {
				slog.Warn("could not read guest root usage", "error", usageErr, "snapshot", snapshotKey)
				return
			}
			mu.Lock()
			written[snapshotKey] = usage.Size
			mu.Unlock()
		}(key)
	}
	wg.Wait()
	return written
}

func (r *Runtime) probeSnapshotter(ctx context.Context) (string, error) {
	// containerd answers introspection even while its snapshotter hangs.
	if err := r.rootSnapshots.stalled(); err != nil {
		return "", err
	}
	client, err := r.containerdClient()
	if err != nil {
		return "", fmt.Errorf("connect to containerd: %w", err)
	}
	response, err := client.IntrospectionService().Plugins(ctx, snapshotterFilter(r.config.Snapshotter)...)
	if err != nil {
		return "", fmt.Errorf("query containerd snapshotter: %w", err)
	}
	if len(response.Plugins) != 1 {
		return "", fmt.Errorf(
			"containerd reported %d plugins for snapshotter %q, want exactly one",
			len(response.Plugins), r.config.Snapshotter,
		)
	}
	if initErr := response.Plugins[0].InitErr; initErr != nil {
		return "", fmt.Errorf(
			"containerd snapshotter %q failed to initialise: %s",
			r.config.Snapshotter, initErr.GetMessage(),
		)
	}
	return r.config.Snapshotter + " at " + r.config.ContainerdAddress, nil
}

// probeAddressReservations fails readiness when host-local holds more guest
// addresses than there are live Attempt leases, or when iptables still carries
// rules for a guest that has no lease.
//
// A reservation is created only while its Attempt's lease is held and is
// normally released before the lease, so reservations can never legitimately
// outnumber leases. When they do, teardown has started leaking network state
// (#24); failing closed stops the Worker from accepting work while the drift
// grows. Runtime-service startup reclaims everything under the single-daemon
// lock, while Agent reconciliation selectively reclaims server-orphaned state.
//
// The rules are compared against leases too, never against reservations: a
// normal teardown releases the reservation a moment before the masquerade
// rule and the lease after both, so only the lease is a race-free witness
// that a guest is still being torn down rather than forgotten (#143).
func (r *Runtime) probeAddressReservations(ctx context.Context) (string, error) {
	reservations, err := readReservations(
		reservationDir(netpolicy.CNIDataDir, r.config.Network.Name),
	)
	if err != nil {
		return "", fmt.Errorf("list guest address reservations: %w", err)
	}
	table, err := iptables.New()
	if err != nil {
		return "", fmt.Errorf("open iptables: %w", err)
	}
	nat, forward, err := listGuestRules(table, r.config.Network.Name)
	if err != nil {
		return "", fmt.Errorf("list guest network rules: %w", err)
	}
	if len(reservations) == 0 && len(nat) == 0 && len(forward) == 0 {
		return "no guest addresses reserved", nil
	}
	client, err := r.containerdClient()
	if err != nil {
		return "", fmt.Errorf("connect to containerd: %w", err)
	}
	all, err := client.LeasesService().List(namespaces.WithNamespace(ctx, r.config.ContainerdNamespace))
	if err != nil {
		return "", fmt.Errorf("list containerd leases: %w", err)
	}
	leased := make(map[string]struct{})
	for _, lease := range all {
		if id, ok := strings.CutPrefix(lease.ID, attemptLeasePrefix); ok {
			leased[id] = struct{}{}
		} else if id, ok := strings.CutPrefix(lease.ID, warmLeasePrefix); ok {
			leased[id] = struct{}{}
		}
	}
	activeGuests := len(leased)
	if len(reservations) > activeGuests {
		return "", fmt.Errorf(
			"%d guest addresses reserved for %d running microVMs; teardown is leaking network state — restart the Worker or runner-center-runtime to reclaim it",
			len(reservations), activeGuests,
		)
	}
	leasedIPs := make(map[string]struct{})
	for _, reservation := range reservations {
		if _, ok := leased[reservation.ContainerID]; ok {
			leasedIPs[reservation.IP] = struct{}{}
		}
	}
	strayNAT, strayForward := strayGuestRules(nat, forward, leasedIPs, func(containerID string) bool {
		_, ok := leased[containerID]
		return ok
	})
	if stray := len(strayNAT) + len(strayForward); stray > 0 {
		return "", fmt.Errorf(
			"%d iptables rules belong to microVMs that no longer exist (%d masquerade, %d forward); every guest packet walks them — restart runner-center-runtime to reclaim them",
			stray, len(strayNAT), len(strayForward),
		)
	}
	return fmt.Sprintf(
		"%d guest addresses reserved for %d running microVMs, no stray rules",
		len(reservations), activeGuests,
	), nil
}

func readableRegularFile(path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close() //nolint:errcheck // read-only file; a close error loses nothing
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("not a regular file")
	}
	return nil
}

func executableRegularFile(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return errors.New("not an executable regular file")
	}
	return nil
}
