//go:build linux

package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Fanzzzd/erainfra/apps/runtime/internal/cacheca"
)

func mintTestCA(t *testing.T, subject pkix.Name) (*x509.Certificate, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               subject,
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func TestTrustAnchorFastPathAppendsBundleAndCreatesSymlink(t *testing.T) {
	root := t.TempDir()
	anchorPath := filepath.Join(root, "usr", "local", "share", "ca-certificates", "erainfra-job-cache.crt")
	certsDir := filepath.Join(root, "etc", "ssl", "certs")
	bundlePath := filepath.Join(certsDir, "ca-certificates.crt")
	if err := os.MkdirAll(certsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	_, existingRootPEM := mintTestCA(t, pkix.Name{CommonName: "Existing System Root CA"})
	// Omit trailing newline to verify the appender inserts a separator newline.
	if err := os.WriteFile(bundlePath, bytes.TrimSuffix(existingRootPEM, []byte("\n")), 0o644); err != nil {
		t.Fatal(err)
	}

	auth, err := cacheca.Mint(time.Now(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	fallbackCalled := false
	store := trustAnchorStore{
		anchorPath: anchorPath,
		bundlePath: bundlePath,
		certsDir:   certsDir,
		fallback: func(context.Context) error {
			fallbackCalled = true
			return nil
		},
	}

	if err := store.install(t.Context(), auth.TrustAnchorPEM); err != nil {
		t.Fatal(err)
	}
	if fallbackCalled {
		t.Fatal("fast path invoked update-ca-certificates fallback unexpectedly")
	}

	// Anchor file written with expected contents and mode.
	gotAnchor, err := os.ReadFile(anchorPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotAnchor, auth.TrustAnchorPEM) {
		t.Fatal("anchor file contents do not match caPEM")
	}

	// Bundle contains both existing root and new CA, and is world-readable.
	bundleInfo, err := os.Stat(bundlePath)
	if err != nil {
		t.Fatal(err)
	}
	if bundleInfo.Mode().Perm() != 0o644 {
		t.Fatalf("bundle mode = %o, want 0644", bundleInfo.Mode().Perm())
	}
	gotBundle, err := os.ReadFile(bundlePath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(gotBundle, bytes.TrimSpace(existingRootPEM)) {
		t.Fatal("bundle lost existing system root")
	}
	if !bytes.Contains(gotBundle, bytes.TrimSpace(auth.TrustAnchorPEM)) {
		t.Fatal("bundle missing installed CA")
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(gotBundle) {
		t.Fatal("bundle failed to parse as PEM certificates")
	}

	// Subject-hash symlink exists and points to anchorPath.
	cert, err := parseSinglePEMCert(auth.TrustAnchorPEM)
	if err != nil {
		t.Fatal(err)
	}
	hash, err := opensslSubjectHash(cert)
	if err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(certsDir, hash+".0")
	target, err := os.Readlink(linkPath)
	if err != nil {
		t.Fatalf("read subject-hash symlink %s: %v", linkPath, err)
	}
	if target != anchorPath {
		t.Fatalf("symlink target = %q, want %q", target, anchorPath)
	}

	// Idempotent re-install must not duplicate the CA in the bundle or create .1.
	if err := store.install(t.Context(), auth.TrustAnchorPEM); err != nil {
		t.Fatal(err)
	}
	gotBundle2, err := os.ReadFile(bundlePath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotBundle2, gotBundle) {
		t.Fatal("idempotent install modified the bundle")
	}
	if _, err := os.Lstat(filepath.Join(certsDir, hash+".1")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("idempotent install created collision slot .1: %v", err)
	}
}

func TestTrustAnchorHandlesSubjectHashCollisions(t *testing.T) {
	root := t.TempDir()
	anchorPath := filepath.Join(root, "ca", "erainfra-job-cache.crt")
	certsDir := filepath.Join(root, "certs")
	bundlePath := filepath.Join(certsDir, "ca-certificates.crt")
	if err := os.MkdirAll(certsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bundlePath, []byte(""), 0o644); err != nil {
		t.Fatal(err)
	}

	auth, err := cacheca.Mint(time.Now(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := parseSinglePEMCert(auth.TrustAnchorPEM)
	if err != nil {
		t.Fatal(err)
	}
	hash, err := opensslSubjectHash(cert)
	if err != nil {
		t.Fatal(err)
	}
	// Occupy .0 with an unrelated symlink and .1 with a regular file.
	if err := os.Symlink("/some/other/root.pem", filepath.Join(certsDir, hash+".0")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(certsDir, hash+".1"), []byte("unrelated"), 0o644); err != nil {
		t.Fatal(err)
	}

	store := trustAnchorStore{
		anchorPath: anchorPath,
		bundlePath: bundlePath,
		certsDir:   certsDir,
		fallback:   func(context.Context) error { t.Fatal("unexpected fallback"); return nil },
	}
	if err := store.install(t.Context(), auth.TrustAnchorPEM); err != nil {
		t.Fatal(err)
	}

	target, err := os.Readlink(filepath.Join(certsDir, hash+".2"))
	if err != nil {
		t.Fatalf("expected collision slot .2: %v", err)
	}
	if target != anchorPath {
		t.Fatalf("slot .2 target = %q, want %q", target, anchorPath)
	}
	// Calling install again reuses .2 rather than advancing to .3.
	if err := store.install(t.Context(), auth.TrustAnchorPEM); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(certsDir, hash+".3")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("re-install created unexpected slot .3: %v", err)
	}
}

func TestTrustAnchorFallsBackWhenBundleMissingOrFastPathFails(t *testing.T) {
	t.Run("missing bundle", func(t *testing.T) {
		root := t.TempDir()
		anchorPath := filepath.Join(root, "ca", "erainfra-job-cache.crt")
		certsDir := filepath.Join(root, "certs")
		bundlePath := filepath.Join(certsDir, "ca-certificates.crt")

		auth, err := cacheca.Mint(time.Now(), time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		fallbackCalled := false
		store := trustAnchorStore{
			anchorPath: anchorPath,
			bundlePath: bundlePath,
			certsDir:   certsDir,
			fallback: func(context.Context) error {
				fallbackCalled = true
				return nil
			},
		}
		if err := store.install(t.Context(), auth.TrustAnchorPEM); err != nil {
			t.Fatal(err)
		}
		if !fallbackCalled {
			t.Fatal("expected fallback when bundle does not exist")
		}
		// Anchor file must still be written so update-ca-certificates sees it.
		if _, err := os.Stat(anchorPath); err != nil {
			t.Fatalf("anchor file missing before fallback: %v", err)
		}
	})

	t.Run("corrupt cert triggers fallback", func(t *testing.T) {
		root := t.TempDir()
		anchorPath := filepath.Join(root, "ca", "erainfra-job-cache.crt")
		certsDir := filepath.Join(root, "certs")
		bundlePath := filepath.Join(certsDir, "ca-certificates.crt")
		if err := os.MkdirAll(certsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(bundlePath, []byte(""), 0o644); err != nil {
			t.Fatal(err)
		}
		fallbackCalled := false
		var logged string
		store := trustAnchorStore{
			anchorPath: anchorPath,
			bundlePath: bundlePath,
			certsDir:   certsDir,
			fallback: func(context.Context) error {
				fallbackCalled = true
				return nil
			},
			logf: func(format string, args ...any) { logged = format },
		}
		if err := store.install(t.Context(), []byte("not-a-pem-cert")); err != nil {
			t.Fatal(err)
		}
		if !fallbackCalled {
			t.Fatal("expected fallback on invalid PEM")
		}
		if logged == "" {
			t.Fatal("expected warning log on unexpected fast-path failure")
		}
	})

	t.Run("fallback error propagates", func(t *testing.T) {
		root := t.TempDir()
		wantErr := errors.New("update-ca-certificates failed")
		store := trustAnchorStore{
			anchorPath: filepath.Join(root, "ca.crt"),
			bundlePath: filepath.Join(root, "missing", "ca-certificates.crt"),
			certsDir:   filepath.Join(root, "missing"),
			fallback:   func(context.Context) error { return wantErr },
		}
		auth, err := cacheca.Mint(time.Now(), time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.install(t.Context(), auth.TrustAnchorPEM); !errors.Is(err, wantErr) {
			t.Fatalf("err = %v, want %v", err, wantErr)
		}
	})
}

func TestOpenSSLSubjectHashMatchesOpenSSLCLI(t *testing.T) {
	opensslBin, err := exec.LookPath("openssl")
	if err != nil {
		t.Skip("openssl is not installed")
	}

	auth, err := cacheca.Mint(time.Now(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	cacheCert, err := parseSinglePEMCert(auth.TrustAnchorPEM)
	if err != nil {
		t.Fatal(err)
	}

	multiRDNCert, multiRDNPEM := mintTestCA(t, pkix.Name{
		Country:            []string{"US"},
		Organization:       []string{"  EraInfra   Inc.  "},
		OrganizationalUnit: []string{"CI\tBuild\nWorkers"},
		CommonName:         "Mixed CASE   Root CA",
		ExtraNames: []pkix.AttributeTypeAndValue{
			// emailAddress (1.2.840.113549.1.9.1) uses IA5String, which OpenSSL
			// also canonicalizes to UTF8String with lowercase folding.
			{
				Type:  asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 9, 1},
				Value: asn1.RawValue{Class: asn1.ClassUniversal, Tag: asn1.TagIA5String, Bytes: []byte("CA@Example.COM")},
			},
		},
	})
	utf8Cert, utf8PEM := mintTestCA(t, pkix.Name{
		CommonName: "EraInfra UTF-8 Café Test",
	})

	cases := []struct {
		name string
		cert *x509.Certificate
		pem  []byte
	}{
		{name: "cacheca ephemeral CA", cert: cacheCert, pem: auth.TrustAnchorPEM},
		{name: "multi-RDN whitespace case and IA5String", cert: multiRDNCert, pem: multiRDNPEM},
		{name: "UTF-8 CN", cert: utf8Cert, pem: utf8PEM},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := opensslSubjectHash(tc.cert)
			if err != nil {
				t.Fatalf("opensslSubjectHash: %v", err)
			}
			certFile := filepath.Join(t.TempDir(), "ca.crt")
			if err := os.WriteFile(certFile, tc.pem, 0o644); err != nil {
				t.Fatal(err)
			}
			out, err := exec.CommandContext(t.Context(), opensslBin, "x509", "-noout", "-subject_hash", "-in", certFile).CombinedOutput()
			if err != nil {
				t.Fatalf("openssl x509 -subject_hash: %v: %s", err, out)
			}
			want := strings.TrimSpace(string(out))
			if got != want {
				t.Fatalf("opensslSubjectHash = %q, openssl CLI = %q", got, want)
			}
		})
	}
}
