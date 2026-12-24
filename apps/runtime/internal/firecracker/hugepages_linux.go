//go:build linux

package firecracker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const defaultProcRoot = "/proc"

const (
	defaultHugePages2MDir    = "/sys/kernel/mm/hugepages/hugepages-2048kB"
	hugePage2MSizeKiB        = 2048
	firecrackerSocketTimeout = 10 * time.Second
	maxFaultBodyBytes        = 4096
)

func readHostHugePages() (hugePageStats, error) {
	return readHugePageStats(defaultHugePages2MDir)
}

func readHostProcessHugePages2M(pid int) int64 {
	return readProcessHugePages2M(defaultProcRoot, pid)
}

// readProcessHugePages2M reads the HugetlbPages counter from /proc/<pid>/status
// and returns the number of 2 MiB hugepages currently faulted by that process.
// Any read or parse failure returns 0 so callers conservatively treat all
// reserved pages as still unfaulted.
func readProcessHugePages2M(procRoot string, pid int) int64 {
	if pid <= 0 {
		return 0
	}
	raw, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "status"))
	if err != nil {
		return 0
	}
	for line := range strings.SplitSeq(string(raw), "\n") {
		if !strings.HasPrefix(line, "HugetlbPages:") {
			continue
		}
		fields := strings.Fields(strings.TrimPrefix(line, "HugetlbPages:"))
		if len(fields) == 0 {
			return 0
		}
		kib, parseErr := strconv.ParseInt(fields[0], 10, 64)
		if parseErr != nil || kib <= 0 {
			return 0
		}
		return kib / hugePage2MSizeKiB
	}
	return 0
}

type firecrackerHTTPStatusError struct {
	Method     string
	Endpoint   string
	StatusCode int
	Detail     string
}

func (e *firecrackerHTTPStatusError) Error() string {
	if e.Detail == "" {
		return fmt.Sprintf("Firecracker %s %s returned HTTP %d", e.Method, e.Endpoint, e.StatusCode)
	}
	return fmt.Sprintf("Firecracker %s %s returned HTTP %d: %s", e.Method, e.Endpoint, e.StatusCode, e.Detail)
}

// patchMachineHugePages asks the Firecracker VMM to back guest memory with
// 2 MiB hugepages before InstanceStart.
func patchMachineHugePages(ctx context.Context, socketPath string) error {
	_, err := firecrackerSocketRequest(ctx, socketPath, http.MethodPatch, "/machine-config", []byte(`{"huge_pages":"2M"}`))
	return err
}

// getMachineHugePages reads the active huge_pages setting from Firecracker's
// /machine-config endpoint.
func getMachineHugePages(ctx context.Context, socketPath string) (string, error) {
	payload, err := firecrackerSocketRequest(ctx, socketPath, http.MethodGet, "/machine-config", nil)
	if err != nil {
		return "", err
	}
	var cfg struct {
		HugePages string `json:"huge_pages"`
	}
	if err := json.Unmarshal(payload, &cfg); err != nil {
		return "", fmt.Errorf("parse Firecracker GET /machine-config: %w", err)
	}
	return strings.TrimSpace(cfg.HugePages), nil
}

// configureMachineHugePages enables 2 MiB hugepages on a Firecracker VMM before
// InstanceStart. On an ambiguous PATCH failure (timeout, EOF, or 5xx), it
// inspects GET /machine-config before deciding whether to release the hugepage
// reservation, and aborts the boot rather than booting unaccounted hugepages if
// the VMM's state cannot be confirmed.
func configureMachineHugePages(
	ctx context.Context,
	socketPath string,
	mode string,
	res *hugePageReservation,
	vmID string,
) error {
	patchErr := patchMachineHugePages(ctx, socketPath)
	if patchErr == nil {
		return nil
	}

	var statusErr *firecrackerHTTPStatusError
	if errors.As(patchErr, &statusErr) && statusErr.StatusCode >= 400 && statusErr.StatusCode < 500 {
		res.Release()
		if mode == HugePages2M {
			return fmt.Errorf("enable 2 MiB hugepages: %w", patchErr)
		}
		slog.Warn("Firecracker rejected 2 MiB hugepages; continuing with 4 KiB/THP",
			"vm", vmID, "error", patchErr)
		return nil
	}

	if mode == HugePages2M {
		// Keep res held until the VMM exits; Firecracker may have applied the
		// PATCH before the socket error occurred.
		return fmt.Errorf("enable 2 MiB hugepages: %w", patchErr)
	}

	actual, getErr := getMachineHugePages(ctx, socketPath)
	if getErr != nil {
		return fmt.Errorf("verify 2 MiB hugepages after PATCH error (%v): %w", patchErr, getErr)
	}
	if strings.EqualFold(actual, "2M") {
		slog.Warn("Firecracker applied 2 MiB hugepages despite PATCH error; retaining reservation",
			"vm", vmID, "error", patchErr)
		return nil
	}
	if strings.EqualFold(actual, "None") {
		res.Release()
		slog.Warn("Firecracker huge_pages remained disabled after PATCH error; continuing with 4 KiB/THP",
			"vm", vmID, "error", patchErr)
		return nil
	}
	return fmt.Errorf("unexpected Firecracker huge_pages state %q after PATCH error: %w", actual, patchErr)
}

// putEntropyDevice attaches Firecracker's VirtIO entropy device before
// InstanceStart so the guest CRNG seeds immediately from host entropy.
func putEntropyDevice(ctx context.Context, socketPath string) error {
	_, err := firecrackerSocketRequest(ctx, socketPath, http.MethodPut, "/entropy", []byte(`{}`))
	return err
}

// firecrackerSocketRequest sends one JSON HTTP request over Firecracker's Unix
// API socket and returns the response payload or an error on any non-2xx reply.
func firecrackerSocketRequest(
	ctx context.Context,
	socketPath string,
	method string,
	endpoint string,
	body []byte,
) ([]byte, error) {
	reqCtx, cancel := context.WithTimeout(ctx, firecrackerSocketTimeout)
	defer cancel()

	dialer := &net.Dialer{Timeout: firecrackerSocketTimeout}
	transport := &http.Transport{
		DialContext: func(dialCtx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(dialCtx, "unix", socketPath)
		},
		DisableKeepAlives: true,
	}
	defer transport.CloseIdleConnections()

	var bodyReader io.Reader
	if body != nil {
		bodyReader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(reqCtx, method, "http://localhost"+endpoint, bodyReader)
	if err != nil {
		return nil, fmt.Errorf("build Firecracker %s %s request: %w", method, endpoint, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")

	client := &http.Client{Transport: transport}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("Firecracker %s %s: %w", method, endpoint, err) //nolint:staticcheck // ST1005: Firecracker is a product name
	}
	defer resp.Body.Close() //nolint:errcheck // response body already drained below

	payload, readErr := io.ReadAll(io.LimitReader(resp.Body, maxFaultBodyBytes))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if readErr != nil {
			return nil, fmt.Errorf("read Firecracker %s %s response: %w", method, endpoint, readErr)
		}
		return payload, nil
	}
	return nil, &firecrackerHTTPStatusError{
		Method:     method,
		Endpoint:   endpoint,
		StatusCode: resp.StatusCode,
		Detail:     strings.TrimSpace(string(payload)),
	}
}
