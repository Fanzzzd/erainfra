//go:build !windows

package agent

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// fakeDocker records every invocation, one per line, and succeeds.
func fakeDocker(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "calls.log")
	script := filepath.Join(dir, "docker")
	body := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + shellQuote(log) + "\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return script, log
}

func tarball(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func uploadServer(t *testing.T, body []byte) (*httptest.Server, *[]http.Header) {
	t.Helper()
	var seen []http.Header
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Header.Clone())
		_, _ = w.Write(body)
	}))
	t.Cleanup(server.Close)
	return server, &seen
}

func TestConvexBuildFromUploadRunsDockerBuildThenPush(t *testing.T) {
	docker, log := fakeDocker(t)
	server, headers := uploadServer(t, tarball(t, map[string]string{
		"erainfra.yaml":  "services: {}\n",
		"web/Dockerfile": "FROM scratch\n",
	}))
	b := ConvexBuilder{AllowLoopbackHTTP: true}
	r := ShellRunner{Docker: docker, OutputLimit: 16 * 1024}
	src := ConvexSource{Kind: "upload", URL: server.URL + "/api/storage/abc"}

	spec, err := b.ReadConvexSpec(context.Background(), r, src)
	if err != nil || spec != "services: {}\n" {
		t.Fatalf("spec = %q, %v", spec, err)
	}
	image := fakeRegistry(t, http.StatusOK) + "/shop-web:abc"
	if _, err := b.BuildConvexImage(context.Background(), r, src, "web", image); err != nil {
		t.Fatal(err)
	}
	calls, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(calls)), "\n")
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "build -t "+image+" /") ||
		!strings.HasSuffix(lines[0], "/src/web") || lines[1] != "push "+image {
		t.Fatalf("docker calls = %q", lines)
	}
	// The upload URL is a capability URL; no credential goes with it.
	for _, h := range *headers {
		if h.Get("Authorization") != "" {
			t.Fatal("a credential was sent to the upload URL")
		}
	}
}

// fakeRegistry serves a registry's /v2/ with the given status and returns its host:port.
func fakeRegistry(t *testing.T, status int) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(server.Close)
	return strings.TrimPrefix(server.URL, "http://")
}

func TestConvexBuildChecksTheRegistryBeforeBuilding(t *testing.T) {
	docker, log := fakeDocker(t)
	server, _ := uploadServer(t, tarball(t, map[string]string{"Dockerfile": "FROM scratch\n"}))
	b := ConvexBuilder{AllowLoopbackHTTP: true}
	r := ShellRunner{Docker: docker, OutputLimit: 16 * 1024}
	src := ConvexSource{Kind: "upload", URL: server.URL}

	// Nothing listens where the image says the registry is, as when ERAINFRA_REGISTRY names a
	// port no registry uses, or the registry's mesh link is down.
	closed := httptest.NewServer(http.NotFoundHandler())
	gone := strings.TrimPrefix(closed.URL, "http://")
	closed.Close()
	_, err := b.BuildConvexImage(context.Background(), r, src, "", gone+"/shop-web:abc")
	if err == nil || !strings.Contains(err.Error(), "registry "+gone+" is not reachable from this Node") ||
		!strings.Contains(err.Error(), "ERAINFRA_REGISTRY") {
		t.Fatalf("unreachable registry: %v", err)
	}
	// Something answers, but it is not a registry.
	_, err = b.BuildConvexImage(context.Background(), r, src, "", fakeRegistry(t, http.StatusNotFound)+"/x:1")
	if err == nil || !strings.Contains(err.Error(), "answered 404") {
		t.Fatalf("not a registry: %v", err)
	}
	if calls, _ := os.ReadFile(log); len(calls) != 0 {
		t.Fatalf("docker ran before the registry check: %q", calls)
	}
	// A registry that wants a login still answered.
	if _, err := b.BuildConvexImage(context.Background(), r, src, "", fakeRegistry(t, http.StatusUnauthorized)+"/x:1"); err != nil {
		t.Fatal(err)
	}
}

func TestRegistryHostFollowsDockersRule(t *testing.T) {
	for image, want := range map[string]string{
		"127.0.0.1:61050/shop-web:abc":  "127.0.0.1:61050",
		"localhost/x:1":                 "localhost",
		"registry.example.com/acme/x:1": "registry.example.com",
		"nginx:1":                       "",
		"library/nginx:1":               "",
	} {
		if got := registryHost(image); got != want {
			t.Errorf("registryHost(%q) = %q, want %q", image, got, want)
		}
	}
}

func TestConvexBuildRefusesWhatTheHubPathRefuses(t *testing.T) {
	docker, _ := fakeDocker(t)
	server, _ := uploadServer(t, tarball(t, map[string]string{"README": "no Dockerfile\n"}))
	r := ShellRunner{Docker: docker, OutputLimit: 16 * 1024}
	src := ConvexSource{Kind: "upload", URL: server.URL}
	ctx := context.Background()
	if _, err := (ConvexBuilder{}).BuildConvexImage(ctx, r, src, "", "127.0.0.1:5000/x:1"); err == nil {
		t.Fatal("plain HTTP upload URL accepted outside tests")
	}
	b := ConvexBuilder{AllowLoopbackHTTP: true, Nixpacks: filepath.Join(t.TempDir(), "absent")}
	if _, err := b.BuildConvexImage(ctx, r, src, "../..", "127.0.0.1:5000/x:1"); err == nil || !strings.Contains(err.Error(), "escapes") {
		t.Fatalf("escaping build dir: %v", err)
	}
	if _, err := b.BuildConvexImage(ctx, r, src, "", "--privileged"); err == nil {
		t.Fatal("an option was accepted as an image reference")
	}
	t.Setenv("PATH", t.TempDir()+string(os.PathListSeparator)+"/usr/bin:/bin")
	if _, err := (ConvexBuilder{AllowLoopbackHTTP: true}).BuildConvexImage(ctx, r, src, "", "127.0.0.1:5000/x:1"); err == nil || !strings.Contains(err.Error(), "nixpacks") {
		t.Fatalf("no Dockerfile and no nixpacks: %v", err)
	}
}

func TestConvexBuildFetchesThePushedCommitWithoutStoringTheToken(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	root := t.TempDir()
	repo := filepath.Join(root, "acme", "shop")
	run := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(context.Background(), "git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "HOME="+root,
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@x", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@x")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	run(repo, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "portless.yaml"), []byte("first: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(repo, "add", ".")
	run(repo, "commit", "-q", "-m", "first")
	pushed := run(repo, "rev-parse", "HEAD")
	// The branch moves on after the push; the run must still build the pushed commit.
	if err := os.WriteFile(filepath.Join(repo, "portless.yaml"), []byte("second: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(repo, "commit", "-q", "-am", "second")
	run(repo, "config", "uploadpack.allowAnySHA1InWant", "true")
	if err := os.Rename(repo, repo+".git"); err != nil {
		t.Fatal(err)
	}

	b := ConvexBuilder{GitBase: "file://" + root + "/"}
	r := ShellRunner{OutputLimit: 16 * 1024}
	src := ConvexSource{Kind: "git", Repo: "acme/shop", Ref: "main", Sha: pushed, Token: "ghs_secret"}
	spec, err := b.ReadConvexSpec(context.Background(), r, src)
	if err != nil || spec != "first: {}\n" {
		t.Fatalf("spec = %q, %v", spec, err)
	}
	src.Sha = ""
	if spec, err = b.ReadConvexSpec(context.Background(), r, src); err != nil || spec != "second: {}\n" {
		t.Fatalf("branch head spec = %q, %v", spec, err)
	}

	// The checkout itself must not keep the token: fetch into a directory we keep and inspect.
	dir := t.TempDir()
	src.Sha = pushed
	if err := b.checkout(context.Background(), r, dir, src); err != nil {
		t.Fatal(err)
	}
	config, err := os.ReadFile(filepath.Join(dir, "src", ".git", "config"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(config), "ghs_secret") || strings.Contains(string(config), "Authorization") {
		t.Fatal("the GitHub token was written into the checkout")
	}
	for _, bad := range []ConvexSource{
		{Kind: "git", Repo: "acme/shop", Ref: "--upload-pack=sh"},
		{Kind: "git", Repo: "../etc", Ref: "main"},
		{Kind: "git", Repo: "acme/shop", Ref: "main", Sha: "HEAD"},
	} {
		if err := b.checkout(context.Background(), r, t.TempDir(), bad); err == nil {
			t.Fatalf("accepted %+v", bad)
		}
	}
}

func tarballOrdered(t testing.TB, entries []tar.Header, bodies []string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(gz)
	for i, hdr := range entries {
		h := hdr
		if h.Typeflag == 0 || h.Typeflag == tar.TypeReg {
			h.Typeflag = tar.TypeReg
			h.Mode = 0o644
			h.Size = int64(len(bodies[i]))
		} else if h.Mode == 0 {
			h.Mode = 0o777
		}
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			if _, err := tw.Write([]byte(bodies[i])); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestReadConvexSpecStreamPrecedenceAndConfinement(t *testing.T) {
	b := ConvexBuilder{AllowLoopbackHTTP: true}
	r := ShellRunner{OutputLimit: 16 * 1024}

	// erainfra.yaml wins over portless.yaml even when portless.yaml appears earlier in the archive.
	archive := tarballOrdered(t,
		[]tar.Header{{Name: "portless.yaml"}, {Name: "./erainfra.yaml"}},
		[]string{"services: {legacy: {}}\n", "services: {new: {}}\n"},
	)
	srv, _ := uploadServer(t, archive)
	spec, err := b.ReadConvexSpec(context.Background(), r, ConvexSource{Kind: "upload", URL: srv.URL})
	if err != nil || spec != "services: {new: {}}\n" {
		t.Fatalf("precedence spec = %q, %v", spec, err)
	}

	// Escaping symlinks (absolute or ..) are rejected; valid lower-precedence file is used.
	escapeArchive := tarballOrdered(t,
		[]tar.Header{
			{Name: "erainfra.yaml", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"},
			{Name: "erainfra.yml", Typeflag: tar.TypeSymlink, Linkname: "../secret.yaml"},
			{Name: "portless.yaml"},
		},
		[]string{"", "", "services: {safe: {}}\n"},
	)
	srvEscape, _ := uploadServer(t, escapeArchive)
	spec, err = b.ReadConvexSpec(context.Background(), r, ConvexSource{Kind: "upload", URL: srvEscape.URL})
	if err != nil || spec != "services: {safe: {}}\n" {
		t.Fatalf("escape rejection spec = %q, %v", spec, err)
	}

	// Valid in-repo symlink falls back to confined extraction and resolves inside the tree.
	symlinkArchive := tarballOrdered(t,
		[]tar.Header{
			{Name: "config/spec.yaml"},
			{Name: "erainfra.yaml", Typeflag: tar.TypeSymlink, Linkname: "config/spec.yaml"},
		},
		[]string{"services: {linked: {}}\n", ""},
	)
	srvLink, _ := uploadServer(t, symlinkArchive)
	spec, err = b.ReadConvexSpec(context.Background(), r, ConvexSource{Kind: "upload", URL: srvLink.URL})
	if err != nil || spec != "services: {linked: {}}\n" {
		t.Fatalf("in-repo symlink spec = %q, %v", spec, err)
	}
}

func BenchmarkReadConvexSpecUpload(b *testing.B) {
	// 500 files (~16 MiB uncompressed) matching the Phase 1 baseline archive.
	payload := strings.Repeat("0123456789abcdef", 2048) // 32 KiB per file
	entries := make([]tar.Header, 0, 501)
	bodies := make([]string, 0, 501)
	entries = append(entries, tar.Header{Name: "erainfra.yaml"})
	bodies = append(bodies, "services:\n  web:\n    port: 3000\n")
	for i := range 500 {
		entries = append(entries, tar.Header{Name: fmt.Sprintf("src/pkg-%02d/file-%03d.ts", i%20, i)})
		bodies = append(bodies, payload)
	}
	archive := tarballOrdered(b, entries, bodies)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(archive)
	}))
	defer srv.Close()

	builder := ConvexBuilder{AllowLoopbackHTTP: true}
	runner := ShellRunner{OutputLimit: 16 * 1024}
	src := ConvexSource{Kind: "upload", URL: srv.URL}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		spec, err := builder.ReadConvexSpec(context.Background(), runner, src)
		if err != nil || !strings.Contains(spec, "port: 3000") {
			b.Fatalf("spec = %q, %v", spec, err)
		}
	}
}

func BenchmarkReadConvexSpecUploadFullScan(b *testing.B) {
	// 500 files (~16 MiB uncompressed) with erainfra.yaml at the end so the full archive is gunzipped.
	payload := strings.Repeat("export const value = '0123456789abcdef';\n", 800) // ~32.8 KiB per file
	entries := make([]tar.Header, 0, 501)
	bodies := make([]string, 0, 501)
	for i := range 500 {
		entries = append(entries, tar.Header{Name: fmt.Sprintf("src/pkg-%02d/file-%03d.ts", i%20, i)})
		bodies = append(bodies, payload)
	}
	entries = append(entries, tar.Header{Name: "erainfra.yaml"})
	bodies = append(bodies, "services:\n  web:\n    port: 3000\n")
	archive := tarballOrdered(b, entries, bodies)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(archive)
	}))
	defer srv.Close()

	builder := ConvexBuilder{AllowLoopbackHTTP: true}
	runner := ShellRunner{OutputLimit: 16 * 1024}
	src := ConvexSource{Kind: "upload", URL: srv.URL}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		spec, err := builder.ReadConvexSpec(context.Background(), runner, src)
		if err != nil || !strings.Contains(spec, "port: 3000") {
			b.Fatalf("spec = %q, %v", spec, err)
		}
	}
}
