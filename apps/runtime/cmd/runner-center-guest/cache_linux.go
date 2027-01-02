//go:build linux

package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/Fanzzzd/erainfra/apps/runtime/internal/cacheca"
	"github.com/Fanzzzd/erainfra/apps/runtime/internal/guest"
	"github.com/Fanzzzd/erainfra/apps/runtime/internal/guestcache"
	"github.com/Fanzzzd/erainfra/apps/runtime/internal/guestdocker"
	"github.com/Fanzzzd/erainfra/apps/runtime/internal/jobhint"
)

const (
	// cacheRedirectAddr is where the in-guest interceptor listens and the
	// address the guest pins GitHub's cache host to. It is a second address on
	// loopback, so no interface module has to be present in the guest kernel,
	// and it is out of 127.0.0.0/8, so a container on a Docker bridge reaches it
	// through its default route like any other guest address, which a loopback
	// address it would read as its own could not do. 100.64.0.0/10 is
	// carrier-grade NAT space: never a job's address, never GitHub's.
	cacheRedirectAddr = "100.64.0.1"
	// cacheRedirectPort is 443 because a pinned client dials the cache host on
	// the port its URL names, and that URL is GitHub's.
	cacheRedirectPort = "443"
	// cacheTrustAnchor is where the interceptor's per-guest CA is written. The
	// name and .crt extension are what update-ca-certificates requires to fold it
	// into the system trust store, and the runner is handed the same path as
	// NODE_EXTRA_CA_CERTS because Node does not read that store. The basename is
	// also the one buildx keeps when it copies the CA into a builder.
	cacheTrustAnchor = "/usr/local/share/ca-certificates/" + guestdocker.CAFileName
)

// startCacheRedirect points GitHub's cache host at an in-guest interceptor
// (ADR 0008) by pinning the name in the guest's /etc/hosts, and in the hosts
// file of each container verified to trust the interceptor's CA. It is
// best-effort and transactional: on any failure it leaves the guest talking to
// GitHub directly exactly as a guest without a cache does, and returns why. On
// success it returns the trust-anchor path to hand the runner as
// NODE_EXTRA_CA_CERTS and the redirect, whose Stop is safe to call more than
// once.
//
// Every process on the guest itself resolves through /etc/hosts, so the
// runner, its actions, and anything they start, as any user, reach the
// interceptor. They trust it through the system store that
// update-ca-certificates rebuilds (OpenSSL, Go, .NET, curl) or through the
// variables in guestcache.TrustEnv (Node, Python requests, httpx), which a
// sudoers drop-in keeps across sudo. The interceptor's own forward to GitHub
// resolves through guestcache.Upstream, which never reads /etc/hosts, so it
// cannot loop back into itself.
func startCacheRedirect(ctx context.Context, md guest.Metadata) (caPath string, _ *guestcache.Redirect, err error) {
	docker := guestdocker.NewClient(guestdocker.DefaultSocket)
	redirect, err := guestcache.StartRedirect(ctx, guestcache.RedirectConfig{
		CacheServiceURL: md.CacheServiceURL,
		RunnerToken:     md.CacheRunnerToken,
		LogRelay:        md.LogRelay,
		ListenAddr:      net.JoinHostPort(cacheRedirectAddr, cacheRedirectPort),
		HostsFile:       hostsFile,
		// replace rather than add: a unit restarted after a crash finds the
		// address still there, and that is not a reason to go without a cache.
		AddAddress: func(ctx context.Context) error {
			return runCmd(ctx, "ip", "addr", "replace", cacheRedirectAddr+"/32", "dev", "lo")
		},
		// Teardown runs on a fresh context: the job's is already cancelled by
		// the time the redirect is being pulled.
		RemoveAddress: func() {
			_ = runCmd(context.Background(), "ip", "addr", "del", cacheRedirectAddr+"/32", "dev", "lo")
		},
		InstallTrustAnchor: installTrustAnchor(ctx),
		Watch: func(ctx context.Context, caPEM []byte) (guestcache.ContainerWatcher, error) {
			return guestdocker.StartWatcher(ctx, guestdocker.WatcherConfig{
				Engine:   docker,
				CAPEM:    caPEM,
				Addr:     net.ParseIP(cacheRedirectAddr),
				Host:     cacheca.CacheHost,
				ReadFile: guestdocker.ReadInContainer,
				Logf:     logf,
			})
		},
		// sudo resets the environment, so without this `sudo pip install` or
		// `sudo node` would drop the trust variables and fail TLS as root.
		SudoersDir: "/etc/sudoers.d",
		ValidateSudoers: func(ctx context.Context, path string) error {
			return runCmd(ctx, "visudo", "-cf", path)
		},
		Logf: logf,
	})
	if err != nil {
		return "", nil, err
	}
	return cacheTrustAnchor, redirect, nil
}

// logFlushTimeout bounds how long a guest outlives its runner to send step
// logs. The runner's last log request already waits for them, so time is
// spent here only when the runner stopped without making that request, or when
// a log was still not sent after the longest that request waits.
const logFlushTimeout = 15 * time.Second

// flushLogs sends what the log relay still holds. The guest resets without
// returning, so it calls this before it does.
func flushLogs(ctx context.Context, redirect *guestcache.Redirect) {
	if redirect == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, logFlushTimeout)
	defer cancel()
	redirect.FlushLogs(ctx)
}

// buildCacheAddr is where the build cache proxy listens: guest loopback, so
// nothing outside this VM can reach it, on a fixed port so TURBO_API is the
// same in every job. 7457 is unregistered with IANA, below the kernel's
// ephemeral range, and not a port any common service or test fixture binds;
// a job that does bind it gets EADDRINUSE from its own listener and nothing
// else changes. Containers on a Docker bridge do not see guest loopback, so a
// `container:` job or a `docker build` does not reach the proxy and builds
// without it.
const buildCacheAddr = "127.0.0.1:7457"

// startBuildCacheProxy serves turbo's remote cache and the Go helper's remote
// tier from the cache service, presenting the runner bearer on the job's
// behalf (guestcache.BuildProxy).
func startBuildCacheProxy(md guest.Metadata) (*guestcache.BuildProxy, error) {
	return guestcache.StartBuildProxy(guestcache.BuildProxyConfig{
		CacheServiceURL: md.CacheServiceURL,
		RunnerToken:     md.CacheRunnerToken,
		ListenAddr:      buildCacheAddr,
		Logf:            logf,
	})
}

// closeBuildCacheProxy stops the proxy once the runner has exited. Teardown
// runs on a fresh context: the job's is already cancelled by then.
func closeBuildCacheProxy(proxy *guestcache.BuildProxy) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = proxy.Close(ctx)
}

// startJobHint tells the cache service which run this runner executes the
// moment the job starts (package jobhint), so the first cache request does not
// wait for the controller's JobStarted facts. It runs beside the runner and
// never blocks or fails the job; stop ends it once the runner has exited,
// sent or not. An Experiment runs no GitHub job, so it has nothing to claim.
func startJobHint(ctx context.Context, md guest.Metadata) (stop func()) {
	if md.Kind == "experiment" || md.CacheServiceURL == "" || md.CacheRunnerToken == "" {
		return func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	go jobhint.Run(ctx, jobhint.Config{
		DiagDir:         runnerDiagDir,
		CacheServiceURL: md.CacheServiceURL,
		RunnerToken:     md.CacheRunnerToken,
		Logf:            logf,
	})
	return cancel
}

// installTrustAnchor writes the interceptor's per-guest CA and folds it into the
// system trust store. When /etc/ssl/certs/ca-certificates.crt already exists it
// appends the CA atomically and creates the OpenSSL subject-hash symlink without
// running update-ca-certificates across all system roots; otherwise it falls
// back to update-ca-certificates bounded by ctx. The runner is additionally
// handed the same path as NODE_EXTRA_CA_CERTS because Node ships its own trust
// store and ignores this one.
func installTrustAnchor(ctx context.Context) func([]byte) error {
	store := trustAnchorStore{
		anchorPath: cacheTrustAnchor,
		bundlePath: guestcache.SystemTrustBundle,
		certsDir:   filepath.Dir(guestcache.SystemTrustBundle),
		fallback: func(ctx context.Context) error {
			return runCmd(ctx, "update-ca-certificates")
		},
		logf: logf,
	}
	return func(caPEM []byte) error {
		return store.install(ctx, caPEM)
	}
}

// runCmd runs a command to completion, folding its output into the error so a
// failed ip or systemctl invocation says why rather than only that it failed.
func runCmd(ctx context.Context, name string, args ...string) error {
	output, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(output)))
	}
	return nil
}

// logf writes to the guest journal, which is this service's stderr.
func logf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
}
