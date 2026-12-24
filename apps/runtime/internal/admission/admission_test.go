package admission

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/Fanzzzd/erainfra/internal/golden"
)

// clock is a fake time source. Sleep advances it, so a waiting Attempt moves time forward the
// way a real one would.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func newClock() *clock { return &clock{now: time.Date(2026, 11, 12, 6, 0, 0, 0, time.UTC)} }

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
	return nil
}

func (c *clock) since(start time.Time) time.Duration { return c.Now().Sub(start) }

func gate(t *testing.T, budget Budget, pressure Pressure, c *clock) *Gate {
	t.Helper()
	g, err := New(budget, pressure, Options{Now: c.Now, Sleep: c.Sleep, Poll: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// disk is a host whose io "some" stall share at each moment is rate(elapsed). It integrates the
// rate into the kernel's cumulative counter in 100 ms steps and reports the rate as avg10, so a
// reading looks like /proc/pressure/io at that moment.
type disk struct {
	c     *clock
	start time.Time
	rate  func(elapsed time.Duration) float64
}

func newDisk(c *clock, rate func(time.Duration) float64) *disk {
	return &disk{c: c, start: c.Now(), rate: rate}
}

func (d *disk) read() (PSI, error) {
	elapsed := d.c.since(d.start)
	var total time.Duration
	for at := time.Duration(0); at < elapsed; at += 100 * time.Millisecond {
		step := min(100*time.Millisecond, elapsed-at)
		total += time.Duration(float64(step) * d.rate(at) / 100)
	}
	return PSI{Avg10: d.rate(elapsed), Total: total}, nil
}

func constant(c *clock, percent float64) Pressure {
	return newDisk(c, func(time.Duration) float64 { return percent }).read
}

func admitAtOnce(t *testing.T, g *Gate, n int) {
	t.Helper()
	for i := range n {
		decision, err := g.Admit(context.Background())
		if err != nil || decision != (Decision{}) {
			t.Fatalf("Attempt %d: decision = %+v, %v; want an immediate start", i+1, decision, err)
		}
	}
}

func TestABurstOnAQuietDiskStartsAtOnce(t *testing.T) {
	c := newClock()
	g := gate(t, DefaultBudget(), constant(c, 4), c)
	// payable's usual push is six jobs at once; the largest burst on 2026-11-13 to 16 was eight.
	admitAtOnce(t, g, 8)
	if state := g.State(); state.Starting != 8 || state.MaxStarting != 8 || !state.OverBudget {
		t.Fatalf("state after eight starts = %+v, want 8 starting in a window of 8", state)
	}
}

func TestAnAttemptPastTheWindowWaitsForAStartWindowToEnd(t *testing.T) {
	c := newClock()
	g := gate(t, DefaultBudget(), constant(c, 4), c)
	admitAtOnce(t, g, 8)
	decision, err := g.Admit(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if want := (Decision{Held: 60 * time.Second, Reason: ReasonStarting}); decision != want {
		t.Fatalf("decision = %+v, want %+v", decision, want)
	}
}

// 55% for the first 40 s, the burst ubuntu0 saw at 06:08 on 2026-11-12, then 12%.
func burstThenQuiet(c *clock) Pressure {
	return newDisk(c, func(elapsed time.Duration) float64 {
		if elapsed < 40*time.Second {
			return 55
		}
		return 12
	}).read
}

func TestCongestionHoldsAStartUntilTheMeasuredStallDrops(t *testing.T) {
	c := newClock()
	g := gate(t, DefaultBudget(), burstThenQuiet(c), c)
	decision, err := g.Admit(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// The share over the second after the burst ends is 12%, so the start goes at 41 s; avg10
	// would have stayed over 30% for several more seconds.
	if want := (Decision{Held: 41 * time.Second, Reason: ReasonIOPressure}); decision != want {
		t.Fatalf("decision = %+v, want %+v", decision, want)
	}
}

func TestCongestionHalvesTheWindowOncePerStartWindow(t *testing.T) {
	c := newClock()
	g := gate(t, DefaultBudget(), burstThenQuiet(c), c)
	for range 30 { // 30 s of readings, all congested
		g.State()
		_ = c.Sleep(context.Background(), time.Second)
	}
	if state := g.State(); state.MaxStarting != 4 {
		t.Fatalf("window after 30 s of congestion = %d, want 8 halved once to 4", state.MaxStarting)
	}
}

func TestQuietStartWindowsGrowTheWindowBack(t *testing.T) {
	c := newClock()
	g := gate(t, DefaultBudget(), burstThenQuiet(c), c)
	if _, err := g.Admit(context.Background()); err != nil { // waits out the burst; window 4
		t.Fatal(err)
	}
	_ = c.Sleep(context.Background(), 10*time.Second)
	admitAtOnce(t, g, 3)
	// The first start window ends while three are still open, so it grows the window by one: the
	// window reopens in full only when nothing is starting.
	_ = c.Sleep(context.Background(), 50*time.Second)
	if state := g.State(); state.Starting != 3 || state.MaxStarting != 5 {
		t.Fatalf("state after one quiet start window = %+v, want 3 starting in a window of 5", state)
	}
}

func TestAnIdleQuietDiskReopensTheWindow(t *testing.T) {
	c := newClock()
	g := gate(t, DefaultBudget(), burstThenQuiet(c), c)
	windowAt := func(elapsed time.Duration) int {
		for c.since(time.Date(2026, 11, 12, 6, 0, 0, 0, time.UTC)) < elapsed {
			g.State()
			_ = c.Sleep(context.Background(), time.Second)
		}
		return g.State().MaxStarting
	}
	if window := windowAt(90 * time.Second); window != 4 {
		t.Fatalf("window 50 s after the burst = %d, want it still halved to 4", window)
	}
	// The last congested reading is at 40 s, so a start window without congestion ends at 100 s.
	if window := windowAt(101 * time.Second); window != 8 {
		t.Fatalf("window after an idle, quiet start window = %d, want 8", window)
	}
	admitAtOnce(t, g, 8)
}

func TestAStartAdmittedDuringCongestionDoesNotGrowTheWindow(t *testing.T) {
	c := newClock()
	budget := DefaultBudget()
	budget.MaxHold = 0 // start at once, over budget
	g := gate(t, budget, constant(c, 80), c)
	decision, err := g.Admit(context.Background())
	if err != nil || !decision.Forced {
		t.Fatalf("decision = %+v, %v; want a forced start", decision, err)
	}
	_ = c.Sleep(context.Background(), 61*time.Second)
	if state := g.State(); state.MaxStarting != 2 {
		t.Fatalf("window = %d, want 8 halved twice to 2 and never grown", state.MaxStarting)
	}
}

func TestTheShareIsMeasuredFromTheCounterAndAvg10OnlyWithoutARecentReading(t *testing.T) {
	c := newClock()
	readings := []PSI{
		{Avg10: 20, Total: 100 * time.Second},                      // first: avg10
		{Avg10: 20, Total: 100*time.Second + 500*time.Millisecond}, // 2 s later: 25%
		{Avg10: 20, Total: 100*time.Second + 600*time.Millisecond}, // 0.5 s later: too soon, still 25%
		{Avg10: 7, Total: 200 * time.Second},                       // 20 s later: stale, avg10
	}
	waits := []time.Duration{0, 2 * time.Second, 500 * time.Millisecond, 20 * time.Second}
	want := []float64{20, 25, 25, 7}
	next := 0
	g := gate(t, DefaultBudget(), func() (PSI, error) { return readings[next], nil }, c)
	for i := range readings {
		next = i
		_ = c.Sleep(context.Background(), waits[i])
		if got := g.State().IOSomeAvg10; got != want[i] {
			t.Errorf("reading %d: share = %g, want %g", i+1, got, want[i])
		}
	}
}

func TestMaxHoldStartsTheAttemptOverBudget(t *testing.T) {
	c := newClock()
	g := gate(t, DefaultBudget(), constant(c, 80), c)
	decision, err := g.Admit(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if want := (Decision{Held: 120 * time.Second, Reason: ReasonIOPressure, Forced: true}); decision != want {
		t.Fatalf("decision = %+v, want %+v", decision, want)
	}
	if state := g.State(); state.Held != 0 || state.Starting != 1 {
		t.Fatalf("state = %+v, want the forced Attempt counted as starting", state)
	}
}

func TestACanceledAttemptLeavesTheLine(t *testing.T) {
	c := newClock()
	g := gate(t, DefaultBudget(), constant(c, 80), c)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := g.Admit(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Admit error = %v, want context.Canceled", err)
	}
	if state := g.State(); state.Held != 0 || state.Starting != 0 {
		t.Fatalf("state = %+v, want nothing held or starting", state)
	}
}

func TestOnlyTheFirstWaitingAttemptMayStart(t *testing.T) {
	c := newClock()
	g := gate(t, DefaultBudget(), constant(c, 5), c)
	g.waiting = []uint64{7, 8}
	if got := g.blockedLocked(8, c.Now()); got != ReasonQueued {
		t.Fatalf("second in line blocked by %q, want %q", got, ReasonQueued)
	}
	if got := g.blockedLocked(7, c.Now()); got != "" {
		t.Fatalf("first in line blocked by %q, want nothing", got)
	}
}

func TestUnknownPressureHoldsNothing(t *testing.T) {
	c := newClock()
	g := gate(t, DefaultBudget(), func() (PSI, error) { return PSI{}, os.ErrNotExist }, c)
	decision, err := g.Admit(context.Background())
	if err != nil || decision != (Decision{}) {
		t.Fatalf("decision = %+v, %v; want an immediate start", decision, err)
	}
	if state := g.State(); state.PressureKnown {
		t.Fatalf("state = %+v, want pressure unknown", state)
	}
}

func TestZeroLimitsHoldNothing(t *testing.T) {
	c := newClock()
	g := gate(t, Budget{}, constant(c, 99), c)
	admitAtOnce(t, g, 5)
	if state := g.State(); state.OverBudget {
		t.Fatalf("state = %+v, want an unlimited budget never over", state)
	}
}

func TestBudgetValidation(t *testing.T) {
	for _, budget := range []Budget{
		{MaxStarting: -1},
		{MaxStarting: 2},
		{IOPressureLimit: 101},
		{IOPressureLimit: -1},
		{MaxHold: -time.Second},
	} {
		if err := budget.Validate(); err == nil {
			t.Errorf("Validate(%+v) = nil, want an error", budget)
		}
	}
	if err := DefaultBudget().Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestParseSome(t *testing.T) {
	for _, row := range []struct {
		content string
		want    PSI
		fails   bool
	}{
		{content: "some avg10=4.03 avg60=6.77 avg300=10.64 total=5945908642\nfull avg10=4.02 avg60=6.71 avg300=10.18 total=5720730406\n", want: PSI{Avg10: 4.03, Total: 5945908642 * time.Microsecond}},
		{content: "full avg10=1.00 avg60=0 avg300=0 total=1\nsome avg10=58.10 avg60=40 avg300=20 total=2\n", want: PSI{Avg10: 58.1, Total: 2 * time.Microsecond}},
		{content: "some avg60=6.77 total=1\n", fails: true},
		{content: "some avg10=1.00 avg60=6.77\n", fails: true},
		{content: "some avg10=abc total=1\n", fails: true},
		{content: "some avg10=1.00 total=-5\n", fails: true},
		{content: "", fails: true},
	} {
		got, err := ParseSome(row.content)
		if row.fails {
			if err == nil {
				t.Errorf("ParseSome(%q) = %+v, want an error", row.content, got)
			}
			continue
		}
		if err != nil || got != row.want {
			t.Errorf("ParseSome(%q) = %+v, %v; want %+v", row.content, got, err, row.want)
		}
	}
}

// The Action Runner Agent forwards State in its heartbeat and the control plane validates it.
// Both read this file in their tests, so a renamed field fails there. Regenerate it with
// ERAINFRA_UPDATE_GOLDEN=1 go test ./apps/runtime/internal/admission/.
func TestStateJSONMatchesTheGoldenFileTheAgentAndControlPlaneRead(t *testing.T) {
	c := newClock()
	g := gate(t, DefaultBudget(), constant(c, 41.5), c)
	g.waiting = []uint64{9}
	g.starting = []time.Time{c.Now().Add(-30 * time.Second), c.Now().Add(-10 * time.Second)}
	encoded, err := json.MarshalIndent(g.State(), "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	encoded = append(encoded, '\n')
	golden.Check(
		t,
		filepath.Join("..", "..", "..", "..", "testdata", "admission-state.golden.json"),
		encoded,
		"the Action Runner Agent's and the control plane's tests",
	)
}

func TestStartWindowAlignmentAvoidsFullPollOvershoot(t *testing.T) {
	c := newClock()
	budget := Budget{MaxStarting: 2, StartWindow: 1500 * time.Millisecond, IOPressureLimit: 30, MaxHold: 10 * time.Second}
	g := gate(t, budget, constant(c, 4), c)
	admitAtOnce(t, g, 2)
	// Next Attempt should sleep 1s then 500ms -> exact 1.5s, not 2.0s.
	decision, err := g.Admit(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if want := (Decision{Held: 1500 * time.Millisecond, Reason: ReasonStarting}); decision != want {
		t.Fatalf("decision = %+v, want %+v", decision, want)
	}
}

func TestIOPressureFileIsTheRuntimesOwnCgroup(t *testing.T) {
	const reading = "some avg10=1.00 avg60=1.00 avg300=1.00 total=7\n"
	const unified = "0::/system.slice/runner-center-runtime.service\n"
	for name, test := range map[string]struct {
		membership string
		own        string // content of the cgroup's io.pressure; empty means no file
		wantOwn    bool
	}{
		"unified hierarchy":          {membership: unified, own: reading, wantOwn: true},
		"kernel without cgroup PSI":  {membership: unified},
		"unreadable cgroup pressure": {membership: unified, own: "garbage\n"},
		"v1 controllers":             {membership: "4:memory:/x\n3:cpu,cpuacct:/x\n" + unified, own: reading},
	} {
		t.Run(name, func(t *testing.T) {
			proc, cgroups := t.TempDir(), t.TempDir()
			write := func(path, content string) {
				t.Helper()
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			write(filepath.Join(proc, strconv.Itoa(os.Getpid()), "cgroup"), test.membership)
			own := filepath.Join(cgroups, "system.slice", "runner-center-runtime.service", "io.pressure")
			if test.own != "" {
				write(own, test.own)
			}
			want := filepath.Join(proc, "pressure", "io")
			if test.wantOwn {
				want = own
			}
			if got := IOPressureFile(proc, cgroups); got != want {
				t.Errorf("IOPressureFile = %s, want %s", got, want)
			}
		})
	}
}
