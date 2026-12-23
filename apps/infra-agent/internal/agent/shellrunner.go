package agent

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/Fanzzzd/erainfra/apps/infra-agent/internal/rename"
)

// Service is one container of a multi-service ("compose-like") App. The whole App shares a per-App
// docker network so services reach each other by Name (docker DNS).
type Service struct {
	Name  string            `json:"name"`  // DNS name on the App network (e.g. "web", "db")
	Image string            `json:"image"` // registry image ref
	Args  []string          `json:"args"`  // extra docker run flags (-p, -v, ...)
	Env   map[string]string `json:"env"`   // secrets → 0600 --env-file (never argv)
}

// ShellRunner shells out to the container CLI (docker/podman) and executes allowlist-resolved host
// operations. ponytail: CLI shelling is what Coolify does and needs no heavy SDK; swap to
// github.com/docker/docker/client when we need fine-grained control (events, streamed logs, inspect).
type ShellRunner struct {
	OutputLimit int // opt-in bounded capture; zero captures everything
	Docker      string
	// VolumeOwners is the directory where the Infra Agent records which App adopted each volume
	// that has no erainfra.app label (ownership.go). Empty records nothing, and then the containers
	// mounting a volume are its only evidence.
	VolumeOwners string
}

func (r ShellRunner) cli() string {
	if r.Docker != "" {
		return r.Docker
	}
	return "docker"
}

func (r ShellRunner) Execute(ctx context.Context, command Command) (string, error) {
	if command.Path == "" || len(command.Argv) == 0 || command.Argv[0] != command.Path {
		return "", fmt.Errorf("invalid resolved command")
	}
	out, err := r.combinedOutput(exec.CommandContext(ctx, command.Path, command.Argv[1:]...))
	return string(out), err
}

// DeployAppAdopting brings up a multi-service App: it ensures a per-App docker network (so services
// resolve each other by name over docker DNS), then (re)runs each service detached and attached to
// that network. Idempotent on the App and service names. Secrets arrive as a map and are written to
// a 0600 --env-file (never argv). A service that fails to run aborts and returns the output so far.
//
// It also replaces each unlabelled container named in adopt, which the ownership check would
// otherwise refuse (ownership.go, ownContainer). The operator
// names them with `erainfra deploy --adopt`. Each must be a container this deploy starts
// (`<app>-<service>`), so adopt can only take a name the deploy was going to replace anyway; a
// container labelled for another App or service is refused even when named.
func (r ShellRunner) DeployAppAdopting(ctx context.Context, app string, services []Service, adopt []string) (string, error) {
	for _, name := range adopt {
		if !slices.ContainsFunc(services, func(s Service) bool { return app+"-"+s.Name == name }) {
			return "", fmt.Errorf("adopt %s: this deploy starts no container of that name", name)
		}
	}
	for _, service := range services {
		if err := validateDockerArgs(service.Args); err != nil {
			return "", fmt.Errorf("service %s: %w", service.Name, err)
		}
	}
	d := r.cli()
	net := app + "-net"
	// Every name this App's services take must be this App's before anything is replaced, so a
	// refusal leaves the Node as it was (ownership.go).
	cache := newDeployInspectCache()
	containerNames := make([]string, len(services))
	var mounts []string
	for i, s := range services {
		containerNames[i] = app + "-" + s.Name
		mounts = append(mounts, s.Args...) // validated flag/value pairs, so they concatenate
	}
	if err := r.inspectContainersBatch(ctx, containerNames, cache); err != nil {
		return "", err
	}
	for i, s := range services {
		name := containerNames[i]
		if err := r.ownContainer(ctx, name, app, s.Name, slices.Contains(adopt, name), cache); err != nil {
			return "", err
		}
	}
	if err := r.ownVolumes(ctx, app, mounts, adopt, cache); err != nil {
		return "", err
	}
	var b strings.Builder
	// Check whether the shared network already exists first (1 fork on redeploys instead of
	// failing `network create` and then inspecting). If missing, create it and re-inspect on error
	// in case another deploy created it concurrently.
	if exec.CommandContext(ctx, d, "network", "inspect", net).Run() != nil {
		if out, err := r.combinedOutput(exec.CommandContext(ctx, d, "network", "create", net)); err != nil {
			if exec.CommandContext(ctx, d, "network", "inspect", net).Run() != nil {
				return string(out), fmt.Errorf("network %s: %w", net, err)
			}
		}
	}
	pullOut, err := r.ensureImages(ctx, d, services)
	b.WriteString(pullOut)
	if err != nil {
		return b.String(), err
	}
	if len(services) == 1 {
		s := services[0]
		out, err := r.runService(ctx, d, net, app, s, cache.containerExists(containerNames[0]))
		b.WriteString(out)
		if err != nil {
			return b.String(), err
		}
		return b.String(), nil
	}
	outputs := make([]string, len(services))
	errs := make([]error, len(services))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	for i, s := range services {
		wg.Add(1)
		go func(idx int, s Service, replace bool) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			outputs[idx], errs[idx] = r.runService(ctx, d, net, app, s, replace)
		}(i, s, cache.containerExists(containerNames[i]))
	}
	wg.Wait()
	var firstErr error
	for i := range services {
		b.WriteString(outputs[i])
		if firstErr == nil && errs[i] != nil {
			firstErr = errs[i]
		}
	}
	if firstErr != nil {
		return b.String(), firstErr
	}
	return b.String(), nil
}

func (r ShellRunner) ensureImages(ctx context.Context, d string, services []Service) (string, error) {
	type imgReq struct {
		image       string
		serviceName string
	}
	var unique []imgReq
	seen := make(map[string]bool, len(services))
	for _, s := range services {
		if !seen[s.Image] {
			seen[s.Image] = true
			unique = append(unique, imgReq{image: s.Image, serviceName: s.Name})
		}
	}
	if len(unique) == 1 {
		req := unique[0]
		if exec.CommandContext(ctx, d, "image", "inspect", req.image).Run() != nil {
			out, err := r.combinedOutput(exec.CommandContext(ctx, d, "pull", req.image))
			if err != nil {
				return string(out), fmt.Errorf("pull %s: %w", req.serviceName, err)
			}
			return string(out), nil
		}
		return "", nil
	}
	pullCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	outputs := make([]string, len(unique))
	errs := make([]error, len(unique))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	for i, req := range unique {
		wg.Add(1)
		go func(idx int, req imgReq) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-pullCtx.Done():
				return
			}
			if exec.CommandContext(pullCtx, d, "image", "inspect", req.image).Run() != nil {
				out, err := r.combinedOutput(exec.CommandContext(pullCtx, d, "pull", req.image))
				outputs[idx] = string(out)
				if err != nil {
					errs[idx] = fmt.Errorf("pull %s: %w", req.serviceName, err)
					cancel()
				}
			}
		}(i, req)
	}
	wg.Wait()
	var b strings.Builder
	var firstErr error
	for i := range unique {
		b.WriteString(outputs[i])
		if firstErr == nil && errs[i] != nil {
			firstErr = errs[i]
		}
	}
	return b.String(), firstErr
}

func (r ShellRunner) runService(ctx context.Context, d, net, app string, s Service, replaceExisting bool) (string, error) {
	name := app + "-" + s.Name
	run := []string{"run", "-d", "--name", name, "--network", net, "--network-alias", s.Name, "--restart", "unless-stopped"}
	run = append(run, ownershipLabels(app, s.Name)...)
	if len(s.Env) > 0 {
		ef, err := writeEnvFile(s.Env)
		if err != nil {
			return "", fmt.Errorf("env-file %s: %w", s.Name, err)
		}
		defer removeSecretPath(ef)
		run = append(run, "--env-file", ef)
	}
	run = append(run, s.Args...)
	run = append(run, s.Image)
	if replaceExisting {
		_ = exec.CommandContext(ctx, d, "rm", "-f", name).Run() // replace this service's prior container
	}
	out, err := r.combinedOutput(exec.CommandContext(ctx, d, run...))
	if err != nil {
		return string(out), fmt.Errorf("run %s: %w", s.Name, err)
	}
	return string(out), nil
}

// writeEnvFile writes KEY=VALUE lines to a 0600 temp file for `docker run --env-file`.
// ponytail: --env-file is line-oriented, so values can't contain newlines — fine for env vars.
func writeEnvFile(env map[string]string) (string, error) {
	f, err := os.CreateTemp("", "pl-env-")
	if err != nil {
		return "", err
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close() // the Chmod error is the one to report
		removeSecretPath(f.Name())
		return "", err
	}
	var b strings.Builder
	for k, v := range env {
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(v)
		b.WriteByte('\n')
	}
	if _, err := f.WriteString(b.String()); err != nil {
		_ = f.Close() // the write error is the one to report
		removeSecretPath(f.Name())
		return "", err
	}
	return f.Name(), f.Close()
}

// removeSecretPath deletes a temp path that can hold a secret: an env file, or a checkout whose
// .git/config keeps a clone URL with a GitHub App token in it. A failure leaves that secret on disk,
// so it is logged rather than dropped.
func removeSecretPath(path string) {
	if err := os.RemoveAll(path); err != nil {
		fmt.Printf("[erainfra] could not remove %s: %v\n", path, err)
	}
}

// contextDir resolves the optional build-context subdir, confined to the source root (a spec that
// says `build: ../../etc` must not escape the checkout). The confinement has to hold against
// symlinks as well as `..`: root was just filled by fetchSource from an untrusted tarball or repo,
// so a `ctx -> /etc` entry in the checkout would otherwise pass a lexical check and still hand the
// host's /etc to the image build. So resolve both sides and decide on the resolved paths, and return
// the path that was validated — the caller then never traverses the symlink again.
func contextDir(root, sub string) (string, error) {
	// The root is resolved too: os.MkdirTemp returns a path under /var on macOS, itself a symlink to
	// /private/var, and no resolved child is ever lexically prefixed by the unresolved root.
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", fmt.Errorf("source root %q: %w", root, err)
	}
	if sub == "" || sub == "." {
		return realRoot, nil
	}
	// Lexical first, so a `..` escape is still refused as one even when the path it names is absent.
	p := filepath.Clean(filepath.Join(realRoot, sub))
	if !contains(realRoot, p) {
		return "", fmt.Errorf("build dir %q escapes the source root", sub)
	}
	realDir, err := filepath.EvalSymlinks(p)
	if err != nil {
		if os.IsNotExist(err) {
			return "", fmt.Errorf("no such build dir %q in the source", sub)
		}
		return "", fmt.Errorf("build dir %q: %w", sub, err)
	}
	if !contains(realRoot, realDir) {
		return "", fmt.Errorf("build dir %q escapes the source root", sub)
	}
	return realDir, nil
}

// contains reports whether p is root itself or a path beneath it. Both must already be resolved.
func contains(root, p string) bool {
	return p == root || strings.HasPrefix(p, root+string(filepath.Separator))
}

// specFromCheckout is the candidate search, split out of ReadConvexSpec so a test can drive the
// real thing. A test that re-lists the candidates itself passes no matter what order production uses,
// which is the whole property here: read the renamed names first, but never stop reading the
// retired ones.
//
// Ordered, not exclusive (ADR 0004 stage 1). This name lives in a CUSTOMER's repository, so it is
// not ours to rewrite: every repo bound in the Hub era carries portless.yaml and must keep
// deploying byte-for-byte as it does. Reading the renamed names first costs a stat that misses.
func specFromCheckout(dir string) string {
	for _, f := range []string{"erainfra.yaml", "erainfra.yml", "portless.yaml", "portless.yml"} {
		body, err := readConfined(dir, f)
		if err != nil {
			// Absent, a directory, or pointing out of the checkout: try the next
			// name, then fall back to a single-service deploy as before.
			continue
		}
		if f == "portless.yaml" || f == "portless.yml" {
			rename.Warn(f, "erainfra"+f[len("portless"):],
				"Rename it whenever you like; both are read and will be for at least one more release.")
		}
		return string(body)
	}
	return ""
}

// readConfined reads name from root, refusing anything that resolves outside it. os.ReadFile follows
// symlinks, so without this a checkout containing `portless.yaml -> /etc/shadow` would have that
// file's contents returned to Convex as the App's spec — an arbitrary-file read on a Node, since the
// agent runs as root. Same root cause as contextDir, different call path.
func readConfined(root, name string) ([]byte, error) {
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, fmt.Errorf("source root %q: %w", root, err)
	}
	p, err := filepath.EvalSymlinks(filepath.Join(realRoot, name))
	if err != nil {
		return nil, err
	}
	if !contains(realRoot, p) {
		return nil, fmt.Errorf("%q escapes the source root", name)
	}
	// A symlink to a sibling in the checkout is fine and is why containment is
	// checked rather than symlinks refused outright; a directory is not a spec.
	info, err := os.Lstat(p)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%q is not a regular file", name)
	}
	return os.ReadFile(p)
}

// scrub removes a secret-bearing URL from text (so clone errors don't leak the token).
func scrub(text, secret string) string {
	if secret == "" {
		return text
	}
	return strings.ReplaceAll(text, secret, "<redacted>")
}
