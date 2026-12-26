package objectstore

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Fanzzzd/erainfra/apps/cache-service/internal/objectstore/fakes3"
)

func newTestStore(t *testing.T, store *fakes3.Server, partBytes int64) *S3 {
	t.Helper()
	s3, err := NewS3(S3Config{
		Endpoint:  store.URL,
		Bucket:    store.Bucket,
		AccessKey: store.AccessKey,
		Secret:    store.Secret,
		Region:    "us-east-1",
		Prefix:    "erainfra-cache/v1/",
		PathStyle: true,
		PartBytes: partBytes,
	})
	if err != nil {
		t.Fatal(err)
	}
	return s3
}

func TestPutAndGetRoundTrip(t *testing.T) {
	fake := fakes3.New()
	defer fake.Close()
	store := newTestStore(t, fake, 0)

	if err := store.PutBytes(context.Background(), "entries/a", "application/json", []byte(`{"ok":true}`)); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetBytes(context.Background(), "entries/a", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != `{"ok":true}` {
		t.Errorf("GetBytes = %q", got)
	}
	// The configured prefix is the store's business, never the caller's.
	if _, ok := fake.Object("erainfra-cache/v1/entries/a"); !ok {
		t.Errorf("object landed under %v, want the configured prefix", fake.Keys())
	}
}

func TestGetMissingObjectIsErrNotFound(t *testing.T) {
	fake := fakes3.New()
	defer fake.Close()
	store := newTestStore(t, fake, 0)

	if _, err := store.GetBytes(context.Background(), "entries/missing", 1<<20); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

func TestListReportsTruncation(t *testing.T) {
	fake := fakes3.New()
	defer fake.Close()
	store := newTestStore(t, fake, 0)

	for _, name := range []string{"entries/a", "entries/b", "entries/c"} {
		if err := store.PutBytes(context.Background(), name, "", []byte("x")); err != nil {
			t.Fatal(err)
		}
	}
	objects, truncated, err := store.List(context.Background(), "entries/", 2)
	if err != nil {
		t.Fatal(err)
	}
	if !truncated {
		t.Error("truncated = false, want true: a caller picking the newest match out of a partial page is picking out of the wrong set")
	}
	if len(objects) != 2 || objects[0].Key != "entries/a" {
		t.Fatalf("objects = %+v", objects)
	}
}

// The Azure block sizes in the capture are 1 MiB (BuildKit, L081-L084) and
// 64 MiB (@actions/cache, L034-L036). S3 refuses any non-final part under
// 5 MiB, so a one-block-one-part translation would fail every BuildKit upload.
// The fake store enforces the 5 MiB floor, so this test fails if the
// coalescing regresses.
func TestUploadCoalescesSmallBlocksIntoLegalParts(t *testing.T) {
	fake := fakes3.New()
	defer fake.Close()
	store := newTestStore(t, fake, 8<<20)

	upload, err := store.NewUpload(context.Background(), "blobs/large")
	if err != nil {
		t.Fatal(err)
	}
	block := bytes.Repeat([]byte("a"), 1<<20)
	want := make([]byte, 0, 20<<20)
	for i := 0; i < 20; i++ {
		if err := upload.AddPart(context.Background(), bytes.NewReader(block), int64(len(block))); err != nil {
			t.Fatal(err)
		}
		want = append(want, block...)
	}
	if err := upload.Complete(context.Background()); err != nil {
		t.Fatal(err)
	}

	got, ok := fake.Object("erainfra-cache/v1/blobs/large")
	if !ok {
		t.Fatal("object was not written")
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("assembled %d bytes, want %d", len(got), len(want))
	}
}

// R2, unlike S3, refuses a completion whose parts are not all the same size.
// An arbitrary chunk stream crosses the PartBytes threshold by a different
// remainder each time, so flushing "everything buffered once we cross" produces
// parts of differing sizes and fails against R2. The fake now enforces R2's
// uniform-part rule, so this test — a deliberately irregular stream that no
// single chunk size could have produced — fails if the client stops emitting
// exact PartBytes parts.
func TestUploadEmitsUniformPartsFromAnIrregularStream(t *testing.T) {
	fake := fakes3.New()
	defer fake.Close()
	const partBytes = 8 << 20
	store := newTestStore(t, fake, partBytes)

	upload, err := store.NewUpload(context.Background(), "blobs/irregular")
	if err != nil {
		t.Fatal(err)
	}
	// Sizes in MiB, none equal to PartBytes and some larger than it, so the
	// straddle path (a single chunk split across two parts) is exercised too.
	sizes := []int{3, 7, 2, 9, 4, 6, 5, 1, 10, 3}
	want := make([]byte, 0)
	for i, mib := range sizes {
		block := bytes.Repeat([]byte{byte('a' + i)}, mib<<20)
		if err := upload.AddPart(context.Background(), bytes.NewReader(block), int64(len(block))); err != nil {
			t.Fatal(err)
		}
		want = append(want, block...)
	}
	if err := upload.Complete(context.Background()); err != nil {
		t.Fatalf("Complete on an irregular stream failed (non-uniform parts?): %v", err)
	}

	got, ok := fake.Object("erainfra-cache/v1/blobs/irregular")
	if !ok {
		t.Fatal("object was not written")
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("assembled %d bytes, want %d", len(got), len(want))
	}
}

func TestSmallUploadIsWrittenWhole(t *testing.T) {
	fake := fakes3.New()
	defer fake.Close()
	store := newTestStore(t, fake, 8<<20)

	upload, err := store.NewUpload(context.Background(), "blobs/small")
	if err != nil {
		t.Fatal(err)
	}
	// 116 bytes is the size BuildKit's empty-layer blob arrives at (capture
	// L058), and most cache entries look more like it than like 200 MiB.
	body := bytes.Repeat([]byte("z"), 116)
	if err := upload.AddPart(context.Background(), bytes.NewReader(body), int64(len(body))); err != nil {
		t.Fatal(err)
	}
	if err := upload.Complete(context.Background()); err != nil {
		t.Fatal(err)
	}
	got, ok := fake.Object("erainfra-cache/v1/blobs/small")
	if !ok || !bytes.Equal(got, body) {
		t.Fatalf("object = %q, ok = %v", got, ok)
	}
}

func TestPresignedURLReadsExactlyOneObjectByGET(t *testing.T) {
	fake := fakes3.New()
	defer fake.Close()
	store := newTestStore(t, fake, 0)
	if err := store.PutBytes(context.Background(), "blobs/one", "", []byte("payload")); err != nil {
		t.Fatal(err)
	}

	signed, err := store.PresignGet(context.Background(), "blobs/one", 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	// Rule 4: what a job holds must not be a credential for the bucket.
	if strings.Contains(signed, fake.Secret) {
		t.Fatal("presigned URL leaked the secret key")
	}

	get, err := http.NewRequestWithContext(t.Context(), http.MethodGet, signed, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(get)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close() //nolint:errcheck // read-only body; a close error loses nothing
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || string(body) != "payload" {
		t.Fatalf("GET presigned = %d %q", resp.StatusCode, body)
	}

	// Same URL, different method. The method is inside the signature, so the
	// store refuses it.
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPut, signed, strings.NewReader("poison"))
	replay, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer replay.Body.Close() //nolint:errcheck // read-only body; a close error loses nothing
	if replay.StatusCode == http.StatusOK {
		t.Fatal("a GET presigned URL was accepted as a PUT")
	}
	if stored, _ := fake.Object("erainfra-cache/v1/blobs/one"); string(stored) != "payload" {
		t.Fatalf("object was rewritten through the download URL: %q", stored)
	}
}

// The method really is part of what is signed, rather than something the fake
// happens to check.
func TestPresignSignatureIsBoundToTheMethod(t *testing.T) {
	target, _ := url.Parse("https://store.example/bucket/blobs/one")
	creds := credentials{accessKey: "AKIA", secret: "secret-secret-secret", region: "us-east-1"}
	at := time.Date(2026, 8, 18, 0, 0, 0, 0, time.UTC)

	signed := presignGet(target, creds, time.Minute, at)
	parsed, _ := url.Parse(signed)
	query := parsed.Query()
	getSignature := query.Get("X-Amz-Signature")

	query.Del("X-Amz-Signature")
	canonical := strings.Join([]string{
		http.MethodPut,
		canonicalURI(target),
		canonicalQuery(query),
		"host:" + target.Host + "\n",
		"host",
		unsignedPayload,
	}, "\n")
	scope := at.Format(dateLayout) + "/us-east-1/s3/aws4_request"
	putSignature := hexOf(hmacSHA256(signingKey(creds, at), stringToSign(at.Format(isoLayout), scope, canonical)))

	if getSignature == putSignature {
		t.Fatal("the same signature verifies for GET and PUT; the URL is not method-scoped")
	}
}

// The dangerous outage shape is a store that accepts the connection and never
// answers. Every S3 call carries the caller's context, so the deadline the
// handler set is the deadline the socket gets.
func TestEveryStoreCallIsBoundedByItsContext(t *testing.T) {
	blocked := make(chan struct{})
	hung := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-blocked }))
	// Release the handler before closing the server: httptest.Close waits for
	// outstanding requests, and a handler still parked on the channel would
	// hang the test rather than the service.
	defer func() {
		close(blocked)
		hung.Close()
	}()

	store, err := NewS3(S3Config{
		Endpoint: hung.URL, Bucket: "b", AccessKey: "a", Secret: "s", PathStyle: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	start := time.Now()
	if _, err := store.GetBytes(ctx, "entries/a", 1<<20); err == nil {
		t.Fatal("a hung store returned no error")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("GetBytes against a hung store took %s, want the 100ms context deadline", elapsed)
	}
}

func hexOf(raw []byte) string {
	const digits = "0123456789abcdef"
	out := make([]byte, 0, len(raw)*2)
	for _, b := range raw {
		out = append(out, digits[b>>4], digits[b&0xf])
	}
	return string(out)
}

type testSliceReader struct {
	data []byte
}

func (r *testSliceReader) Read(p []byte) (int, error) {
	return 0, io.EOF
}

func (r *testSliceReader) Slice(offset, length int64) io.Reader {
	return bytes.NewReader(r.data[offset : offset+length])
}

func TestParallelMultipartUploadPreservesOrderAndUniformParts(t *testing.T) {
	fake := fakes3.New()
	defer fake.Close()
	const partBytes = 5 << 20
	store := newTestStore(t, fake, partBytes)

	// Mix *io.SectionReader and SliceReader across part boundaries (3 parts of
	// 5 MiB + a 2 MiB final part = 17 MiB).
	partA := bytes.Repeat([]byte("A"), 7<<20)
	partB := bytes.Repeat([]byte("B"), 6<<20)
	partC := bytes.Repeat([]byte("C"), 4<<20)
	want := append(append(append([]byte(nil), partA...), partB...), partC...)

	upload, err := store.NewUpload(context.Background(), "blobs/parallel")
	if err != nil {
		t.Fatal(err)
	}
	if err := upload.AddPart(context.Background(), io.NewSectionReader(bytes.NewReader(partA), 0, int64(len(partA))), int64(len(partA))); err != nil {
		t.Fatal(err)
	}
	if err := upload.AddPart(context.Background(), &testSliceReader{data: partB}, int64(len(partB))); err != nil {
		t.Fatal(err)
	}
	if err := upload.AddPart(context.Background(), io.NewSectionReader(bytes.NewReader(partC), 0, int64(len(partC))), int64(len(partC))); err != nil {
		t.Fatal(err)
	}
	if err := upload.Complete(context.Background()); err != nil {
		t.Fatalf("Complete failed: %v", err)
	}
	got, ok := fake.Object("erainfra-cache/v1/blobs/parallel")
	if !ok {
		t.Fatal("object was not written")
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("assembled %d bytes, want %d with exact byte order", len(got), len(want))
	}
}

type closingSliceReader struct {
	mu          sync.Mutex
	slices      []*closingSlice
	totalCloses atomic.Int64
}

type closingSlice struct {
	mu        sync.Mutex
	remaining int64
	closed    bool
	closes    int
	parent    *closingSliceReader
}

func (r *closingSliceReader) Read([]byte) (int, error) {
	return 0, io.EOF
}

func (r *closingSliceReader) Slice(_, length int64) io.Reader {
	s := &closingSlice{remaining: length, parent: r}
	r.mu.Lock()
	r.slices = append(r.slices, s)
	r.mu.Unlock()
	return s
}

func (s *closingSlice) Read(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0, os.ErrClosed
	}
	if s.remaining <= 0 {
		return 0, io.EOF
	}
	n := min(int64(len(p)), s.remaining, 16<<10)
	clear(p[:n])
	s.remaining -= n
	return int(n), nil
}

func (s *closingSlice) Close() error {
	s.mu.Lock()
	s.closed = true
	s.closes++
	s.mu.Unlock()
	s.parent.totalCloses.Add(1)
	return nil
}

func TestParallelMultipartCancellationAndEarlyErrorNoRace(t *testing.T) {
	const partBytes = 5 << 20

	t.Run("sibling failure cancels active streaming part", func(t *testing.T) {
		part1Streaming := make(chan struct{})
		var markStreaming sync.Once
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost && r.URL.Query().Has("uploads") {
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, `<InitiateMultipartUploadResult><UploadId>u1</UploadId></InitiateMultipartUploadResult>`)
				return
			}
			if r.Method == http.MethodDelete {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			switch r.URL.Query().Get("partNumber") {
			case "1":
				buf := make([]byte, 32<<10)
				_, _ = io.ReadFull(r.Body, buf)
				markStreaming.Do(func() { close(part1Streaming) })
				select {
				case <-r.Context().Done():
				case <-time.After(2 * time.Second):
				}
				w.WriteHeader(http.StatusInternalServerError)
			case "2":
				select {
				case <-part1Streaming:
				case <-r.Context().Done():
				}
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = io.WriteString(w, "boom")
			default:
				w.WriteHeader(http.StatusInternalServerError)
			}
		}))
		defer srv.Close()

		store, err := NewS3(S3Config{
			Endpoint:  srv.URL,
			Bucket:    "b",
			AccessKey: "a",
			Secret:    "s",
			PathStyle: true,
			PartBytes: partBytes,
		})
		if err != nil {
			t.Fatal(err)
		}

		reader := &closingSliceReader{}
		upload, err := store.NewUpload(context.Background(), "blobs/cancel-race")
		if err != nil {
			t.Fatal(err)
		}
		if err := upload.AddPart(context.Background(), reader, 2*partBytes); err != nil {
			t.Fatalf("AddPart failed unexpectedly before Complete: %v", err)
		}
		if err := upload.Complete(context.Background()); err == nil {
			t.Fatal("Complete succeeded despite part 2 returning 500")
		}
		_ = upload.Abort(context.Background())

		reader.mu.Lock()
		defer reader.mu.Unlock()
		if len(reader.slices) != 2 {
			t.Fatalf("created %d slices, want 2", len(reader.slices))
		}
		for i, sl := range reader.slices {
			sl.mu.Lock()
			closed, closes := sl.closed, sl.closes
			sl.mu.Unlock()
			if !closed || closes != 1 {
				t.Fatalf("slice %d closed=%v closes=%d, want closed=true closes=1", i, closed, closes)
			}
		}
	})

	t.Run("early 500 while part body is streaming", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost && r.URL.Query().Has("uploads") {
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, `<InitiateMultipartUploadResult><UploadId>u2</UploadId></InitiateMultipartUploadResult>`)
				return
			}
			if r.Method == http.MethodDelete {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			var one [1]byte
			_, _ = r.Body.Read(one[:])
			w.Header().Set("Connection", "close")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, "early fail")
		}))
		defer srv.Close()

		store, err := NewS3(S3Config{
			Endpoint:  srv.URL,
			Bucket:    "b",
			AccessKey: "a",
			Secret:    "s",
			PathStyle: true,
			PartBytes: partBytes,
		})
		if err != nil {
			t.Fatal(err)
		}

		reader := &closingSliceReader{}
		upload, err := store.NewUpload(context.Background(), "blobs/early-500")
		if err != nil {
			t.Fatal(err)
		}
		if err := upload.AddPart(context.Background(), reader, partBytes); err != nil {
			t.Fatalf("AddPart failed unexpectedly: %v", err)
		}
		if err := upload.Complete(context.Background()); err == nil {
			t.Fatal("Complete succeeded despite early 500")
		}
		_ = upload.Abort(context.Background())
	})
}

func TestParallelMultipartContextCancellationOnFlushAndComplete(t *testing.T) {
	const partBytes = 5 << 20

	t.Run("flush returns uploadCtx error when caller ctx is live", func(t *testing.T) {
		uploadCtx, uploadCancel := context.WithCancel(context.Background())
		uploadCancel()
		sem := make(chan struct{}, 1)
		sem <- struct{}{}
		u := &s3Upload{
			uploadID:     "u-cancelled",
			buffered:     partBytes,
			sem:          sem,
			uploadCtx:    uploadCtx,
			uploadCancel: uploadCancel,
		}
		if err := u.flush(context.Background(), partBytes); !errors.Is(err, context.Canceled) {
			t.Fatalf("flush returned %v, want context.Canceled", err)
		}
	})

	t.Run("Complete honors its own shorter context", func(t *testing.T) {
		partHeld := make(chan struct{})
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost && r.URL.Query().Has("uploads") {
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, `<InitiateMultipartUploadResult><UploadId>u3</UploadId></InitiateMultipartUploadResult>`)
				return
			}
			if r.Method == http.MethodDelete {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			close(partHeld)
			select {
			case <-r.Context().Done():
			case <-release:
			}
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer func() {
			close(release)
			srv.Close()
		}()

		store, err := NewS3(S3Config{
			Endpoint:  srv.URL,
			Bucket:    "b",
			AccessKey: "a",
			Secret:    "s",
			PathStyle: true,
			PartBytes: partBytes,
		})
		if err != nil {
			t.Fatal(err)
		}

		reader := &closingSliceReader{}
		upload, err := store.NewUpload(context.Background(), "blobs/short-complete")
		if err != nil {
			t.Fatal(err)
		}
		if err := upload.AddPart(context.Background(), reader, partBytes); err != nil {
			t.Fatal(err)
		}
		<-partHeld

		shortCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		start := time.Now()
		err = upload.Complete(shortCtx)
		elapsed := time.Since(start)
		if err == nil {
			t.Fatal("Complete succeeded despite short context expiring")
		}
		if elapsed > time.Second {
			t.Fatalf("Complete took %s, want prompt return on 50ms context deadline", elapsed)
		}
		_ = upload.Abort(context.Background())
	})
}

// The usual reason to abort is a budget that ran out, so the abort cannot run
// under that same context: the parts already uploaded would keep their space.
func TestAbortReachesTheStoreAfterItsContextEnded(t *testing.T) {
	const partBytes = 5 << 20
	fake := fakes3.New()
	blocked := make(chan struct{})
	t.Cleanup(func() {
		close(blocked)
		fake.Close()
	})
	var aborts atomic.Int32
	fake.SetFail(func(method, _ string, query map[string][]string) int {
		if method == http.MethodDelete && len(query["uploadId"]) == 1 {
			aborts.Add(1)
		}
		return 0
	})
	fake.SetStall(func(method, _ string) <-chan struct{} {
		if method == http.MethodPut {
			return blocked
		}
		return nil
	})
	upload, err := newTestStore(t, fake, partBytes).NewUpload(t.Context(), "blobs/timed-out")
	if err != nil {
		t.Fatal(err)
	}
	if err := upload.AddPart(t.Context(), bytes.NewReader(make([]byte, partBytes)), partBytes); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := upload.Complete(ctx); err == nil {
		t.Fatal("Complete succeeded against a store that stopped answering")
	}
	if err := upload.Abort(ctx); err != nil {
		t.Errorf("Abort = %v", err)
	}
	if got := aborts.Load(); got != 1 {
		t.Fatalf("the store saw %d aborts, want 1", got)
	}
}
