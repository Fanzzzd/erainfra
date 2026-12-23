package firecracker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"
)

const maxConsoleTailBytes int64 = 64 << 10
const warmReadyMarker = "\x1eRUNNER_CENTER_WARM_READY"
const consoleMarkerPollInterval = 10 * time.Millisecond

func waitForConsoleMarker(ctx context.Context, path, marker string) error {
	markerBytes := []byte(marker)
	overlap := max(0, len(markerBytes)-1)

	var (
		console *os.File
		offset  int64
		tail    []byte
		buf     = make([]byte, 8<<10)
	)
	defer func() {
		if console != nil {
			_ = console.Close()
		}
	}()

	scan := func() (bool, error) {
		if console == nil {
			file, err := os.Open(path)
			if err != nil {
				return false, err
			}
			console = file
			if info, statErr := console.Stat(); statErr == nil && info.Size() > maxConsoleTailBytes {
				offset = info.Size() - maxConsoleTailBytes
				if _, seekErr := console.Seek(offset, io.SeekStart); seekErr != nil {
					return false, seekErr
				}
			}
		} else if info, statErr := console.Stat(); statErr == nil && info.Size() < offset {
			// File was truncated or rewritten from the beginning.
			offset = 0
			tail = tail[:0]
			if _, seekErr := console.Seek(0, io.SeekStart); seekErr != nil {
				return false, seekErr
			}
		}

		for {
			n, err := console.Read(buf)
			if n > 0 {
				offset += int64(n)
				chunk := buf[:n]
				if len(tail) > 0 {
					combined := make([]byte, len(tail)+n)
					copy(combined, tail)
					copy(combined[len(tail):], chunk)
					if bytes.Contains(combined, markerBytes) {
						return true, nil
					}
					if overlap > 0 {
						keep := min(overlap, len(combined))
						tail = append(tail[:0], combined[len(combined)-keep:]...)
					}
				} else {
					if bytes.Contains(chunk, markerBytes) {
						return true, nil
					}
					if overlap > 0 {
						keep := min(overlap, len(chunk))
						tail = append(tail[:0], chunk[len(chunk)-keep:]...)
					}
				}
			}
			if errors.Is(err, io.EOF) {
				return false, nil
			}
			if err != nil {
				return false, err
			}
		}
	}

	ticker := time.NewTicker(consoleMarkerPollInterval)
	defer ticker.Stop()
	for {
		found, err := scan()
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("read VM console readiness: %w", err)
		}
		if found {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for guest warm readiness: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

func parseExperimentResult(path string, token string) (int, error) {
	console, err := os.Open(path)
	if err != nil {
		return 1, fmt.Errorf("open Experiment console result: %w", err)
	}
	defer console.Close() //nolint:errcheck // read-only file; a close error loses nothing
	info, err := console.Stat()
	if err != nil {
		return 1, fmt.Errorf("stat Experiment console result: %w", err)
	}
	start := max(int64(0), info.Size()-maxConsoleTailBytes)
	if _, err := console.Seek(start, io.SeekStart); err != nil {
		return 1, fmt.Errorf("seek Experiment console result: %w", err)
	}
	payload, err := io.ReadAll(io.LimitReader(console, maxConsoleTailBytes))
	if err != nil {
		return 1, fmt.Errorf("read Experiment console result: %w", err)
	}
	marker := "\x1eRUNNER_CENTER_RESULT:" + token + ":"
	index := strings.LastIndex(string(payload), marker)
	if index < 0 {
		return 1, errors.New("Experiment exited without an authenticated result marker") //nolint:staticcheck // ST1005: Experiment is a capitalized domain term here, like Attempt
	}
	value := string(payload[index+len(marker):])
	if lineEnd := strings.IndexByte(value, '\n'); lineEnd >= 0 {
		value = value[:lineEnd]
	}
	parsed, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil || parsed < 0 || parsed > 255 {
		return 1, errors.New("Experiment returned an invalid exit code marker") //nolint:staticcheck // ST1005: Experiment is a capitalized domain term here, like Attempt
	}
	return parsed, nil
}
