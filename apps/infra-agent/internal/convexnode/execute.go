package convexnode

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/Fanzzzd/erainfra/apps/infra-agent/internal/agent"
)

var appNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
var imagePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/:@-]{0,511}$`)
var envNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// Payload is a claimed command's work, built by Convex from its own rows. Spec and build payloads
// come from the deploy pipeline (packages/backend/convex/infra/pipeline.ts): a source to fetch, a
// build context inside it and the image to push. None of them carries argv.
type Payload struct {
	Kind      string             `json:"kind"`
	Operation agent.Operation    `json:"operation"`
	App       string             `json:"app"`
	Services  []agent.Service    `json:"services"`
	Service   string             `json:"service"`
	Source    agent.ConvexSource `json:"source"`
	Dir       string             `json:"dir"`
	Image     string             `json:"image"`
	// Adopt names unlabelled containers this deploy replaces on the operator's word (erainfra deploy
	// --adopt). Convex sends only names this Node's services derive; DeployAppAdopting checks again.
	Adopt []string `json:"adopt"`
}

type Executor interface {
	Execute(context.Context, Payload) string
}

// SpecReader is the spec step. It is separate from Execute because it is the one step that
// returns data, and because it has no effect on the Node, a re-delivered spec command is read
// again rather than replayed from the journal.
type SpecReader interface {
	ReadSpec(context.Context, Payload) (string, error)
}

// LogReader is the log-tail step. Like SpecReader it returns data and has no effect on the Node,
// so it is not journaled; a re-delivered logs command reads the logs again.
type LogReader interface {
	ReadLogs(context.Context, Payload) (output []byte, truncated bool, err error)
}

// MaxLogBytes is how much of a log tail's output is kept, from the end. It matches the control
// plane's MAX_LOG_BYTES (packages/backend/convex/infra/logs.ts), which refuses anything larger.
const MaxLogBytes = 128 * 1024

// maxSpecBytes matches the control plane's spec limit (spec.MAX_SPEC_BYTES).
const maxSpecBytes = 64 * 1024

// LocalExecutor reuses the existing Go allowlist and deployment implementation. Outputs are
// deliberately discarded: logs/child errors may contain secrets and are not command results. The
// one exception is ReadLogs, whose output goes to a row only the requesting operator can read.
type LocalExecutor struct {
	Runner  agent.ShellRunner
	Builder agent.ConvexBuilder
}

var buildDirPattern = regexp.MustCompile(`^[A-Za-z0-9._/-]{0,255}$`)

func validSource(s agent.ConvexSource) bool {
	return (s.Kind == "upload" && s.URL != "") || (s.Kind == "git" && s.Repo != "" && s.Ref != "")
}

func (e LocalExecutor) ReadSpec(ctx context.Context, p Payload) (string, error) {
	if p.Kind != "spec" || !validSource(p.Source) {
		return "", errors.New("invalid spec payload")
	}
	e.Runner.OutputLimit = 16 * 1024
	spec, err := e.Builder.ReadConvexSpec(ctx, e.Runner, p.Source)
	if err != nil {
		// The error names the step, never the source URL or token.
		fmt.Fprintf(os.Stderr, "[erainfra] reading the spec failed: %v\n", err)
	}
	return spec, err
}

// ReadLogs runs the allowlisted `container.logs` or `service.logs` operation and keeps the last
// MaxLogBytes of its output. No other operation can reach this path.
func (e LocalExecutor) ReadLogs(ctx context.Context, p Payload) ([]byte, bool, error) {
	if p.Kind != "logs" || (p.Operation.Name != "container.logs" && p.Operation.Name != "service.logs") {
		return nil, false, errors.New("invalid logs payload")
	}
	cmd, err := agent.Resolve(p.Operation)
	if err != nil {
		return nil, false, err
	}
	return e.Runner.ExecuteTail(ctx, cmd, MaxLogBytes)
}

func (e LocalExecutor) Execute(ctx context.Context, p Payload) string {
	e.Runner.OutputLimit = 16 * 1024
	var err error
	switch p.Kind {
	case "build":
		if !appNamePattern.MatchString(p.App) || !appNamePattern.MatchString(p.Service) || !validSource(p.Source) ||
			!buildDirPattern.MatchString(p.Dir) || strings.HasPrefix(p.Dir, "/") || strings.Contains(p.Dir, "..") ||
			agent.ValidateImageRef(p.Image) != nil {
			return "failure"
		}
		var out string
		out, err = e.Builder.BuildConvexImage(ctx, e.Runner, p.Source, p.Dir, p.Image)
		if err != nil {
			// Build output is the repository's own; it stays in this Node's log and is never
			// uploaded. Bounded by OutputLimit.
			fmt.Fprintf(os.Stderr, "[erainfra] build %s/%s failed: %v\n%s\n", p.App, p.Service, err, out)
		}
	case "operate":
		var cmd agent.Command
		cmd, err = agent.Resolve(p.Operation)
		if err == nil {
			_, err = e.Runner.Execute(ctx, cmd)
		}
	case "deploy":
		if !appNamePattern.MatchString(p.App) || len(p.Services) == 0 || len(p.Services) > 32 {
			return "failure"
		}
		for _, s := range p.Services {
			if !appNamePattern.MatchString(s.Name) || !imagePattern.MatchString(s.Image) {
				return "failure"
			}
			for key, value := range s.Env {
				if !envNamePattern.MatchString(key) || len(value) > 65536 || strings.ContainsAny(value, "\r\n\x00") {
					return "failure"
				}
			}
		}
		if len(p.Adopt) > len(p.Services) {
			return "failure"
		}
		_, err = e.Runner.DeployAppAdopting(ctx, p.App, p.Services, p.Adopt)
		if err != nil {
			// Only the outcome goes to Convex, so this log is where an operator reads why, such as
			// an ownership refusal. The error names the step and Docker objects, never env values:
			// those reach Docker through a 0600 env file, and command output is not in the error.
			fmt.Fprintf(os.Stderr, "[erainfra] deploy %s failed: %v\n", p.App, err)
		}
	default:
		return "failure"
	}
	if ctx.Err() != nil {
		return "unknown"
	}
	if err != nil {
		return "failure"
	}
	return "success"
}

func isReadOnlyCommand(kind string) bool {
	return kind == "spec" || kind == "logs"
}

// dispatchAsync claims newly seen commands before spawning background workers so a 409 lease
// conflict is never counted as forward progress and never spins the poll loop. When the control
// plane rejects a concurrent claim with 409 while this Node already holds an active lease, further
// claims wait until the active lease finishes.
func (c *Client) dispatchAsync(ctx context.Context, cmds []pendingCommand) (bool, error) {
	claimed := false
	var fullErr error
	for _, cmd := range cmds {
		if cmd.ID == "" {
			continue
		}
		slots := c.workSlots
		if isReadOnlyCommand(cmd.Kind) {
			slots = c.readSlots
		}
		c.inFlightMu.Lock()
		if c.nodeLeaseBusy && c.activeClaims > 0 {
			c.inFlightMu.Unlock()
			break
		}
		if _, running := c.inFlight[cmd.ID]; running {
			c.inFlightMu.Unlock()
			continue
		}
		select {
		case slots <- struct{}{}:
			c.inFlight[cmd.ID] = struct{}{}
			c.inFlightMu.Unlock()
		default:
			c.inFlightMu.Unlock()
			continue
		}
		claim, err := c.claimCommand(ctx, cmd)
		if err != nil {
			c.inFlightMu.Lock()
			delete(c.inFlight, cmd.ID)
			var status apiStatusError
			conflict := errors.As(err, &status) && status.status == http.StatusConflict
			serialized := false
			if conflict && c.activeClaims > 0 {
				c.nodeLeaseBusy = true
				serialized = true
			}
			c.inFlightMu.Unlock()
			<-slots
			if conflict {
				if serialized {
					break
				}
				continue
			}
			if errors.Is(err, ErrJournalFull) {
				if fullErr == nil {
					fullErr = err
				}
				continue
			}
			return claimed, err
		}
		c.inFlightMu.Lock()
		c.activeClaims++
		c.inFlightMu.Unlock()
		claimed = true
		c.wg.Add(1)
		go func(cmd pendingCommand, claim commandClaim, slots chan struct{}) {
			defer c.wg.Done()
			defer func() {
				c.inFlightMu.Lock()
				delete(c.inFlight, cmd.ID)
				c.activeClaims--
				wake := false
				if c.activeClaims == 0 && c.nodeLeaseBusy {
					c.nodeLeaseBusy = false
					wake = true
				}
				c.inFlightMu.Unlock()
				<-slots
				if wake {
					select {
					case c.wakePoll <- struct{}{}:
					default:
					}
				}
			}()
			err := c.executeClaimed(ctx, cmd, claim)
			if ctx.Err() != nil {
				return
			}
			var status apiStatusError
			if errors.As(err, &status) && status.status == http.StatusConflict {
				return
			}
			c.setWorkerBlocked(blockedReason(err))
			c.stepLogMu.Lock()
			c.workerLog.observe(c.now(), err, c.logf)
			c.stepLogMu.Unlock()
		}(cmd, claim, slots)
	}
	return claimed, fullErr
}

// acquireLockWithClaim acquires the per-App serialization lock while renewing the Convex command
// claim on RenewInterval. If renewal fails or ctx cancels while waiting, it releases any lock won
// in a select race and returns the error before the caller writes "accepted" to the journal.
func (c *Client) acquireLockWithClaim(ctx context.Context, claim commandClaim, key string) (func(), error) {
	if key == "" {
		return func() {}, nil
	}
	c.appLocksMu.Lock()
	if c.appLocks == nil {
		c.appLocks = make(map[string]chan struct{})
	}
	ch, ok := c.appLocks[key]
	if !ok {
		ch = make(chan struct{}, 1)
		c.appLocks[key] = ch
	}
	c.appLocksMu.Unlock()

	select {
	case ch <- struct{}{}:
		return func() { <-ch }, nil
	default:
	}

	renewCtx, cancelRenew := context.WithCancel(ctx)
	lostLease := make(chan struct{})
	stopped := make(chan struct{})
	var renewErr error
	go func() {
		defer close(stopped)
		ticker := time.NewTicker(c.RenewInterval)
		defer ticker.Stop()
		for {
			select {
			case <-renewCtx.Done():
				return
			case <-ticker.C:
				if err := c.request(renewCtx, "POST", "commands/renew", claim, nil); err != nil {
					if renewCtx.Err() == nil {
						renewErr = err
						close(lostLease)
					}
					return
				}
			}
		}
	}()

	acquired := false
	select {
	case ch <- struct{}{}:
		acquired = true
	case <-lostLease:
	case <-ctx.Done():
	}
	cancelRenew()
	<-stopped

	if renewErr != nil {
		if acquired {
			<-ch
		}
		return nil, renewErr
	}
	if !acquired {
		return nil, ctx.Err()
	}
	return func() { <-ch }, nil
}

func payloadLockKey(p Payload) string {
	switch p.Kind {
	case "deploy":
		if p.App != "" {
			return "app:" + p.App
		}
		return "deploy"
	case "build":
		if p.App != "" {
			return "build:" + p.App + "/" + p.Service
		}
		return ""
	case "operate":
		if p.App != "" {
			return "app:" + p.App
		}
		if name := p.Operation.Args["name"]; name != "" {
			return "op:" + name
		}
		return "operate"
	default:
		return ""
	}
}

func (c *Client) claimCommand(ctx context.Context, cmd pendingCommand) (commandClaim, error) {
	journaled := cmd.Kind != "spec" && cmd.Kind != "logs"
	// The journal is what makes a Node-side effect happen at most once per idempotency key. Convex
	// leases fence only Convex writes; a command can be re-delivered after a lost result or a
	// restart, and its deterministic key (deployment, step, Node for pipeline steps) finds the
	// outcome recorded here, which is reported again instead of building or deploying twice.
	key := c.currentNodeID() + ":" + cmd.Key
	if journaled {
		if _, exists, _ := c.journal.lookup(key, cmd.ID); !exists && c.journal.full() {
			// Make room from keys Convex has already acknowledged before refusing. The command is
			// not claimed, so it holds no lease and the Node's other work is not held up behind it.
			if err := c.sweepJournal(ctx, true); err != nil {
				c.logf("connect-convex: journal status sweep failed: %v", err)
			}
			if c.journal.full() {
				return commandClaim{}, c.journal.fullError()
			}
		}
	}
	var lease struct {
		Epoch      int   `json:"epoch"`
		LeaseUntil int64 `json:"leaseUntil"`
	}
	if err := c.request(ctx, "POST", "commands/claim", map[string]string{"commandId": cmd.ID, "owner": c.owner}, &lease); err != nil {
		return commandClaim{}, err
	}
	return commandClaim{CommandID: cmd.ID, Owner: c.owner, Epoch: lease.Epoch}, nil
}

func (c *Client) execute(ctx context.Context, cmd pendingCommand) error {
	claim, err := c.claimCommand(ctx, cmd)
	if err != nil {
		return err
	}
	return c.executeClaimed(ctx, cmd, claim)
}

func (c *Client) executeClaimed(ctx context.Context, cmd pendingCommand, claim commandClaim) error {
	if cmd.Kind == "spec" {
		return c.executeSpec(ctx, cmd, claim)
	}
	if cmd.Kind == "logs" {
		return c.executeLogs(ctx, cmd, claim)
	}
	key := c.currentNodeID() + ":" + cmd.Key
	outcome, exists, err := c.journal.lookup(key, cmd.ID)
	if err != nil {
		return err
	}
	if !exists {
		var payload Payload
		if err = c.request(ctx, "POST", "commands/payload", claim, &payload); err != nil {
			return err
		}
		if payload.Kind != cmd.Kind {
			return errors.New("command kind mismatch")
		}
		unlock, err := c.acquireLockWithClaim(ctx, claim, payloadLockKey(payload))
		if err != nil {
			return err
		}
		defer unlock()
		if err = c.journal.append(key, cmd.ID, "accepted"); err != nil {
			return err
		}
		outcome = c.withClaim(ctx, claim, executionLimit(cmd.Kind), func(execution context.Context) string {
			return c.exec.Execute(execution, payload)
		})
		if err = c.journal.append(key, cmd.ID, outcome); err != nil {
			return err
		}
	}
	if outcome == outcomeAccepted {
		outcome = outcomeUnknown
	}
	if err = c.request(ctx, "POST", "commands/result", struct {
		commandClaim
		Outcome string `json:"outcome"`
	}{claim, outcome}, nil); err != nil {
		return err
	}
	// The report committed: the command is terminal with this outcome, and Convex refuses to
	// claim a terminal command, so it is never delivered again and its key has nothing left to
	// replay. An unknown outcome is settled too: Convex now shows it on the command and fails the
	// deploy run with "inspect the Node", which is where an operator acts on it.
	if outcome == outcomeUnknown {
		c.logf("connect-convex: command %s (key %s) ended with an unknown outcome: it was interrupted, so its effect may or may not have happened; Convex records it as unknown and it will not run again", cmd.ID, key)
	}
	_, err = c.journal.settle(key, cmd.ID)
	return err
}

// executionLimit bounds one command's run. A build gets 15 minutes; everything else keeps the 10
// minutes this transport has always allowed.
func executionLimit(kind string) time.Duration {
	switch kind {
	case "build":
		return 15 * time.Minute
	case "spec":
		return 2 * time.Minute
	case "logs":
		return time.Minute
	default:
		return 10 * time.Minute
	}
}

// withClaim runs fn while renewing the claim, and cancels it the moment a renewal is refused (a
// cancelled command, a lost App lease or a stale claim). An interrupted run is "unknown".
func (c *Client) withClaim(ctx context.Context, claim commandClaim, limit time.Duration, fn func(context.Context) string) string {
	execution, cancel := context.WithTimeout(ctx, limit)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		ticker := time.NewTicker(c.RenewInterval)
		defer ticker.Stop()
		for {
			select {
			case <-execution.Done():
				return
			case <-ticker.C:
				if err := c.request(execution, "POST", "commands/renew", claim, nil); err != nil {
					cancel()
					return
				}
			}
		}
	}()
	outcome := fn(execution)
	if execution.Err() != nil {
		outcome = "unknown"
	}
	cancel()
	<-stopped
	if outcome != "success" && outcome != "failure" {
		outcome = "unknown"
	}
	return outcome
}

// executeSpec reads the spec file out of a run's source. Reading has no effect on the Node, so it
// is not journaled: a re-delivered spec command reads the source again, which is also the only way
// to report the text, since the journal never stores command data.
func (c *Client) executeSpec(ctx context.Context, cmd pendingCommand, claim commandClaim) error {
	var payload Payload
	if err := c.request(ctx, "POST", "commands/payload", claim, &payload); err != nil {
		return err
	}
	if payload.Kind != cmd.Kind {
		return errors.New("command kind mismatch")
	}
	reader, ok := c.exec.(SpecReader)
	var spec string
	outcome := "failure"
	if ok {
		outcome = c.withClaim(ctx, claim, executionLimit("spec"), func(execution context.Context) string {
			text, err := reader.ReadSpec(execution, payload)
			if err != nil {
				return "failure"
			}
			spec = text
			return "success"
		})
	}
	result := map[string]any{"commandId": claim.CommandID, "owner": claim.Owner, "epoch": claim.Epoch, "outcome": outcome}
	if outcome == "success" && spec != "" {
		if len(spec) > maxSpecBytes {
			result["outcome"] = "failure"
		} else {
			result["spec"] = spec
		}
	}
	return c.request(ctx, "POST", "commands/result", result, nil)
}

// executeLogs reads a log tail an operator asked for and uploads it with the result. It is not
// journaled: reading logs has no effect, and the journal never stores command data, so a
// re-delivered logs command reads the logs again.
func (c *Client) executeLogs(ctx context.Context, cmd pendingCommand, claim commandClaim) error {
	var payload Payload
	if err := c.request(ctx, "POST", "commands/payload", claim, &payload); err != nil {
		return err
	}
	if payload.Kind != cmd.Kind {
		return errors.New("command kind mismatch")
	}
	reader, ok := c.exec.(LogReader)
	var output []byte
	var truncated bool
	outcome := "failure"
	if ok {
		outcome = c.withClaim(ctx, claim, executionLimit("logs"), func(execution context.Context) string {
			out, cut, err := reader.ReadLogs(execution, payload)
			if err != nil {
				return "failure"
			}
			output, truncated = out, cut
			return "success"
		})
	}
	result := map[string]any{"commandId": claim.CommandID, "owner": claim.Owner, "epoch": claim.Epoch, "outcome": outcome}
	if outcome == "success" {
		if len(output) > MaxLogBytes {
			output, truncated = output[len(output)-MaxLogBytes:], true
		}
		result["output"] = base64.StdEncoding.EncodeToString(output)
		result["truncated"] = truncated
	}
	return c.request(ctx, "POST", "commands/result", result, nil)
}
