package controller

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Fanzzzd/erainfra/apps/controller/internal/fleet"
	"github.com/actions/scaleset"
	"github.com/actions/scaleset/listener"
)

// scriptedQueue is a message session that answers each poll from a script and
// records what the listener and the Scaler do with it.
type scriptedQueue struct {
	statistics *scaleset.RunnerScaleSetStatistic
	polls      []func() (*scaleset.RunnerScaleSetMessage, error)
	acquireErr error

	acquired [][]int64
	deleted  []int
}

func (q *scriptedQueue) Session() scaleset.RunnerScaleSetSession {
	var session scaleset.RunnerScaleSetSession
	session.SessionID[0] = 1
	session.Statistics = q.statistics
	return session
}

func (q *scriptedQueue) GetMessage(context.Context, int, int) (*scaleset.RunnerScaleSetMessage, error) {
	next := q.polls[0]
	q.polls = q.polls[1:]
	return next()
}

func (q *scriptedQueue) DeleteMessage(_ context.Context, messageID int) error {
	q.deleted = append(q.deleted, messageID)
	return nil
}

func (q *scriptedQueue) AcquireJobs(_ context.Context, ids []int64) ([]int64, error) {
	q.acquired = append(q.acquired, ids)
	return ids, q.acquireErr
}

func runScripted(t *testing.T, scaler *Scaler, queue *scriptedQueue) error {
	t.Helper()
	l, err := listener.New(queue, listener.Config{ScaleSetID: 1, MaxRunners: 4})
	if err != nil {
		t.Fatal(err)
	}
	return l.Run(t.Context(), scaler.ForSession(queue, nil))
}

func request(id int64) scaleset.JobMessageBase {
	return scaleset.JobMessageBase{RunnerRequestID: id}
}

// The listener hands the Scaler whole messages. The session adapter must still
// converge on the session's statistics before the first poll, take every job
// on offer, record the lifecycle messages, and keep converging on the last
// statistics while the long poll comes back empty.
func TestSessionScalerAcquiresRecordsAndConverges(t *testing.T) {
	store := &fakeStore{}
	scaler, err := NewScaler(validConfig("erainfra-4vcpu-ubuntu-2404", 4), store, &fakeIssuer{},
		names("erainfra-4vcpu-ubuntu-2404-a", "erainfra-4vcpu-ubuntu-2404-b", "erainfra-4vcpu-ubuntu-2404-c", "erainfra-4vcpu-ubuntu-2404-d"))
	if err != nil {
		t.Fatal(err)
	}
	stop := errors.New("end of script")
	queue := &scriptedQueue{statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1}}
	queue.polls = []func() (*scaleset.RunnerScaleSetMessage, error){
		func() (*scaleset.RunnerScaleSetMessage, error) {
			if len(store.created) != 1 {
				t.Errorf("before the first poll: created %d attempts, want 1 from the session statistics", len(store.created))
			}
			return &scaleset.RunnerScaleSetMessage{
				MessageID:            1,
				Statistics:           &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 2},
				JobAvailableMessages: []*scaleset.JobAvailable{{JobMessageBase: request(11)}, {JobMessageBase: request(12)}},
				JobStartedMessages:   []*scaleset.JobStarted{{RunnerName: "erainfra-4vcpu-ubuntu-2404-a", JobMessageBase: request(11)}},
				JobCompletedMessages: []*scaleset.JobCompleted{
					{RunnerName: "erainfra-4vcpu-ubuntu-2404-a", Result: "succeeded", JobMessageBase: request(11)},
				},
			}, nil
		},
		func() (*scaleset.RunnerScaleSetMessage, error) {
			if len(store.created) != 2 {
				t.Errorf("after message 1: created %d attempts, want 2", len(store.created))
			}
			// The completed Attempt leaves the active set. The empty poll that
			// follows must replace it from the statistics message 1 carried.
			store.active = store.active[1:]
			return nil, nil
		},
		func() (*scaleset.RunnerScaleSetMessage, error) { return nil, stop },
	}

	if err := runScripted(t, scaler, queue); !errors.Is(err, stop) {
		t.Fatalf("Run = %v, want the scripted stop", err)
	}
	if !reflect.DeepEqual(queue.acquired, [][]int64{{11, 12}}) {
		t.Fatalf("acquired = %v, want [[11 12]]", queue.acquired)
	}
	if !reflect.DeepEqual(queue.deleted, []int{1}) {
		t.Fatalf("acked = %v, want [1]", queue.deleted)
	}
	if started := store.startedEvents(true); len(started) != 1 || started[0].RunnerName != "erainfra-4vcpu-ubuntu-2404-a" {
		t.Fatalf("started = %+v", started)
	}
	if len(store.completed) != 1 || store.completed[0].Result != "succeeded" {
		t.Fatalf("completed = %+v", store.completed)
	}
	if len(store.created) != 3 {
		t.Fatalf("created %d attempts, want 3: the empty poll did not reconverge", len(store.created))
	}
}

// A message the Scaler could not handle is not acked, so GitHub delivers it
// again on the next poll.
func TestSessionScalerLeavesAFailedMessageUnacked(t *testing.T) {
	store := &fakeStore{}
	scaler, err := NewScaler(validConfig("erainfra-4vcpu-ubuntu-2404", 4), store, &fakeIssuer{}, names("erainfra-4vcpu-ubuntu-2404-a"))
	if err != nil {
		t.Fatal(err)
	}
	refused := errors.New("acquire refused")
	queue := &scriptedQueue{statistics: &scaleset.RunnerScaleSetStatistic{}, acquireErr: refused}
	queue.polls = []func() (*scaleset.RunnerScaleSetMessage, error){
		func() (*scaleset.RunnerScaleSetMessage, error) {
			return &scaleset.RunnerScaleSetMessage{
				MessageID:            5,
				Statistics:           &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1},
				JobAvailableMessages: []*scaleset.JobAvailable{{JobMessageBase: request(21)}},
			}, nil
		},
	}
	if err := runScripted(t, scaler, queue); !errors.Is(err, refused) {
		t.Fatalf("Run = %v, want the acquire error", err)
	}
	if len(queue.deleted) != 0 {
		t.Fatalf("acked %v after a failed message", queue.deleted)
	}
	if len(store.created) != 0 {
		t.Fatalf("created %d attempts after the acquire failed; the message stops there", len(store.created))
	}
}

// A failure inside a concurrent JobStarted or JobCompleted batch leaves the
// message unacked and stops before convergence.
func TestSessionScalerLeavesAFailedLifecycleBatchUnacked(t *testing.T) {
	for _, phase := range []string{"started", "completed"} {
		t.Run(phase, func(t *testing.T) {
			store := &fakeStore{}
			wantErr := errors.New(phase + " failed")
			if phase == "started" {
				store.startedError = wantErr
			} else {
				store.completedError = wantErr
			}
			scaler, err := NewScaler(validConfig("erainfra-4vcpu-ubuntu-2404", 4), store, &fakeIssuer{}, names("a", "b"))
			if err != nil {
				t.Fatal(err)
			}
			queue := &scriptedQueue{statistics: &scaleset.RunnerScaleSetStatistic{}}
			queue.polls = []func() (*scaleset.RunnerScaleSetMessage, error){
				func() (*scaleset.RunnerScaleSetMessage, error) {
					return &scaleset.RunnerScaleSetMessage{
						MessageID:  9,
						Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 2},
						JobStartedMessages: []*scaleset.JobStarted{
							{RunnerName: "r-1", JobMessageBase: request(1)},
							{RunnerName: "r-2", JobMessageBase: request(2)},
						},
						JobCompletedMessages: []*scaleset.JobCompleted{
							{RunnerName: "r-1", Result: "succeeded", JobMessageBase: request(1)},
							{RunnerName: "r-2", Result: "succeeded", JobMessageBase: request(2)},
						},
					}, nil
				},
			}
			if err := runScripted(t, scaler, queue); !errors.Is(err, wantErr) {
				t.Fatalf("Run = %v, want %v", err, wantErr)
			}
			if len(queue.deleted) != 0 {
				t.Fatalf("acked %v after %s failure", queue.deleted, phase)
			}
			if len(store.created) != 0 {
				t.Fatalf("converged and created %d attempts after %s failure", len(store.created), phase)
			}
		})
	}
}

type phaseTrackingStore struct {
	*fakeStore
	delay           time.Duration
	startTracker    *concurrencyTracker
	completeTrack   *concurrencyTracker
	startedDone     atomic.Int64
	startedWant     int64
	completedDone   atomic.Int64
	completedWant   int64
	orderViolated   atomic.Bool
	acquiredInProg  atomic.Bool
	acquiredDone    atomic.Bool
	overlapped      atomic.Bool
	acquiredEntered chan struct{}
	acquiredRelease chan struct{}
	requireAcquired bool
}

func (s *phaseTrackingStore) RecordJobsAcquired(context.Context, string, []fleet.AcquiredJob) error {
	s.acquiredInProg.Store(true)
	defer s.acquiredInProg.Store(false)
	if s.acquiredEntered != nil {
		close(s.acquiredEntered)
		<-s.acquiredRelease
	} else {
		time.Sleep(s.delay)
	}
	s.acquiredDone.Store(true)
	return nil
}

func (s *phaseTrackingStore) MarkJobStarted(ctx context.Context, event fleet.JobStarted) error {
	if s.requireAcquired && !s.acquiredDone.Load() {
		s.orderViolated.Store(true)
	}
	s.startTracker.enter()
	defer s.startTracker.leave()
	time.Sleep(s.delay)
	err := s.fakeStore.MarkJobStarted(ctx, event)
	s.startedDone.Add(1)
	return err
}

func (s *phaseTrackingStore) MarkJobCompleted(ctx context.Context, event fleet.JobCompleted) error {
	if s.requireAcquired && !s.acquiredDone.Load() {
		s.orderViolated.Store(true)
	}
	if s.startedDone.Load() < s.startedWant {
		s.orderViolated.Store(true)
	}
	s.completeTrack.enter()
	defer s.completeTrack.leave()
	time.Sleep(s.delay)
	err := s.fakeStore.MarkJobCompleted(ctx, event)
	s.completedDone.Add(1)
	return err
}

func (s *phaseTrackingStore) ListRunnerCleanups(ctx context.Context, profile string) ([]fleet.RunnerCleanup, error) {
	if s.startedDone.Load() < s.startedWant || s.completedDone.Load() < s.completedWant {
		s.orderViolated.Store(true)
	}
	if s.acquiredEntered != nil {
		select {
		case <-s.acquiredEntered:
			s.overlapped.Store(true)
			close(s.acquiredRelease)
		case <-time.After(time.Second):
		}
	}
	return s.fakeStore.ListRunnerCleanups(ctx, profile)
}

func TestSessionScalerBatchesLifecycleConcurrentlyInPhaseOrder(t *testing.T) {
	const batch = 12
	store := &phaseTrackingStore{
		fakeStore:     &fakeStore{},
		delay:         10 * time.Millisecond,
		startTracker:  &concurrencyTracker{},
		completeTrack: &concurrencyTracker{},
		startedWant:   batch,
		completedWant: batch,
	}
	scaler, err := NewScaler(validConfig("erainfra-4vcpu-ubuntu-2404", 16), store, &fakeIssuer{}, names("unused"))
	if err != nil {
		t.Fatal(err)
	}
	sess := scaler.ForSession(&scriptedQueue{}, nil)
	started := make([]*scaleset.JobStarted, batch)
	completed := make([]*scaleset.JobCompleted, batch)
	for i := range batch {
		started[i] = &scaleset.JobStarted{RunnerName: fmt.Sprintf("r-%d", i), JobMessageBase: request(int64(i + 1))}
		completed[i] = &scaleset.JobCompleted{RunnerName: fmt.Sprintf("r-%d", i), Result: "succeeded", JobMessageBase: request(int64(i + 1))}
	}
	if err := sess.Scale(t.Context(), &scaleset.RunnerScaleSetMessage{
		MessageID:            1,
		Statistics:           &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 0},
		JobStartedMessages:   started,
		JobCompletedMessages: completed,
	}); err != nil {
		t.Fatal(err)
	}
	if store.orderViolated.Load() {
		t.Fatal("phase ordering violated: JobStarted -> JobCompleted -> converge must hold")
	}
	if peak := store.startTracker.peak.Load(); peak < 2 || peak > maxDispatchConcurrency {
		t.Fatalf("JobStarted peak concurrency = %d, want in [2, %d]", peak, maxDispatchConcurrency)
	}
	if peak := store.completeTrack.peak.Load(); peak < 2 || peak > maxDispatchConcurrency {
		t.Fatalf("JobCompleted peak concurrency = %d, want in [2, %d]", peak, maxDispatchConcurrency)
	}
}

func TestSessionScalerOverlapsRecordAcquiredWithConverge(t *testing.T) {
	store := &phaseTrackingStore{
		fakeStore:       &fakeStore{},
		startTracker:    &concurrencyTracker{},
		completeTrack:   &concurrencyTracker{},
		acquiredEntered: make(chan struct{}),
		acquiredRelease: make(chan struct{}),
	}
	scaler, err := NewScaler(validConfig("erainfra-4vcpu-ubuntu-2404", 4), store, &fakeIssuer{}, names("rc-1"))
	if err != nil {
		t.Fatal(err)
	}
	q := &scriptedQueue{}
	sess := scaler.ForSession(q, nil)
	if err := sess.Scale(t.Context(), &scaleset.RunnerScaleSetMessage{
		MessageID:            1,
		Statistics:           &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1},
		JobAvailableMessages: []*scaleset.JobAvailable{{JobMessageBase: request(55)}},
	}); err != nil {
		t.Fatal(err)
	}
	if !store.overlapped.Load() {
		t.Fatal("RecordJobsAcquired did not overlap with converge")
	}
	if store.acquiredInProg.Load() {
		t.Fatal("RecordJobsAcquired was still running after Scale returned")
	}
}

// When a RunnerRequestID appears in both JobAvailableMessages and a lifecycle
// message of the same batch, RecordJobsAcquired must finish before MarkJobStarted
// or MarkJobCompleted settles it on the control plane.
func TestSessionScalerSerializesOverlappingRecordAcquiredBeforeLifecycle(t *testing.T) {
	cases := []struct {
		name      string
		started   []*scaleset.JobStarted
		completed []*scaleset.JobCompleted
	}{
		{
			name:    "overlaps JobStarted",
			started: []*scaleset.JobStarted{{RunnerName: "rc-1", JobMessageBase: request(77)}},
		},
		{
			name:      "overlaps JobCompleted",
			completed: []*scaleset.JobCompleted{{RunnerName: "rc-1", Result: "canceled", JobMessageBase: request(77)}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &phaseTrackingStore{
				fakeStore:       &fakeStore{},
				delay:           15 * time.Millisecond,
				startTracker:    &concurrencyTracker{},
				completeTrack:   &concurrencyTracker{},
				startedWant:     int64(len(tc.started)),
				completedWant:   int64(len(tc.completed)),
				requireAcquired: true,
			}
			scaler, err := NewScaler(validConfig("erainfra-4vcpu-ubuntu-2404", 4), store, &fakeIssuer{}, names("rc-1"))
			if err != nil {
				t.Fatal(err)
			}
			sess := scaler.ForSession(&scriptedQueue{}, nil)
			if err := sess.Scale(t.Context(), &scaleset.RunnerScaleSetMessage{
				MessageID:            1,
				Statistics:           &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 0},
				JobAvailableMessages: []*scaleset.JobAvailable{{JobMessageBase: request(77)}},
				JobStartedMessages:   tc.started,
				JobCompletedMessages: tc.completed,
			}); err != nil {
				t.Fatal(err)
			}
			if !store.acquiredDone.Load() {
				t.Fatal("RecordJobsAcquired did not run")
			}
			if store.orderViolated.Load() {
				t.Fatal("lifecycle call ran before overlapping RecordJobsAcquired completed")
			}
		})
	}
}
