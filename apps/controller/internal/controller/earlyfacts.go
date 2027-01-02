package controller

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/actions/scaleset"
	"golang.org/x/sync/singleflight"

	"github.com/Fanzzzd/erainfra/apps/controller/internal/cachefacts"
	"github.com/Fanzzzd/erainfra/apps/controller/internal/githubapi"
)

// RunRunners lists the runners GitHub has assigned to a workflow run's
// unfinished jobs. *githubapi.Client implements it.
type RunRunners interface {
	RunRunners(ctx context.Context, repository string, runID int64) ([]string, error)
}

// HintSource lists the job hints the cache service holds for runners whose
// names start with one of prefixes. *cachefacts.Client implements it.
type HintSource interface {
	PendingHints(ctx context.Context, prefixes []string) ([]cachefacts.Hint, error)
}

// The poller finds both by type assertion on the Scaler's options, so these
// keep the controller's real clients from silently losing them.
var (
	_ RunRunners = (*githubapi.Client)(nil)
	_ HintSource = (*cachefacts.Client)(nil)
)

// Early facts. GitHub's JobStarted message reaches the controller 7 to 38
// seconds after the job starts on its runner (measured 2026-11-10, with the
// listener's long poll open the whole time), and the scale set gets no
// JobAvailable for a job GitHub hands to an idle runner. So a job's first cache
// request used to wait that long for its facts.
//
// The guest reads its run from the runner's job message the moment the job
// starts and sends it to the cache service as a hint. The controller lists the
// hints of its own runners, asks GitHub whether that runner is assigned to a job
// of that run, and only then publishes the facts. The hint picks which GitHub
// record to read; GitHub's record is what binds the runner to the run.
// JobStarted still publishes the same facts afterwards, as the fallback.
const (
	defaultHintPoll = time.Second
	// GitHub can list the job a moment after the runner starts it, and the job's
	// checkout waits for its facts. So a hint GitHub did not confirm is checked
	// again on each of the next hintQuickRetries polls, and every hintRetry after
	// that.
	hintQuickRetries = 3
	hintRetry        = 5 * time.Second
)

// hintCheck is what the poller remembers about one runner's hint.
type hintCheck struct {
	mu sync.Mutex
	// last is when the latest check started or, once it is over, ended.
	last time.Time
	// count is how many checks have started.
	count int
	// busy is true while a check runs, its push included.
	busy bool
	// unlisted is true when the latest check found that GitHub does not list the
	// runner. Only then is a quick retry useful.
	unlisted bool
}

// start reports whether a hint is due for a check, and starts it if so. asked is
// when the poll that returned the hint began. A hint listed before the latest
// check ended says nothing about what that check achieved, however late the list
// arrives.
func (c *hintCheck) start(asked time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	quick := c.count == 0 || c.unlisted && c.count <= hintQuickRetries
	if c.busy || !quick && asked.Sub(c.last) < hintRetry {
		return false
	}
	c.last, c.busy, c.unlisted = asked, true, false
	c.count++
	return true
}

func (c *hintCheck) end(unlisted bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.last, c.busy, c.unlisted = time.Now(), false, unlisted
}

func (c *hintCheck) stale(now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.busy && now.Sub(c.last) > 15*time.Minute
}

// checkedHint is a hint whose check has started.
type checkedHint struct {
	cachefacts.Hint
	check *hintCheck
}

// RunHintPoller polls the cache service for the hints of runners named with
// runnerPrefix until ctx ends. It returns at once when the Scaler has no cache
// publisher that lists hints or no GitHub client that lists a run's runners.
func (s *Scaler) RunHintPoller(ctx context.Context, runnerPrefix string) {
	source, ok := s.cache.(HintSource)
	if !ok || runnerPrefix == "" {
		return
	}
	lister, ok := s.runs.(RunRunners)
	if !ok {
		return
	}
	poll := s.hintPoll
	if poll <= 0 {
		poll = defaultHintPoll
	}
	checks := map[string]*hintCheck{}
	var flight singleflight.Group
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	for {
		asked := time.Now()
		hints, err := source.PendingHints(ctx, []string{runnerPrefix})
		if err != nil && ctx.Err() == nil {
			s.logger.Debug("could not list job hints", "error", err)
		}
		var groups map[runRunnersKey][]checkedHint
		for _, hint := range hints {
			owner, name, found := strings.Cut(hint.Repository, "/")
			if !found || owner == "" || name == "" || hint.RunID <= 0 {
				continue
			}
			check := checks[hint.Runner]
			if check == nil {
				check = &hintCheck{}
				checks[hint.Runner] = check
			}
			if !check.start(asked) {
				continue
			}
			if groups == nil {
				groups = make(map[runRunnersKey][]checkedHint)
			}
			key := runRunnersKey{repo: strings.ToLower(hint.Repository), runID: hint.RunID}
			groups[key] = append(groups[key], checkedHint{Hint: hint, check: check})
		}
		for key, grouped := range groups {
			s.publishing.Go(func() {
				s.resolveHintGroup(ctx, lister, &flight, key, grouped)
			})
		}
		for runner, check := range checks {
			if check.stale(asked) {
				delete(checks, runner)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

type runRunnersKey struct {
	repo  string
	runID int64
}

func (k runRunnersKey) flightKey() string {
	return k.repo + "\x00" + strconv.FormatInt(k.runID, 10)
}

// resolveHintGroup checks the hints of one run with GitHub and publishes the
// facts of every runner GitHub confirms. It ends the check of each hint.
func (s *Scaler) resolveHintGroup(
	ctx context.Context,
	lister RunRunners,
	flight *singleflight.Group,
	key runRunnersKey,
	hints []checkedHint,
) {
	if len(hints) == 0 {
		return
	}
	read := s.readRunFacts(ctx, hints[0].Hint)
	// Coalesce concurrent RunRunners lookups for the same (repository, runID)
	// across overlapping poll ticks without caching completed results, so a
	// runner GitHub assigns later is still picked up on retry.
	ch := flight.DoChan(key.flightKey(), func() (any, error) {
		lookup, cancel := context.WithTimeout(ctx, s.cacheScopeBudget)
		defer cancel()
		return lister.RunRunners(lookup, hints[0].Repository, key.runID)
	})
	var (
		runners []string
		err     error
	)
	select {
	case res := <-ch:
		err = res.Err
		if err == nil {
			runners, _ = res.Val.([]string)
		}
	case <-ctx.Done():
		err = ctx.Err()
	}
	if err != nil {
		for _, hint := range hints {
			s.logger.Debug("could not check a job hint with GitHub; JobStarted will publish the facts",
				"runner", hint.Runner, "repository", hint.Repository, "runID", hint.RunID, "error", err)
			hint.check.end(false)
		}
		return
	}
	for _, hint := range hints {
		if !slices.Contains(runners, hint.Runner) {
			s.logger.Info("GitHub does not list this runner in the hinted run yet",
				"runner", hint.Runner, "repository", hint.Repository, "runID", hint.RunID)
			hint.check.end(true)
			continue
		}
		s.publishing.Go(func() {
			defer hint.check.end(false)
			s.publishEarlyFacts(ctx, hint.Hint, read)
		})
	}
}

// readRunFacts starts the lookups behind a run's facts while GitHub is still being
// asked which runners the run has, and returns a function that waits for their
// result. So the facts of a branch push usually wait for two GitHub round trips
// instead of four. It publishes nothing: only a confirmed runner gets the facts,
// which name no runner until then.
func (s *Scaler) readRunFacts(ctx context.Context, hint cachefacts.Hint) func() (cachefacts.Facts, error) {
	lookup, cancel := context.WithTimeout(ctx, s.cacheScopeBudget)
	runs := defaultBranchOnce{WorkflowRuns: s.runs, read: sync.OnceValues(func() (string, error) {
		return s.runs.DefaultBranch(lookup, hint.Repository)
	})}
	owner, name, _ := strings.Cut(hint.Repository, "/")
	started := scaleset.JobStarted{JobMessageBase: scaleset.JobMessageBase{
		OwnerName: owner, RepositoryName: name, WorkflowRunID: hint.RunID,
	}}
	var (
		facts cachefacts.Facts
		err   error
	)
	done := make(chan struct{})
	s.publishing.Go(func() {
		defer cancel()
		var ahead sync.WaitGroup
		ahead.Go(func() { _, _ = runs.read() })
		var run githubapi.WorkflowRun
		if run, err = workflowRunOf(lookup, s.runs, &started); err == nil {
			facts, err = cacheFactsFromRun(lookup, runs, &started, run)
		}
		close(done)
		ahead.Wait()
	})
	return func() (cachefacts.Facts, error) {
		<-done
		return facts, err
	}
}

// defaultBranchOnce is a WorkflowRuns whose default branch is looked up ahead,
// one time.
type defaultBranchOnce struct {
	WorkflowRuns
	read func() (string, error)
}

func (o defaultBranchOnce) DefaultBranch(context.Context, string) (string, error) { return o.read() }

// publishEarlyFacts publishes the facts of one runner GitHub confirmed. Facts
// read could not establish are left to JobStarted, which publishes cold facts in
// that case.
func (s *Scaler) publishEarlyFacts(ctx context.Context, hint cachefacts.Hint, read func() (cachefacts.Facts, error)) {
	facts, err := read()
	if err != nil {
		s.logger.Debug("could not establish early cache facts; JobStarted will publish them",
			"runner", hint.Runner, "workflowRunID", hint.RunID, "error", err)
		return
	}
	facts.Runner, facts.Repository = hint.Runner, hint.Repository
	attempts, err := s.pushCacheFacts(ctx, facts)
	if err != nil {
		s.logger.Warn("could not publish early cache facts; JobStarted will publish them",
			"runner", hint.Runner, "attempts", attempts, "error", err)
		return
	}
	s.logger.Info("published cache facts early",
		"runner", facts.Runner, "repository", facts.Repository, "event", facts.Event,
		"ref", facts.Ref, "defaultBranch", facts.DefaultBranch, "attempts", attempts)
}
