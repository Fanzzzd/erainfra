//go:build linux

package main

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/x509"
	"encoding/asn1"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"unicode/utf8"
)

// trustAnchorStore installs a per-guest CA certificate into the guest's system
// trust store. On Ubuntu images with an existing ca-certificates.crt bundle, it
// updates the bundle and OpenSSL subject-hash symlink incrementally instead of
// invoking update-ca-certificates (which re-hashes 140+ system CAs per claim).
// When the bundle is absent or the incremental path hits an unexpected error,
// it falls back to update-ca-certificates.
type trustAnchorStore struct {
	anchorPath string
	bundlePath string
	certsDir   string
	fallback   func(ctx context.Context) error
	logf       func(format string, args ...any)
}

func (s trustAnchorStore) install(ctx context.Context, caPEM []byte) error {
	if err := os.MkdirAll(filepath.Dir(s.anchorPath), 0o755); err != nil {
		return fmt.Errorf("create trust-anchor directory: %w", err)
	}
	if err := os.WriteFile(s.anchorPath, caPEM, 0o644); err != nil {
		return fmt.Errorf("write trust anchor: %w", err)
	}
	if err := s.installIncremental(caPEM); err == nil {
		return nil
	} else if s.logf != nil && !errors.Is(err, os.ErrNotExist) {
		s.logf("fast trust-anchor install fell back to update-ca-certificates: %v", err)
	}
	if s.fallback == nil {
		return errors.New("no trust-anchor fallback configured")
	}
	return s.fallback(ctx)
}

func (s trustAnchorStore) installIncremental(caPEM []byte) error {
	if _, err := os.Stat(s.bundlePath); err != nil {
		return err
	}
	cert, err := parseSinglePEMCert(caPEM)
	if err != nil {
		return err
	}
	hash, err := opensslSubjectHash(cert)
	if err != nil {
		return err
	}
	if err := appendCertToBundleAtomic(s.bundlePath, caPEM); err != nil {
		return err
	}
	return ensureSubjectHashSymlink(s.certsDir, s.anchorPath, hash)
}

func parseSinglePEMCert(caPEM []byte) (*x509.Certificate, error) {
	block, rest := pem.Decode(caPEM)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, errors.New("trust anchor is not a PEM certificate")
	}
	if len(bytes.TrimSpace(rest)) != 0 {
		return nil, errors.New("trust anchor must contain a single PEM certificate")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse trust-anchor certificate: %w", err)
	}
	return cert, nil
}

// appendCertToBundleAtomic appends caPEM to bundlePath via a temporary file and
// rename when the certificate is not already present in the bundle. Atomic
// replacement ensures concurrent readers (such as gitmirror) never observe a
// truncated bundle.
func appendCertToBundleAtomic(bundlePath string, caPEM []byte) error {
	existing, err := os.ReadFile(bundlePath)
	if err != nil {
		return fmt.Errorf("read trust bundle %s: %w", bundlePath, err)
	}
	trimmed := bytes.TrimSpace(caPEM)
	if len(trimmed) == 0 {
		return errors.New("empty trust anchor")
	}
	if bytes.Contains(existing, trimmed) {
		return nil
	}

	var buf bytes.Buffer
	buf.Grow(len(existing) + len(caPEM) + 2)
	buf.Write(existing)
	if len(existing) > 0 && existing[len(existing)-1] != '\n' {
		buf.WriteByte('\n')
	}
	buf.Write(caPEM)
	if caPEM[len(caPEM)-1] != '\n' {
		buf.WriteByte('\n')
	}

	dir := filepath.Dir(bundlePath)
	tmp, err := os.CreateTemp(dir, ".ca-certificates.crt.tmp-*")
	if err != nil {
		return fmt.Errorf("stage trust bundle: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(buf.Bytes()); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write staged trust bundle: %w", err)
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod staged trust bundle: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close staged trust bundle: %w", err)
	}
	if err := os.Rename(tmpPath, bundlePath); err != nil {
		return fmt.Errorf("replace trust bundle %s: %w", bundlePath, err)
	}
	cleanup = false
	return nil
}

// ensureSubjectHashSymlink creates <certsDir>/<hash>.<n> -> anchorPath,
// reusing an existing symlink to anchorPath and advancing <n> on hash
// collisions with unrelated certificates.
func ensureSubjectHashSymlink(certsDir, anchorPath, hash string) error {
	const maxCollisions = 1024
	for n := 0; n < maxCollisions; n++ {
		linkPath := filepath.Join(certsDir, fmt.Sprintf("%s.%d", hash, n))
		info, err := os.Lstat(linkPath)
		if errors.Is(err, os.ErrNotExist) {
			err = os.Symlink(anchorPath, linkPath)
			if err == nil {
				return nil
			}
			if errors.Is(err, os.ErrExist) {
				continue
			}
			return fmt.Errorf("create subject-hash symlink %s: %w", linkPath, err)
		}
		if err != nil {
			return fmt.Errorf("stat subject-hash entry %s: %w", linkPath, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			target, readErr := os.Readlink(linkPath)
			if readErr == nil && target == anchorPath {
				return nil
			}
		}
	}
	return fmt.Errorf("subject hash %s exceeded %d collision slots in %s", hash, maxCollisions, certsDir)
}

// opensslSubjectHash computes OpenSSL's X509_NAME_hash (SHA-1 based, the output
// of `openssl x509 -noout -subject_hash`). OpenSSL canonicalizes every
// DirectoryString attribute value in each RDN to UTF-8 with trimmed/collapsed
// ASCII whitespace and lowercased ASCII letters, DER-encodes the RDN SETs
// without the outer SEQUENCE wrapper, hashes those bytes with SHA-1, and takes
// the first 4 bytes as a little-endian uint32 formatted in 8 lowercase hex
// digits.
func opensslSubjectHash(cert *x509.Certificate) (string, error) {
	canon, err := canonicalizeOpenSSLName(cert.RawSubject)
	if err != nil {
		return "", err
	}
	digest := sha1.Sum(canon)
	return fmt.Sprintf("%08x", binary.LittleEndian.Uint32(digest[:4])), nil
}

func canonicalizeOpenSSLName(rawSubject []byte) ([]byte, error) {
	var seq asn1.RawValue
	rest, err := asn1.Unmarshal(rawSubject, &seq)
	if err != nil || len(rest) != 0 || seq.Class != asn1.ClassUniversal || seq.Tag != asn1.TagSequence || !seq.IsCompound {
		return nil, errors.New("subject is not a valid ASN.1 SEQUENCE")
	}
	var out bytes.Buffer
	rdnBytes := seq.Bytes
	for len(rdnBytes) > 0 {
		var rdn asn1.RawValue
		rdnBytes, err = asn1.Unmarshal(rdnBytes, &rdn)
		if err != nil || rdn.Class != asn1.ClassUniversal || rdn.Tag != asn1.TagSet || !rdn.IsCompound {
			return nil, errors.New("subject contains invalid RDN SET")
		}
		var atvs [][]byte
		atvBytes := rdn.Bytes
		for len(atvBytes) > 0 {
			var atv asn1.RawValue
			atvBytes, err = asn1.Unmarshal(atvBytes, &atv)
			if err != nil || atv.Class != asn1.ClassUniversal || atv.Tag != asn1.TagSequence || !atv.IsCompound {
				return nil, errors.New("subject RDN contains invalid AttributeTypeAndValue")
			}
			var oid, val asn1.RawValue
			rem, err := asn1.Unmarshal(atv.Bytes, &oid)
			if err != nil || oid.Class != asn1.ClassUniversal || oid.Tag != asn1.TagOID {
				return nil, errors.New("subject attribute has invalid OID")
			}
			rem, err = asn1.Unmarshal(rem, &val)
			if err != nil || len(rem) != 0 {
				return nil, errors.New("subject attribute has invalid value")
			}
			canonVal, err := canonicalizeOpenSSLString(val)
			if err != nil {
				return nil, err
			}
			body := make([]byte, 0, len(oid.FullBytes)+len(canonVal))
			body = append(body, oid.FullBytes...)
			body = append(body, canonVal...)
			atvs = append(atvs, encodeDERElement(0x30, body))
		}
		slices.SortFunc(atvs, bytes.Compare)
		var setBody bytes.Buffer
		for _, entry := range atvs {
			setBody.Write(entry)
		}
		out.Write(encodeDERElement(0x31, setBody.Bytes()))
	}
	return out.Bytes(), nil
}

// canonicalizeOpenSSLString mirrors OpenSSL's asn1_string_canon: values whose
// ASN.1 tag is a UTF-8 convertible string type (UTF8String, PrintableString,
// IA5String, T61String, BMPString, UniversalString) are converted to UTF-8,
// have leading and trailing ASCII whitespace stripped, internal ASCII
// whitespace collapsed to one space, and ASCII uppercase lowercased, then
// re-encoded as UTF8String. Non-string types are preserved verbatim.
func canonicalizeOpenSSLString(val asn1.RawValue) ([]byte, error) {
	if val.Class != asn1.ClassUniversal || val.IsCompound {
		return val.FullBytes, nil
	}
	var utf8Bytes []byte
	switch val.Tag {
	case asn1.TagUTF8String, asn1.TagPrintableString, asn1.TagIA5String:
		utf8Bytes = val.Bytes
	case asn1.TagT61String:
		utf8Bytes = make([]byte, 0, len(val.Bytes))
		for _, b := range val.Bytes {
			utf8Bytes = utf8.AppendRune(utf8Bytes, rune(b))
		}
	case asn1.TagBMPString:
		if len(val.Bytes)%2 != 0 {
			return nil, errors.New("odd-length BMPString in subject")
		}
		utf8Bytes = make([]byte, 0, len(val.Bytes))
		for i := 0; i < len(val.Bytes); i += 2 {
			r := rune(binary.BigEndian.Uint16(val.Bytes[i : i+2]))
			utf8Bytes = utf8.AppendRune(utf8Bytes, r)
		}
	case 28: // UniversalString (UCS-4 / UTF-32BE)
		if len(val.Bytes)%4 != 0 {
			return nil, errors.New("misaligned UniversalString in subject")
		}
		utf8Bytes = make([]byte, 0, len(val.Bytes))
		for i := 0; i < len(val.Bytes); i += 4 {
			r := rune(binary.BigEndian.Uint32(val.Bytes[i : i+4]))
			utf8Bytes = utf8.AppendRune(utf8Bytes, r)
		}
	default:
		return val.FullBytes, nil
	}

	// Trim leading and trailing ASCII whitespace, collapse internal ASCII
	// whitespace to a single 0x20, and fold ASCII A-Z to a-z.
	start := 0
	for start < len(utf8Bytes) && isOpenSSLAsciiSpace(utf8Bytes[start]) {
		start++
	}
	end := len(utf8Bytes)
	for end > start && isOpenSSLAsciiSpace(utf8Bytes[end-1]) {
		end--
	}
	canon := make([]byte, 0, end-start)
	inSpace := false
	for _, b := range utf8Bytes[start:end] {
		if isOpenSSLAsciiSpace(b) {
			if !inSpace {
				canon = append(canon, ' ')
				inSpace = true
			}
			continue
		}
		inSpace = false
		if b >= 'A' && b <= 'Z' {
			b += 'a' - 'A'
		}
		canon = append(canon, b)
	}
	return encodeDERElement(asn1.TagUTF8String, canon), nil
}

func isOpenSSLAsciiSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\v' || b == '\f' || b == '\r'
}

func encodeDERElement(tag byte, content []byte) []byte {
	n := len(content)
	var header []byte
	switch {
	case n < 128:
		header = []byte{tag, byte(n)}
	case n < 1<<8:
		header = []byte{tag, 0x81, byte(n)}
	case n < 1<<16:
		header = []byte{tag, 0x82, byte(n >> 8), byte(n)}
	case n < 1<<24:
		header = []byte{tag, 0x83, byte(n >> 16), byte(n >> 8), byte(n)}
	default:
		header = []byte{tag, 0x84, byte(n >> 24), byte(n >> 16), byte(n >> 8), byte(n)}
	}
	out := make([]byte, len(header)+n)
	copy(out, header)
	copy(out[len(header):], content)
	return out
}
