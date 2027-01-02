//go:build linux

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"unicode/utf8"

	"github.com/Fanzzzd/erainfra/apps/runtime/internal/aptmirror"
	"github.com/Fanzzzd/erainfra/apps/runtime/internal/guest"
	"github.com/Fanzzzd/erainfra/apps/runtime/internal/guestcache"
	"github.com/Fanzzzd/erainfra/apps/runtime/internal/runnerexit"
	"github.com/Fanzzzd/erainfra/apps/runtime/internal/testreport"
)

const (
	mmdsURL   = "http://169.254.169.254"
	runnerDir = "/opt/runner"
	// runnerWorkDir is the runner's work folder: the controller asks GitHub
	// for JIT configurations with the GitHub-hosted runner's work folder
	// (githubscale.WorkFolder), so workspaces and actions/cache paths match a
	// hosted runner's.
	runnerWorkDir = "/home/runner/work"
	// legacyRunnerWorkDir is where a controller from before that change still
	// puts workspaces (WorkFolder "_work", relative to runnerDir). The
	// collector falls back to it so a mixed-version fleet keeps its reports.
	legacyRunnerWorkDir = runnerDir + "/_work"
	// runnerDiagDir is where the runner writes its Runner_*.log and, for each
	// job, a Worker_*.log.
	runnerDiagDir  = runnerDir + "/_diag"
	toolCache      = "/opt/hostedtoolcache"
	actionCache    = "/opt/action-cache"
	runnerUsername = "runner"
	runnerGroup    = "docker"
	consoleDevice  = "/dev/console"
	hostsFile      = "/etc/hosts"
	// publishedResolvers is where the kernel records the resolvers it was given
	// by the ip= boot argument, already in resolv.conf syntax.
	publishedResolvers = "/proc/net/pnp"
	resolvConf         = "/etc/resolv.conf"
	warmReadyMarker    = "\x1eRUNNER_CENTER_WARM_READY\n"
)

// runnerEnvironmentPath is the hosted tool environment the full image writes.
const runnerEnvironmentPath = "/etc/erainfra/runner-environment.json"

func main() {
	// The image build calls this so a key the loader would reject fails the
	// build, not the first boot of a Worker. It starts nothing.
	if len(os.Args) == 3 && os.Args[1] == "--check-runner-environment" {
		if err := checkRunnerEnvironment(os.Args[2]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// resolverConfig turns what the kernel published into a resolv.conf.
//
// A container image carries an empty /etc/resolv.conf, and a Firecracker guest
// runs no DHCP client, so without this nothing in the job can resolve a name --
// not github.com, not a registry, not the package mirror. The resolvers are
// already inside the VM: the Profile's network policy names them, CNI puts them
// in its DNS section, and firecracker-go-sdk turns that into the kernel's ip=
// boot argument, which the kernel records at /proc/net/pnp. Copying them from
// there keeps the Profile the single source of truth rather than baking
// resolvers into the image.
//
// The options line is decided here rather than inherited, and it is the
// Docker executor's too (testdata/resolver-options.json): edns0, because
// ubuntu-latest sets it and without it glibc advertises a 512-byte UDP limit,
// so a large TXT, SRV or DNSSEC-signed answer comes back truncated and is
// retried over TCP. trust-ad is deliberately left out even though
// ubuntu-latest has it. It makes glibc believe the AD bit in a reply, which is
// only sound for a trusted resolver on a trusted path; hosted's is
// systemd-resolved on loopback, and this guest's are the Profile's resolvers
// across the network.
func resolverConfig(published []byte) (string, error) {
	var directives []string
	for _, line := range strings.Split(string(published), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		switch fields[0] {
		case "nameserver", "domain", "search":
			directives = append(directives, strings.Join(fields, " "))
		}
	}
	if len(directives) == 0 {
		return "", errors.New(
			"the guest kernel published no resolver, so the Profile's nameservers never reached this VM",
		)
	}
	directives = append(directives, "options "+strings.Join(resolverOptions, " "))
	return strings.Join(directives, "\n") + "\n", nil
}

// resolverOptions is the guest's half of testdata/resolver-options.json, which
// the Docker executor shares; main_linux_test.go fails when the two differ.
// timeout:1 attempts:3 because the Profile's resolvers sit across the Worker's
// uplink, where glibc's default 5 s timeout made one lost UDP query a 5 s stall
// (#149).
var resolverOptions = []string{"edns0", "timeout:1", "attempts:3"}

func configureResolver() error {
	published, err := os.ReadFile(publishedResolvers)
	if err != nil {
		return fmt.Errorf("read %s: %w", publishedResolvers, err)
	}
	config, err := resolverConfig(published)
	if err != nil {
		return err
	}
	if err := os.WriteFile(resolvConf, []byte(config), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", resolvConf, err)
	}
	return nil
}

// publishHostname makes localhost and the name this VM just took resolvable
// inside it.
//
// The rootfs comes from a container image, whose /etc/hosts is empty: Docker
// writes the loopback entries at run time and Firecracker does not. Without
// them Node's dns.lookup("localhost") fails with ENOTFOUND, so any test
// runner that binds or dials localhost dies at startup.
//
// Setting the hostname without a matching entry leaves every name-resolving
// tool in the job looking the Attempt's own name up over the network: sudo
// prints "unable to resolve host" on each invocation and waits for a real DNS
// round trip first. 127.0.1.1 is the address Debian and Ubuntu reserve for
// exactly this.
func publishHostname(name string) error {
	hosts, err := os.ReadFile(hostsFile)
	if err != nil {
		return fmt.Errorf("read %s: %w", hostsFile, err)
	}
	updated := hostsWithEntries(hosts, name)
	if string(updated) == string(hosts) {
		return nil
	}
	if err := os.WriteFile(hostsFile, updated, 0o644); err != nil {
		return fmt.Errorf("write %s: %w", hostsFile, err)
	}
	return nil
}

// hostsWithEntries returns hosts with the Ubuntu loopback entries and a
// 127.0.1.1 line for name appended, each only when no live line already maps
// that name for that address family. Existing lines are kept as they are.
func hostsWithEntries(hosts []byte, name string) []byte {
	var hasV4Localhost, hasV6Localhost, hasName bool
	for _, line := range strings.Split(string(hosts), "\n") {
		if comment := strings.IndexByte(line, '#'); comment >= 0 {
			line = line[:comment]
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		v6 := strings.Contains(fields[0], ":")
		for _, alias := range fields[1:] {
			switch {
			case alias == "localhost" && v6:
				hasV6Localhost = true
			case alias == "localhost":
				hasV4Localhost = true
			case alias == name:
				hasName = true
			}
		}
	}
	out := append([]byte(nil), hosts...)
	add := func(line string) {
		if len(out) > 0 && out[len(out)-1] != '\n' {
			out = append(out, '\n')
		}
		out = append(out, line...)
	}
	if !hasV4Localhost {
		add("127.0.0.1\tlocalhost\n")
	}
	if !hasV6Localhost {
		add("::1\tlocalhost ip6-localhost ip6-loopback\n")
	}
	if !hasName {
		add(fmt.Sprintf("127.0.1.1\t%s\n", name))
	}
	return out
}

// reportResult hands an Experiment's exit code back to the host.
//
// It writes to the guest console rather than to stdout on purpose. This process
// is a systemd service, so its stdout is the guest journal, which never leaves
// the VM; the host reads the Attempt's result off the serial console. Only the
// authenticated marker goes this way, so a CI job's output is not forced
// through an emulated serial port.
func reportResult(token string, waitErr error) error {
	console, err := os.OpenFile(consoleDevice, os.O_WRONLY, 0)
	if err != nil {
		return fmt.Errorf("open guest console: %w", err)
	}
	defer console.Close() //nolint:errcheck // the marker went out in write(2) to a character device; close flushes nothing
	if _, err := console.WriteString(resultMarker(token, waitErr)); err != nil {
		return fmt.Errorf("report Experiment result: %w", err)
	}
	return nil
}

// resultMarker is the line the host reads an Experiment's exit code from. The
// host refuses a code outside 0 to 255.
func resultMarker(token string, waitErr error) string {
	return fmt.Sprintf("\x1eRUNNER_CENTER_RESULT:%s:%d\n", token, runnerExitCode(waitErr))
}

// reportTests hands the job's JUnit results to the host on the console, the
// same channel the Experiment result takes, once the runner has exited. The
// workspace is still on disk then: an ephemeral runner leaves its work
// directory for the VM's teardown to discard.
//
// It runs as root after the job, so the job sees no extra step and cannot
// stop it from running, and it is bounded (testreport.DefaultBudget, file and
// byte caps) so a workspace built to stall it delays the reset by seconds at
// most. Collection is best effort: a failure is logged in the guest journal
// and the Attempt reports no test results, exactly as a job without JUnit
// files does.
func reportTests(ctx context.Context) {
	report, err := testreport.Collector{WorkDir: testreport.FirstExistingDir(runnerWorkDir, legacyRunnerWorkDir)}.Collect(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "test results not collected: %v\n", err)
		return
	}
	if report == nil {
		return
	}
	console, err := os.OpenFile(consoleDevice, os.O_WRONLY, 0)
	if err != nil {
		fmt.Fprintf(os.Stderr, "test results not reported: open guest console: %v\n", err)
		return
	}
	defer console.Close() //nolint:errcheck // every line went out in its own write(2); close flushes nothing
	if err := testreport.WriteConsole(console, report); err != nil {
		fmt.Fprintf(os.Stderr, "test results not reported: %v\n", err)
	}
}

// runnerExitCode is the exit status Wait returned for run.sh: the process's
// own, or 128 plus the signal that ended it, as a shell reports it.
func runnerExitCode(err error) int {
	if err == nil {
		return 0
	}
	var exitError *exec.ExitError
	if !errors.As(err, &exitError) {
		return 1
	}
	if status, ok := exitError.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		return 128 + int(status.Signal())
	}
	return exitError.ExitCode()
}

// reportRunnerExit tells the host how the runner ended, on the console, as
// the last line the guest writes before it resets: its exit status, whether
// it ran a job, and the last error in its diagnostic log. A runner GitHub
// refuses at session start exits in seconds and the guest still resets
// cleanly, so without this the host cannot tell it from a finished job.
// Best effort like the test report: a failure is logged in the guest journal
// and the Attempt is settled as it was before guests reported this.
func reportRunnerExit(waitErr error) {
	line, err := runnerexit.Line(runnerexit.Collect(runnerDiagDir, runnerExitCode(waitErr)))
	if err != nil {
		fmt.Fprintf(os.Stderr, "runner exit not reported: %v\n", err)
		return
	}
	console, err := os.OpenFile(consoleDevice, os.O_WRONLY, 0)
	if err != nil {
		fmt.Fprintf(os.Stderr, "runner exit not reported: open guest console: %v\n", err)
		return
	}
	defer console.Close() //nolint:errcheck // the line went out in one write(2); close flushes nothing
	if _, err := io.WriteString(console, line); err != nil {
		fmt.Fprintf(os.Stderr, "runner exit not reported: %v\n", err)
	}
}

func reportWarmReady() error {
	console, err := os.OpenFile(consoleDevice, os.O_WRONLY, 0)
	if err != nil {
		return fmt.Errorf("open guest console: %w", err)
	}
	defer console.Close() //nolint:errcheck // the marker went out in write(2) to a character device; close flushes nothing
	if _, err := io.WriteString(console, warmReadyMarker); err != nil {
		return fmt.Errorf("report warm readiness: %w", err)
	}
	return nil
}

var versionedToolEnvironmentKey = regexp.MustCompile(`^(JAVA_HOME_[1-9][0-9]*_X64|GOROOT_[1-9][0-9]*_[0-9]+_(X64|AARCH64))$`)

// Keys emitted by actions/runner-images' Ubuntu build scripts. Do not allow
// whole prefixes: DOTNET_STARTUP_HOOKS, for example, can execute arbitrary code.
// Versioned Java and Go names are the only patterns the upstream scripts emit.
func hostedToolEnvironmentKey(key string) bool {
	switch key {
	case "PATH", "JAVA_HOME", "GOROOT",
		"ANDROID_HOME", "ANDROID_SDK_ROOT", "ANDROID_NDK", "ANDROID_NDK_HOME", "ANDROID_NDK_ROOT", "ANDROID_NDK_LATEST_HOME",
		"PIPX_BIN_DIR", "PIPX_HOME",
		"DOTNET_SKIP_FIRST_TIME_EXPERIENCE", "DOTNET_NOLOGO", "DOTNET_MULTILEVEL_LOOKUP",
		"CHROME_BIN", "CHROMEWEBDRIVER", "EDGEWEBDRIVER", "GECKOWEBDRIVER", "SELENIUM_JAR_PATH",
		"VCPKG_INSTALLATION_ROOT", "VCPKG_FORCE_SYSTEM_BINARIES", "SWIFT_PATH", "GRADLE_HOME", "ANT_HOME",
		"HOMEBREW_NO_AUTO_UPDATE", "HOMEBREW_CLEANUP_PERIODIC_FULL_DAYS",
		"NVM_DIR", "XDG_CONFIG_HOME", "ImageOS", "ImageVersion", "ACCEPT_EULA",
		"PSModulePath", "AZURE_EXTENSION_DIR", "BOOTSTRAP_HASKELL_NONINTERACTIVE", "GHCUP_INSTALL_BASE_PREFIX",
		"CONDA", "LEIN_JAR", "LEIN_HOME", "USE_BAZEL_FALLBACK_VERSION", "DEBIAN_FRONTEND",
		// Upstream emits these, but runnerEnv always replaces them with the
		// runtime's own cache locations.
		"AGENT_TOOLSDIRECTORY", "RUNNER_TOOL_CACHE", "ACTIONS_RUNNER_ACTION_ARCHIVE_CACHE":
		return true
	default:
		return versionedToolEnvironmentKey.MatchString(key)
	}
}

// loadRunnerEnvironment reads the optional hosted-image tool environment once
// at startup. Small images omit it. Values are final strings, not shell syntax:
// the image build has already substituted $HOME with /home/runner.
func loadRunnerEnvironment(path string) (map[string]string, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read runner environment: %w", err)
	}
	if !utf8.Valid(data) {
		return nil, errors.New("runner environment is not valid UTF-8")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	start, err := decoder.Token()
	if err != nil || start != json.Delim('{') {
		return nil, errors.New("runner environment must be a JSON object")
	}
	env := make(map[string]string)
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return nil, fmt.Errorf("decode runner environment key: %w", err)
		}
		key, ok := token.(string)
		if !ok || !hostedToolEnvironmentKey(key) {
			return nil, fmt.Errorf("unknown runner environment key %q", key)
		}
		if _, duplicate := env[key]; duplicate {
			return nil, fmt.Errorf("duplicate runner environment key %q", key)
		}
		var raw any
		if err := decoder.Decode(&raw); err != nil {
			return nil, fmt.Errorf("decode runner environment value for %q: %w", key, err)
		}
		value, ok := raw.(string)
		if !ok || strings.ContainsAny(value, "\x00\r\n") || (key == "PATH" && value == "") {
			return nil, fmt.Errorf("invalid runner environment value for %q", key)
		}
		env[key] = value
	}
	if _, err := decoder.Token(); err != nil {
		return nil, fmt.Errorf("decode runner environment object: %w", err)
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("runner environment has trailing data")
	}
	return env, nil
}

// runnerEnv IS the runner's environment: built from nothing, so what a job is
// handed is a decision this function makes and a test can read. Nothing from
// the unit file or this process's own environment leaks through -- which is
// also why an Environment= line on runner-center-guest.service can never reach
// a job (#110 measured exactly that: LANG unset, glibc answering
// ANSI_X3.4-1968 while the image's /etc/default/locale said C.UTF-8).
// imageEnv is the allowlisted result of loadRunnerEnvironment, never os.Environ.
func runnerEnv(metadata guest.Metadata, home, username, cacheTrustAnchorPath string, buildCacheEnv []string, imageEnv map[string]string) []string {
	env := []string{
		// Hosted parity for Rust: ubuntu-latest puts rustup's stable toolchain
		// under the runner's home and hands jobs these three (the image
		// installs it there).
		"PATH=" + home + "/.cargo/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"CARGO_HOME=" + home + "/.cargo",
		"RUSTUP_HOME=" + home + "/.rustup",
		"HOME=" + home,
		"USER=" + username,
		"LOGNAME=" + username,
		// Hosted parity: ubuntu-latest hands every job C.UTF-8, and a job that
		// gets no LANG at all collates and encodes differently in ways that
		// surface as test failures three layers away (#94, #110).
		"LANG=C.UTF-8",
		"RUNNER_TOOL_CACHE=" + toolCache,
		"AGENT_TOOLSDIRECTORY=" + toolCache,
		"ACTIONS_RUNNER_ACTION_ARCHIVE_CACHE=" + actionCache,
	}
	if metadata.Kind != "experiment" {
		env = append(env, "ACTIONS_RUNNER_INPUT_JITCONFIG="+metadata.JITConfig)
	}
	// The T0 cache tier (#81): present before the runner starts, which is the
	// only place a cache value can still be by probe run 32109974600. Only
	// these two -- ACTIONS_RESULTS_URL and ACTIONS_RUNTIME_TOKEN are shared
	// with the artifact service and are never written here.
	if metadata.CacheURL != "" {
		env = append(env, "ACTIONS_CACHE_URL="+metadata.CacheURL)
	}
	if metadata.CacheServiceV2 != "" {
		env = append(env, "ACTIONS_CACHE_SERVICE_V2="+metadata.CacheServiceV2)
	}
	// When the in-guest cache interceptor is up, every client the job runs has
	// to trust the leaf it serves. The system store already holds the CA; these
	// point the clients that ignore it (Node, Python requests, httpx) at the CA
	// or the rebuilt bundle. guestcache.TrustEnv says which and why. Empty when
	// there is no interceptor, and empty changes nothing.
	if cacheTrustAnchorPath != "" {
		env = append(env, guestcache.TrustEnv(cacheTrustAnchorPath)...)
	}
	// When the build cache proxy is up: TURBO_API, TURBO_TOKEN and TURBO_TEAM,
	// so turbo uses the cache with no workflow change, and the address the
	// opt-in Go helper reads. No credential among them (BuildProxy.Env).
	env = append(env, buildCacheEnv...)
	merged := make(map[string]string, len(imageEnv)+len(env))
	for key, value := range imageEnv {
		merged[key] = value
	}
	for _, entry := range env {
		key, value, _ := strings.Cut(entry, "=")
		// PATH is the sole image override of a runtime default. Runtime
		// identity, credentials and cache configuration remain authoritative.
		if _, fromImage := imageEnv[key]; key == "PATH" && fromImage {
			continue
		}
		merged[key] = value
	}
	env = make([]string, 0, len(merged))
	for key, value := range merged {
		env = append(env, key+"="+value)
	}
	sort.Strings(env)
	return env
}

// checkRunnerEnvironment requires the file to exist, unlike startup, and to
// pass the same validation startup applies.
func checkRunnerEnvironment(path string) error {
	if _, err := os.Stat(path); err != nil {
		return fmt.Errorf("runner environment: %w", err)
	}
	env, err := loadRunnerEnvironment(path)
	if err != nil {
		return err
	}
	if env["PATH"] == "" {
		return errors.New("runner environment has no PATH")
	}
	return nil
}

func run(ctx context.Context) error {
	imageEnv, err := loadRunnerEnvironment(runnerEnvironmentPath)
	if err != nil {
		return err
	}
	if err := configureResolver(); err != nil {
		return err
	}
	// Best-effort: a guest on the kernel defaults runs every job as before,
	// it only writes more to the host's disk.
	if err := configureLazyWriteback(procSysVM); err != nil {
		fmt.Fprintf(os.Stderr, "runner-center-guest: %v; keeping the kernel's writeback defaults\n", err)
	}
	configureGuestTuning()
	if err := reportWarmReady(); err != nil {
		return err
	}
	metadata, err := guest.NewMetadataClient(mmdsURL, nil).Fetch(ctx)
	if err != nil {
		return err
	}
	if err := syscall.Sethostname([]byte(metadata.RunnerName)); err != nil {
		return fmt.Errorf("set hostname: %w", err)
	}
	if err := publishHostname(metadata.RunnerName); err != nil {
		return err
	}

	runnerUser, err := user.Lookup(runnerUsername)
	if err != nil {
		return fmt.Errorf("lookup runner user: %w", err)
	}
	runnerGroupEntry, err := user.LookupGroup(runnerGroup)
	if err != nil {
		return fmt.Errorf("lookup runner group: %w", err)
	}
	uid, err := strconv.ParseUint(runnerUser.Uid, 10, 32)
	if err != nil {
		return fmt.Errorf("parse runner uid: %w", err)
	}
	gid, err := strconv.ParseUint(runnerGroupEntry.Gid, 10, 32)
	if err != nil {
		return fmt.Errorf("parse runner gid: %w", err)
	}
	groupIDs, err := runnerUser.GroupIds()
	if err != nil {
		return fmt.Errorf("lookup runner supplemental groups: %w", err)
	}
	groups := make([]uint32, 0, len(groupIDs))
	for _, value := range groupIDs {
		parsed, parseErr := strconv.ParseUint(value, 10, 32)
		if parseErr != nil {
			return fmt.Errorf("parse runner supplemental group: %w", parseErr)
		}
		groups = append(groups, uint32(parsed))
	}

	// Run independent post-claim setup concurrently so a slow mirror probe or
	// docker reload does not stall build-cache, apt, or git-mirror init.
	// configureGuestDocker stays serialized after startCacheRedirect because it
	// consumes cacheTrustAnchorPath.
	var (
		cacheTrustAnchorPath string
		cacheRedirect        *guestcache.Redirect
		buildCacheProxy      *guestcache.BuildProxy
		buildCacheEnv        []string
		stopGitMirror        func()
		initWG               sync.WaitGroup
	)
	initWG.Add(1)
	go func() {
		defer initWG.Done()
		if metadata.CacheServiceURL != "" && metadata.CacheRunnerToken != "" {
			caPath, redirect, cacheErr := startCacheRedirect(ctx, metadata)
			if cacheErr != nil {
				fmt.Fprintf(os.Stderr, "job cache redirect disabled: %v\n", cacheErr)
			} else {
				cacheRedirect = redirect
				cacheTrustAnchorPath = caPath
			}
		}
		configureGuestDocker(ctx, metadata.RegistryMirrorURL, cacheTrustAnchorPath, runnerUser.HomeDir, int(uid), int(gid))
	}()
	if metadata.CacheServiceURL != "" && metadata.CacheRunnerToken != "" {
		initWG.Add(1)
		go func() {
			defer initWG.Done()
			proxy, proxyErr := startBuildCacheProxy(metadata)
			if proxyErr != nil {
				fmt.Fprintf(os.Stderr, "build cache proxy disabled: %v\n", proxyErr)
			} else {
				buildCacheProxy = proxy
				buildCacheEnv = proxy.Env()
			}
		}()
	}
	if metadata.AptMirrorURL != "" {
		initWG.Add(1)
		go func() {
			defer initWG.Done()
			if err := aptmirror.Apply("/", metadata.AptMirrorURL); err != nil {
				fmt.Fprintf(os.Stderr, "apt mirror not used, apt fetches from its sources: %v\n", err)
			}
		}()
	}
	initWG.Add(1)
	go func() {
		defer initWG.Done()
		stopGitMirror = sync.OnceFunc(startGitMirrorIfEnabled(ctx, metadata))
	}()
	initWG.Wait()
	if cacheRedirect != nil {
		defer cacheRedirect.Stop()
	}
	if buildCacheProxy != nil {
		defer closeBuildCacheProxy(buildCacheProxy)
	}
	defer stopGitMirror()

	var command *exec.Cmd
	if metadata.Kind == "experiment" {
		command = exec.CommandContext(ctx, metadata.Command[0], metadata.Command[1:]...)
		command.Dir = runnerUser.HomeDir
	} else {
		command = exec.CommandContext(ctx, runnerDir+"/run.sh")
		command.Dir = runnerDir
	}
	command.Stdout = os.Stdout
	command.Stderr = os.Stderr
	command.SysProcAttr = &syscall.SysProcAttr{
		Credential: &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid), Groups: groups},
	}
	command.Env = runnerEnv(metadata, runnerUser.HomeDir, runnerUser.Username, cacheTrustAnchorPath, buildCacheEnv, imageEnv)
	if err := command.Start(); err != nil {
		return fmt.Errorf("start GitHub runner: %w", err)
	}
	// Drop our copy as soon as the runner has inherited it. The value is never
	// written to disk, argv, a host environment, or logs.
	metadata.JITConfig = ""
	stopJobHint := startJobHint(ctx, metadata)
	err = command.Wait()
	stopJobHint()
	// Before the reset below: a seed save started during the job gets its
	// grace period to finish, and the VM is not torn down under it.
	stopGitMirror()
	flushLogs(ctx, cacheRedirect)
	if ctx.Err() != nil && errors.Is(ctx.Err(), context.Canceled) {
		return ctx.Err()
	}

	if metadata.Kind != "experiment" {
		reportTests(ctx)
		reportRunnerExit(err)
	}

	if metadata.Kind == "experiment" {
		if reportErr := reportResult(metadata.ResultToken, err); reportErr != nil {
			return reportErr
		}
	}
	if metadata.ShutdownOnExit {
		// Reset, not power off. Firecracker exposes no power management device,
		// so a guest that asks to power off runs the whole shutdown sequence and
		// then sits at "reboot: System halted" with the VMM still alive -- the
		// Attempt only ends when its job timeout expires, hours later. A reset is
		// what the VMM listens for: with reboot=k on the command line the kernel
		// pulses the i8042 reset line, Firecracker sees it and exits.
		// resetWithoutSync resets at once, without the sync and unmount that
		// systemd performs first. If the system call is refused, systemd resets
		// in order instead. Without cancel: a SIGTERM that lands after the
		// runner has exited must not stop that reset, since it ends the VMM.
		if resetErr := resetWithoutSync(); resetErr != nil {
			fmt.Fprintf(os.Stderr, "runner-center-guest: reset without sync: %v; resetting through systemd\n", resetErr)
			reset := exec.CommandContext(context.WithoutCancel(ctx), "systemctl", "reboot", "--no-block")
			if resetErr := reset.Run(); resetErr != nil {
				return fmt.Errorf("reset the microVM after runner exit: %w", resetErr)
			}
		}
	}
	if metadata.Kind == "experiment" {
		return nil
	}
	if err != nil {
		return fmt.Errorf("GitHub runner exited: %w", err)
	}
	return nil
}
