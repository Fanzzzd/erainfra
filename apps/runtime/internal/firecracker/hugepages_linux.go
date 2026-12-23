//go:build linux

package firecracker

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

const (
	defaultHugePages2MDir    = "/sys/kernel/mm/hugepages/hugepages-2048kB"
	firecrackerSocketTimeout = 10 * time.Second
	maxFaultBodyBytes        = 4096
)

func readHostHugePages() (hugePageStats, error) {
	return readHugePageStats(defaultHugePages2MDir)
}

// patchMachineHugePages asks the Firecracker VMM to back guest memory with
// 2 MiB hugepages before InstanceStart.
func patchMachineHugePages(ctx context.Context, socketPath string) error {
	return firecrackerSocketRequest(ctx, socketPath, http.MethodPatch, "/machine-config", []byte(`{"huge_pages":"2M"}`))
}

// putEntropyDevice attaches Firecracker's VirtIO entropy device before
// InstanceStart so the guest CRNG seeds immediately from host entropy.
func putEntropyDevice(ctx context.Context, socketPath string) error {
	return firecrackerSocketRequest(ctx, socketPath, http.MethodPut, "/entropy", []byte(`{}`))
}

// firecrackerSocketRequest sends one JSON HTTP request over Firecracker's Unix
// API socket and returns an error on any non-2xx response.
func firecrackerSocketRequest(
	ctx context.Context,
	socketPath string,
	method string,
	endpoint string,
	body []byte,
) error {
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

	req, err := http.NewRequestWithContext(reqCtx, method, "http://localhost"+endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build Firecracker %s %s request: %w", method, endpoint, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	client := &http.Client{Transport: transport}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("Firecracker %s %s: %w", method, endpoint, err) //nolint:staticcheck // ST1005: Firecracker is a product name
	}
	defer resp.Body.Close() //nolint:errcheck // response body already drained below

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxFaultBodyBytes))
		return nil
	}
	payload, _ := io.ReadAll(io.LimitReader(resp.Body, maxFaultBodyBytes))
	detail := strings.TrimSpace(string(payload))
	if detail == "" {
		return fmt.Errorf("Firecracker %s %s returned HTTP %d", method, endpoint, resp.StatusCode) //nolint:staticcheck // ST1005: Firecracker is a product name
	}
	return fmt.Errorf("Firecracker %s %s returned HTTP %d: %s", method, endpoint, resp.StatusCode, detail) //nolint:staticcheck // ST1005: Firecracker is a product name
}
