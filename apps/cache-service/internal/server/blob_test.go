package server

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestBlockReaderConcurrentReadAndCloseNeverReopens(t *testing.T) {
	path := filepath.Join(t.TempDir(), "block.bin")
	payload := bytes.Repeat([]byte("block-data"), 1024)
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		t.Fatal(err)
	}

	for range 64 {
		base := &blockReader{path: path, remaining: int64(len(payload))}
		slice, ok := base.Slice(10, int64(len(payload)-10)).(*blockReader)
		if !ok {
			t.Fatal("Slice did not return *blockReader")
		}

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			buf := make([]byte, 256)
			for {
				_, err := slice.Read(buf)
				if err != nil {
					if !errors.Is(err, io.EOF) && !errors.Is(err, os.ErrClosed) {
						t.Errorf("unexpected Read error: %v", err)
					}
					return
				}
			}
		}()
		go func() {
			defer wg.Done()
			_ = slice.Close()
		}()
		wg.Wait()

		// After Close, subsequent Reads must return os.ErrClosed and never
		// reopen the file descriptor.
		var one [1]byte
		if _, err := slice.Read(one[:]); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("Read after Close returned %v, want os.ErrClosed", err)
		}
		slice.mu.Lock()
		reopened := slice.file != nil
		slice.mu.Unlock()
		if reopened {
			t.Fatal("blockReader reopened its file after Close")
		}
	}
}
