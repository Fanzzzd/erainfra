package firecracker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/Fanzzzd/erainfra/apps/runtime/internal/executor"
	"github.com/Fanzzzd/erainfra/apps/runtime/internal/jobmetrics"
	"github.com/Fanzzzd/erainfra/apps/runtime/internal/netpolicy"
)

var (
	errWarmPoolMiss     = errors.New("no parked microVM is available")
	errWarmPoolShutdown = errors.New("warm pool is shutting down")
	// errParkedExitRepeated marks a pool whose replacement for an exited parked
	// guest exited too. Booting one more guest does not show the pool works, so
	// only Configure clears it.
	errParkedExitRepeated = errors.New("the replacement for an exited parked microVM exited too")
)

type warmSlot interface {
	Claim(context.Context, executor.Spec) (executor.Lease, error)
	Close(context.Context) error
	Done() <-chan error
}

type warmSlotFactory func(context.Context, executor.Profile, uint64) (warmSlot, error)

type warmPoolState struct {
	profile  executor.Profile
	idle     map[uint64]warmSlot
	claimed  map[uint64]warmSlot
	attempts map[uint64]string
	inFlight int
	lastErr  error
	// exitsToReplace counts parked guests that exited and have no replacement
	// yet. replacesExit holds the parked replacements for those guests until one
	// is claimed. A replacement that exits before its claim means the pool keeps
	// failing, not a one-off exit.
	exitsToReplace int
	replacesExit   map[uint64]struct{}
}

func newWarmPoolState(profile executor.Profile) *warmPoolState {
	return &warmPoolState{
		profile:      profile,
		idle:         make(map[uint64]warmSlot),
		claimed:      make(map[uint64]warmSlot),
		attempts:     make(map[uint64]string),
		replacesExit: make(map[uint64]struct{}),
	}
}

// forgetExits drops the record of exited parked guests, for a pool whose parked
// guests were all destroyed on purpose.
func (s *warmPoolState) forgetExits() {
	s.exitsToReplace = 0
	s.replacesExit = make(map[uint64]struct{})
}

// booted clears a failure that a successfully booted guest repairs. A
// replacement that exited too stays recorded until Configure.
func (s *warmPoolState) booted() {
	if !errors.Is(s.lastErr, errParkedExitRepeated) {
		s.lastErr = nil
	}
}

const maxConcurrentWarmBoots = 8

// warmPoolManager owns resident VMs independently of the agent process. Its
// target is total pool-owned capacity (parked + claimed), which prevents a
// claim from transiently exceeding the host's configured capacity.
type warmPoolManager struct {
	mu         sync.Mutex
	inFlightWG sync.WaitGroup
	bootSem    chan struct{}
	profiles   map[string]*warmPoolState
	factory    warmSlotFactory
	nextID     uint64
	closed     bool
	// changed is closed and replaced whenever a Profile's pool gains a parked
	// guest, records a failure or changes its target, which wakes the claims
	// waiting for a replacement.
	changed chan struct{}
	ctx     context.Context
	cancel  context.CancelFunc
}

func newWarmPoolManager(factory warmSlotFactory) *warmPoolManager {
	ctx, cancel := context.WithCancel(context.Background())
	return &warmPoolManager{
		bootSem:  make(chan struct{}, maxConcurrentWarmBoots),
		profiles: make(map[string]*warmPoolState), factory: factory, ctx: ctx, cancel: cancel,
		changed: make(chan struct{}),
	}
}

func closeSlotsParallel(ctx context.Context, slots []warmSlot) error {
	if len(slots) == 0 {
		return nil
	}
	if len(slots) == 1 {
		return slots[0].Close(ctx)
	}
	errs := make([]error, len(slots))
	var wg sync.WaitGroup
	for i, slot := range slots {
		wg.Add(1)
		go func(idx int, target warmSlot) {
			defer wg.Done()
			errs[idx] = target.Close(ctx)
		}(i, slot)
	}
	wg.Wait()
	return errors.Join(errs...)
}

// changedLocked wakes every waiting claim so it rereads the pool. The caller
// holds p.mu.
func (p *warmPoolManager) changedLocked() {
	close(p.changed)
	p.changed = make(chan struct{})
}

// prepare is what `runner-center-runtime prepare` reports for a Profile.
// prepareImage does the host's part, such as pulling the Image Release, and
// returns the actions/runner version the image carries. The status it returns
// is always explicit: a pool's counts, NoWarmPool, or WarmPoolFailed.
// testdata/prepare-*.golden.json records it for each warm-pool state.
func (p *warmPoolManager) prepare(
	ctx context.Context,
	profile executor.Profile,
	prepareImage func(context.Context, executor.Profile) (string, error),
) (executor.WarmPoolStatus, error) {
	runnerVersion, err := prepareImage(ctx, profile)
	if err != nil {
		return executor.WarmPoolFailed(err), err
	}
	status, err := p.Configure(ctx, profile)
	status.RunnerVersion = runnerVersion
	return status, err
}

func (p *warmPoolManager) Configure(
	ctx context.Context,
	profile executor.Profile,
) (executor.WarmPoolStatus, error) {
	if err := profile.Validate(); err != nil {
		return executor.WarmPoolFailed(err), err
	}
	if profile.WarmPool == 0 {
		// A Profile without a pool owns its target of zero. Guests claimed
		// before the target dropped to zero drain like any lowered target, so
		// Status still counts them and still reports the pool healthy.
		if err := p.Remove(ctx, profile.Name); err != nil {
			return executor.WarmPoolFailed(err), err
		}
		return p.Status(profile.Name), nil
	}

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return executor.WarmPoolFailed(errWarmPoolShutdown), errWarmPoolShutdown
	}
	state := p.profiles[profile.Name]
	var obsolete []warmSlot
	if state == nil {
		state = newWarmPoolState(profile)
		p.profiles[profile.Name] = state
	} else if !sameWarmProfile(state.profile, profile) {
		if len(state.claimed) > 0 {
			state.lastErr = errors.New("profile changed while a warm microVM is claimed")
			p.changedLocked()
			status := statusOf(state)
			p.mu.Unlock()
			return status, state.lastErr
		}
		for _, slot := range state.idle {
			obsolete = append(obsolete, slot)
		}
		state.idle = make(map[uint64]warmSlot)
		state.forgetExits()
		state.profile = profile
	}
	state.profile.WarmPool = profile.WarmPool
	state.lastErr = nil
	p.changedLocked()
	p.mu.Unlock()
	if err := closeSlotsParallel(context.WithoutCancel(ctx), obsolete); err != nil {
		err = fmt.Errorf("replace stale parked microVM: %w", err)
		p.mu.Lock()
		if current := p.profiles[profile.Name]; current != nil {
			current.lastErr = err
		}
		p.changedLocked()
		p.mu.Unlock()
		return p.Status(profile.Name), err
	}

	if err := p.reconcile(ctx, profile.Name); err != nil {
		return p.Status(profile.Name), err
	}
	return p.Status(profile.Name), nil
}

func sameWarmProfile(left, right executor.Profile) bool {
	return left.Name == right.Name &&
		left.ImageRelease == right.ImageRelease &&
		left.VCPUs == right.VCPUs &&
		left.MemoryMiB == right.MemoryMiB &&
		sameEgress(left.Egress, right.Egress)
}

// sameEgress compares two egress policies in canonical form. A parked guest is
// already in its Profile's per-guest sets, so one booted under another policy
// is not the same capacity.
func sameEgress(left, right netpolicy.ProfileEgress) bool {
	left, right = left.Normalized(), right.Normalized()
	return left.Mode == right.Mode &&
		slices.Equal(left.Presets, right.Presets) &&
		slices.Equal(left.Domains, right.Domains) &&
		slices.Equal(left.CIDRs, right.CIDRs)
}

func (p *warmPoolManager) reconcile(ctx context.Context, profileName string) error {
	for {
		p.mu.Lock()
		state := p.profiles[profileName]
		if state == nil || p.closed {
			p.mu.Unlock()
			return nil
		}
		owned := len(state.idle) + len(state.claimed)
		target := state.profile.WarmPool
		if owned == target {
			state.booted()
			p.mu.Unlock()
			return nil
		}
		if owned > target {
			excess := min(owned-target, len(state.idle))
			// Every guest is claimed: a target lowered below the claimed count.
			// That is a planned drain. Each release reconciles again and shrinks
			// the pool toward the target, and meanwhile a claim is a miss.
			if excess == 0 {
				p.mu.Unlock()
				return nil
			}
			toClose := make([]warmSlot, 0, excess)
			for id, slot := range state.idle {
				delete(state.idle, id)
				delete(state.replacesExit, id)
				toClose = append(toClose, slot)
				if len(toClose) == excess {
					break
				}
			}
			p.changedLocked()
			p.mu.Unlock()
			if err := closeSlotsParallel(ctx, toClose); err != nil {
				return fmt.Errorf("drain parked microVM: %w", err)
			}
			continue
		}

		// Reserve every slot still missing up to target, counting inFlight so
		// concurrent reconciles never over-provision past target.
		needed := target - (owned + state.inFlight)
		if needed <= 0 {
			// Another reconcile already owns the in-flight boot(s); wait until
			// they land, fail, or ctx/shutdown cancels. errParkedExitRepeated
			// stays recorded on Status while the pool finishes refilling.
			if state.lastErr != nil && !errors.Is(state.lastErr, errParkedExitRepeated) {
				err := state.lastErr
				p.mu.Unlock()
				return err
			}
			changed := p.changed
			p.mu.Unlock()
			select {
			case <-changed:
				continue
			case <-ctx.Done():
				return ctx.Err()
			case <-p.ctx.Done():
				return errWarmPoolShutdown
			}
		}

		originState := state
		profile := state.profile
		ids := make([]uint64, needed)
		for i := range needed {
			p.nextID++
			ids[i] = p.nextID
		}
		originState.inFlight += needed
		p.inFlightWG.Add(needed)
		p.mu.Unlock()

		var (
			batchWG     sync.WaitGroup
			batchFailed atomic.Bool
			errMu       sync.Mutex
			firstErr    error
		)
		for _, id := range ids {
			batchWG.Add(1)
			go func(slotID uint64) {
				defer batchWG.Done()
				defer p.inFlightWG.Done()

				err := p.bootWarmSlot(ctx, profileName, originState, profile, slotID, &batchFailed)
				if err != nil {
					batchFailed.Store(true)
					errMu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					errMu.Unlock()
				}
			}(id)
		}
		batchWG.Wait()
		if firstErr != nil {
			p.mu.Lock()
			if current := p.profiles[profileName]; current == originState &&
				!p.closed && sameWarmProfile(current.profile, profile) &&
				!errors.Is(current.lastErr, errParkedExitRepeated) {
				current.lastErr = firstErr
				p.changedLocked()
			}
			p.mu.Unlock()
			return firstErr
		}
	}
}

func (p *warmPoolManager) bootWarmSlot(
	ctx context.Context,
	profileName string,
	originState *warmPoolState,
	profile executor.Profile,
	id uint64,
	batchFailed *atomic.Bool,
) error {
	releaseInFlight := func() {
		p.mu.Lock()
		if originState.inFlight > 0 {
			originState.inFlight--
		}
		p.changedLocked()
		p.mu.Unlock()
	}

	select {
	case p.bootSem <- struct{}{}:
		defer func() { <-p.bootSem }()
	case <-ctx.Done():
		batchFailed.Store(true)
		releaseInFlight()
		return fmt.Errorf("create parked microVM: %w", ctx.Err())
	case <-p.ctx.Done():
		batchFailed.Store(true)
		releaseInFlight()
		return errWarmPoolShutdown
	}

	factoryContext, cancelFactory := context.WithCancel(ctx)
	stopShutdownCancel := context.AfterFunc(p.ctx, cancelFactory)
	slot, err := p.factory(factoryContext, profile, id)
	stopShutdownCancel()
	cancelFactory()
	if err != nil {
		batchFailed.Store(true)
		wrapped := fmt.Errorf("create parked microVM: %w", err)
		p.mu.Lock()
		if originState.inFlight > 0 {
			originState.inFlight--
		}
		if current := p.profiles[profileName]; current == originState &&
			!p.closed && sameWarmProfile(current.profile, profile) &&
			!errors.Is(current.lastErr, errParkedExitRepeated) {
			current.lastErr = wrapped
		}
		p.changedLocked()
		p.mu.Unlock()
		return wrapped
	}

	p.mu.Lock()
	if originState.inFlight > 0 {
		originState.inFlight--
	}
	state := p.profiles[profileName]
	if state != originState || p.closed || !sameWarmProfile(state.profile, profile) ||
		len(state.idle)+len(state.claimed) >= state.profile.WarmPool {
		p.changedLocked()
		p.mu.Unlock()
		_ = slot.Close(context.WithoutCancel(ctx))
		return nil
	}
	state.idle[id] = slot
	if state.exitsToReplace > 0 {
		state.exitsToReplace--
		state.replacesExit[id] = struct{}{}
	}
	if !batchFailed.Load() {
		state.booted()
	}
	p.changedLocked()
	p.mu.Unlock()
	go p.watchIdle(profileName, id, slot)
	return nil
}

func (p *warmPoolManager) watchIdle(profileName string, id uint64, slot warmSlot) {
	err, ok := <-slot.Done()
	if !ok {
		err = errors.New("parked microVM exited")
	}
	p.mu.Lock()
	state := p.profiles[profileName]
	if state == nil || state.idle[id] != slot {
		p.mu.Unlock()
		return
	}
	delete(state.idle, id)
	if err == nil {
		err = errors.New("parked microVM exited")
	}
	// A parked guest that exits once is replaced like a torn-down one, and
	// claims wait for the replacement. If that replacement exits too before
	// any claim, the pool keeps failing and claims fail the Attempt.
	_, repeated := state.replacesExit[id]
	delete(state.replacesExit, id)
	if len(state.idle)+len(state.claimed) < state.profile.WarmPool {
		state.exitsToReplace++
	}
	if repeated {
		state.lastErr = fmt.Errorf("%w: %w", errParkedExitRepeated, err)
	} else {
		slog.Warn("a parked microVM exited; booting its replacement",
			"profile", profileName, "error", err)
	}
	p.changedLocked()
	p.mu.Unlock()
	go func() { _ = p.reconcile(context.Background(), profileName) }()
}

// Claim hands the Attempt a parked guest of its Profile. The error tells Start
// what to do next:
//
//   - errWarmPoolMiss: the Profile has no pool, or every guest the pool owns is
//     already claimed. That is demand above the target, and Start cold-boots.
//   - any other error: the pool is broken (a guest failed to boot, or the
//     replacement for an exited parked guest exited too), the runtime is
//     shutting down, or the Attempt does not match the pool. The Attempt fails,
//     so a broken pool is not hidden behind cold boots.
//
// While the pool boots the replacement for a torn-down guest or for a parked
// guest that exited once, it owns fewer guests than its target. A claim within
// the target then waits for that replacement instead of failing or
// cold-booting: the slot is the pool's, and a cold boot beside the replacement
// would put one guest more on the host than placement reserved. ctx, the
// Attempt's boot deadline, bounds the wait.
func (p *warmPoolManager) Claim(
	ctx context.Context,
	spec executor.Spec,
) (executor.Lease, error) {
	p.mu.Lock()
	var state *warmPoolState
	var id uint64
	var slot warmSlot
	for {
		// Shutdown destroyed every pool guest; a cold boot now would start a
		// guest while the runtime stops.
		if p.closed {
			p.mu.Unlock()
			return nil, errWarmPoolShutdown
		}
		state = p.profiles[spec.Profile]
		if state == nil || state.profile.WarmPool == 0 {
			p.mu.Unlock()
			return nil, errWarmPoolMiss
		}
		if state.lastErr != nil {
			status := statusOf(state)
			p.mu.Unlock()
			return nil, fmt.Errorf("warm pool is unhealthy: %s", status.Detail)
		}
		if !sameSpecProfile(spec, state.profile) {
			p.mu.Unlock()
			return nil, errors.New("Attempt does not match its prepared warm pool contract") //nolint:staticcheck // ST1005: Attempt is a CONTEXT.md domain term
		}
		if len(state.claimed) >= state.profile.WarmPool {
			p.mu.Unlock()
			return nil, errWarmPoolMiss
		}
		for id, slot = range state.idle {
			break
		}
		if slot != nil {
			break
		}
		changed := p.changed
		p.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return nil, fmt.Errorf("wait for the warm pool to replace a torn-down microVM: %w", ctx.Err())
		case <-p.ctx.Done():
			return nil, errWarmPoolShutdown
		}
		p.mu.Lock()
	}
	delete(state.idle, id)
	delete(state.replacesExit, id)
	state.claimed[id] = slot
	state.attempts[id] = spec.AttemptID
	p.mu.Unlock()

	lease, err := slot.Claim(ctx, spec)
	if err != nil {
		if closeErr := slot.Close(context.WithoutCancel(ctx)); closeErr != nil {
			p.mu.Lock()
			if state := p.profiles[spec.Profile]; state != nil {
				state.lastErr = errors.Join(err, closeErr)
			}
			p.changedLocked()
			p.mu.Unlock()
			return nil, fmt.Errorf(
				"inject single-use metadata and destroy failed parked microVM: %w",
				errors.Join(err, closeErr),
			)
		}
		p.release(spec.Profile, id, slot)
		return nil, fmt.Errorf("inject single-use metadata into parked microVM: %w", err)
	}
	return &warmPoolLease{
		Lease: lease,
		release: func() {
			p.release(spec.Profile, id, slot)
		},
	}, nil
}

func sameSpecProfile(spec executor.Spec, profile executor.Profile) bool {
	return spec.Profile == profile.Name && spec.ImageRelease == profile.ImageRelease &&
		spec.VCPUs == profile.VCPUs && spec.MemoryMiB == profile.MemoryMiB &&
		sameEgress(spec.Egress, profile.Egress)
}

func (p *warmPoolManager) release(profileName string, id uint64, slot warmSlot) {
	p.mu.Lock()
	state := p.profiles[profileName]
	if state != nil && state.claimed[id] == slot {
		delete(state.claimed, id)
		delete(state.attempts, id)
	}
	if state != nil && state.profile.WarmPool == 0 && len(state.idle) == 0 && len(state.claimed) == 0 {
		delete(p.profiles, profileName)
	}
	p.mu.Unlock()
	go func() { _ = p.reconcile(context.Background(), profileName) }()
}

func (p *warmPoolManager) RecoverOrphans(ctx context.Context, liveAttemptIDs []string) error {
	live := make(map[string]struct{}, len(liveAttemptIDs))
	for _, attemptID := range liveAttemptIDs {
		live[attemptID] = struct{}{}
	}
	type orphan struct {
		profile string
		id      uint64
		slot    warmSlot
	}
	var orphans []orphan
	p.mu.Lock()
	for profileName, state := range p.profiles {
		for id, attemptID := range state.attempts {
			if _, ok := live[attemptID]; ok {
				continue
			}
			orphans = append(orphans, orphan{profile: profileName, id: id, slot: state.claimed[id]})
		}
	}
	p.mu.Unlock()
	errs := make([]error, len(orphans))
	var wg sync.WaitGroup
	for i, item := range orphans {
		wg.Add(1)
		go func(idx int, target orphan) {
			defer wg.Done()
			if err := target.slot.Close(ctx); err != nil {
				errs[idx] = err
				return
			}
			p.release(target.profile, target.id, target.slot)
		}(i, item)
	}
	wg.Wait()
	return errors.Join(errs...)
}

func (p *warmPoolManager) Status(profileName string) executor.WarmPoolStatus {
	p.mu.Lock()
	defer p.mu.Unlock()
	state := p.profiles[profileName]
	if state == nil {
		return executor.NoWarmPool()
	}
	return statusOf(state)
}

// parkedTotal counts the parked guests across every Profile's pool.
func (p *warmPoolManager) parkedTotal() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	total := 0
	for _, state := range p.profiles {
		total += len(state.idle)
	}
	return total
}

// imageReleases lists the Image Release of every Profile the pool manages.
func (p *warmPoolManager) imageReleases() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	releases := make([]string, 0, len(p.profiles))
	for _, state := range p.profiles {
		releases = append(releases, state.profile.ImageRelease)
	}
	return releases
}

func (p *warmPoolManager) totalTargetWith(profile executor.Profile) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	total := profile.WarmPool
	for name, state := range p.profiles {
		if name != profile.Name {
			total += state.profile.WarmPool
		}
	}
	return total
}

// warmPoolOwnsTarget reports whether a pool's accounting lets its Profile be
// ready. testdata/warm-pool-ready-cases.json owns the rule.
func warmPoolOwnsTarget(target, parked, claimed int) bool {
	return parked+claimed == target || parked == 0 && claimed > target
}

func statusOf(state *warmPoolState) executor.WarmPoolStatus {
	status := executor.WarmPoolStatus{
		Target:  state.profile.WarmPool,
		Parked:  len(state.idle),
		Claimed: len(state.claimed),
	}
	status.Healthy = warmPoolOwnsTarget(status.Target, status.Parked, status.Claimed) &&
		state.lastErr == nil
	if state.lastErr != nil {
		status.Detail = state.lastErr.Error()
	} else if !status.Healthy {
		status.Detail = fmt.Sprintf(
			"warm pool owns %d of %d microVMs", status.Parked+status.Claimed, status.Target,
		)
	}
	return status
}

func (p *warmPoolManager) Remove(ctx context.Context, profileName string) error {
	p.mu.Lock()
	state := p.profiles[profileName]
	if state == nil {
		p.mu.Unlock()
		return nil
	}
	state.profile.WarmPool = 0
	slots := make([]warmSlot, 0, len(state.idle))
	for _, slot := range state.idle {
		slots = append(slots, slot)
	}
	state.idle = make(map[uint64]warmSlot)
	state.forgetExits()
	if len(state.claimed) == 0 {
		delete(p.profiles, profileName)
	}
	p.changedLocked()
	p.mu.Unlock()
	return closeSlotsParallel(ctx, slots)
}

func (p *warmPoolManager) Shutdown(ctx context.Context) error {
	p.cancel()
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	var slots []warmSlot
	for _, state := range p.profiles {
		for _, slot := range state.idle {
			slots = append(slots, slot)
		}
		for _, slot := range state.claimed {
			slots = append(slots, slot)
		}
	}
	p.profiles = make(map[string]*warmPoolState)
	p.changedLocked()
	p.mu.Unlock()
	// A factory may have been between reserving an ID and publishing its slot.
	// Cancellation makes it unwind; waiting here prevents a late VM from
	// appearing after shutdown has already returned.
	p.inFlightWG.Wait()
	return closeSlotsParallel(ctx, slots)
}

type warmPoolLease struct {
	executor.Lease
	releaseOnce sync.Once
	release     func()
}

func (l *warmPoolLease) Wait(ctx context.Context) (executor.Result, error) {
	result, err := l.Lease.Wait(ctx)
	if ctx.Err() == nil {
		l.releaseOnce.Do(l.release)
	}
	return result, err
}

// ResourceSource passes through to the claimed VM: a warm VM is measured the
// same way as a cold-booted one, from its claim onward.
func (l *warmPoolLease) ResourceSource() (jobmetrics.Source, error) {
	measurable, ok := l.Lease.(executor.Measurable)
	if !ok {
		return nil, errors.New("the claimed microVM cannot be measured")
	}
	return measurable.ResourceSource()
}

func (l *warmPoolLease) Cancel(ctx context.Context) error {
	err := l.Lease.Cancel(ctx)
	l.releaseOnce.Do(l.release)
	return err
}

// EgressRecord forwards to the claimed guest's lease, so a cancelled warm
// Attempt reports its record like a cold one.
func (l *warmPoolLease) EgressRecord() *executor.EgressRecord {
	if recorded, ok := l.Lease.(interface{ EgressRecord() *executor.EgressRecord }); ok {
		return recorded.EgressRecord()
	}
	return nil
}
