package objectstore

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// S3 minimums and maximums, from the API itself rather than from a vendor:
// every part but the last must be at least 5 MiB, and one object is at most
// 10000 parts.
const (
	minPartBytes          = 5 << 20
	defaultPartBytes      = 32 << 20
	maxParts              = 10000
	uploadPartConcurrency = 6
	// abortTimeout bounds how long a failed save waits for the store to discard
	// its parts before it answers the client.
	abortTimeout = 10 * time.Second
)

// SliceReader is an io.Reader that can produce independent concurrent readers
// over non-overlapping byte ranges without sharing a read cursor.
type SliceReader interface {
	Slice(offset, length int64) io.Reader
}

// S3Config is ADR 0007's store contract, verbatim, plus the knobs an operator
// needs to point it at a store on their own LAN.
type S3Config struct {
	Endpoint  string
	Bucket    string
	Region    string
	AccessKey string
	Secret    string
	// Prefix is prepended to every key, so one bucket can hold more than the
	// cache. Callers never see it.
	Prefix string
	// PathStyle addresses the bucket as a path segment rather than as a
	// subdomain. Every store that runs on an operator's own LAN wants this;
	// hosted stores accept it too.
	PathStyle bool
	// PartBytes is the multipart part size. Below minPartBytes the store would
	// refuse the upload, so it is clamped up.
	PartBytes  int64
	HTTPClient *http.Client
	// Now is the clock used for signing. Tests replace it.
	Now func() time.Time
}

// S3 talks to one bucket on one S3-compatible endpoint.
type S3 struct {
	config       S3Config
	creds        credentials
	signingCache atomic.Pointer[cachedSigningKey]
	base         *url.URL
	client       *http.Client
}

// NewS3 validates the store contract and resolves the endpoint once, so a
// misconfigured service fails at startup rather than on the first cache miss
// of the first job.
func NewS3(config S3Config) (*S3, error) {
	for name, value := range map[string]string{
		"ERAINFRA_CACHE_S3_ENDPOINT":   config.Endpoint,
		"ERAINFRA_CACHE_S3_BUCKET":     config.Bucket,
		"ERAINFRA_CACHE_S3_ACCESS_KEY": config.AccessKey,
		"ERAINFRA_CACHE_S3_SECRET":     config.Secret,
	} {
		if strings.TrimSpace(value) == "" {
			return nil, fmt.Errorf("%s is required", name)
		}
	}
	base, err := url.Parse(strings.TrimSuffix(config.Endpoint, "/"))
	if err != nil {
		return nil, fmt.Errorf("ERAINFRA_CACHE_S3_ENDPOINT is not a URL: %w", err)
	}
	if base.Scheme != "http" && base.Scheme != "https" {
		return nil, fmt.Errorf("ERAINFRA_CACHE_S3_ENDPOINT must be http or https, got %q", base.Scheme)
	}
	if config.Region == "" {
		config.Region = "us-east-1"
	}
	if config.PartBytes < minPartBytes {
		config.PartBytes = defaultPartBytes
	}
	client := config.HTTPClient
	if client == nil {
		// No client-level timeout: every request carries its own deadline in
		// its context, and a single ceiling here would either cut a 200 MiB
		// upload short or be too loose to bound a lookup.
		// Size the idle pool for concurrent build-cache lookups and parallel
		// multipart uploads instead of http.DefaultTransport's 2-conn cap.
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.MaxIdleConns = 256
		transport.MaxIdleConnsPerHost = 128
		transport.IdleConnTimeout = 90 * time.Second
		client = &http.Client{Transport: transport}
	}
	return &S3{
		config: config,
		creds:  credentials{accessKey: config.AccessKey, secret: config.Secret, region: config.Region},
		base:   base,
		client: client,
	}, nil
}

func (s *S3) now() time.Time {
	if s.config.Now != nil {
		return s.config.Now()
	}
	return time.Now()
}

func (s *S3) objectURL(key string) *url.URL {
	target := *s.base
	full := s.config.Prefix + key
	var path string
	if s.config.PathStyle {
		path = strings.TrimSuffix(target.Path, "/") + "/" + s.config.Bucket + "/" + full
	} else {
		target.Host = s.config.Bucket + "." + target.Host
		path = strings.TrimSuffix(target.Path, "/") + "/" + full
	}
	// Path and RawPath are set together so the bytes on the wire and the bytes
	// the signature covers are the same by construction. Go's own path escaping
	// leaves characters that AWS's rule encodes, and a disagreement there
	// surfaces only as SignatureDoesNotMatch from the store.
	target.Path = path
	target.RawPath = uriEncode(path, false)
	return &target
}

func (s *S3) bucketURL() *url.URL {
	target := *s.base
	if s.config.PathStyle {
		target.Path = strings.TrimSuffix(target.Path, "/") + "/" + s.config.Bucket
	} else {
		target.Host = s.config.Bucket + "." + target.Host
		target.Path = strings.TrimSuffix(target.Path, "/") + "/"
	}
	target.RawPath = uriEncode(target.Path, false)
	return &target
}

func (s *S3) do(ctx context.Context, method string, target *url.URL, query url.Values,
	header http.Header, body io.Reader, size int64, payloadHash string) (*http.Response, error) {
	signed := *target
	if len(query) > 0 {
		signed.RawQuery = canonicalQuery(query)
	}
	req, err := http.NewRequestWithContext(ctx, method, signed.String(), body)
	if err != nil {
		return nil, err
	}
	// Re-attach the escaped path: http.NewRequest reparses the string form and
	// loses the RawPath we set deliberately above.
	req.URL.Path = signed.Path
	req.URL.RawPath = signed.RawPath
	for name, values := range header {
		for _, value := range values {
			req.Header.Add(name, value)
		}
	}
	if size >= 0 {
		req.ContentLength = size
	}
	now := s.now()
	signRequestWithKey(req, s.creds, signingKeyCached(s.creds, &s.signingCache, now), payloadHash, now)
	return s.client.Do(req)
}

// statusError turns a non-2xx response into an error, reading a bounded amount
// of the store's XML so an operator sees the store's own reason.
func statusError(resp *http.Response) error {
	defer resp.Body.Close() //nolint:errcheck // read-only body; a close error loses nothing
	if resp.StatusCode == http.StatusNotFound {
		return ErrNotFound
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var parsed struct {
		Code    string `xml:"Code"`
		Message string `xml:"Message"`
	}
	if err := xml.Unmarshal(body, &parsed); err == nil && parsed.Code != "" {
		if parsed.Code == "NoSuchKey" || parsed.Code == "NoSuchBucket" {
			return ErrNotFound
		}
		return fmt.Errorf("object store returned %d %s: %s", resp.StatusCode, parsed.Code, parsed.Message)
	}
	return fmt.Errorf("object store returned %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
}

func drain(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()
}

func (s *S3) PutBytes(ctx context.Context, key, contentType string, body []byte) error {
	header := http.Header{}
	if contentType != "" {
		header.Set("Content-Type", contentType)
	}
	resp, err := s.do(ctx, http.MethodPut, s.objectURL(key), nil, header,
		bytes.NewReader(body), int64(len(body)), hashOf(body))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		return statusError(resp)
	}
	drain(resp)
	return nil
}

func (s *S3) GetBytes(ctx context.Context, key string, limit int64) ([]byte, error) {
	reader, _, err := s.Open(ctx, key)
	if err != nil {
		return nil, err
	}
	defer reader.Close() //nolint:errcheck // read-only body; a close error loses nothing
	body, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("object %q is larger than the %d byte limit", key, limit)
	}
	return body, nil
}

func (s *S3) Open(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	resp, err := s.do(ctx, http.MethodGet, s.objectURL(key), nil, nil, nil, -1, emptyPayloadHash)
	if err != nil {
		return nil, 0, err
	}
	if resp.StatusCode/100 != 2 {
		return nil, 0, statusError(resp)
	}
	return resp.Body, resp.ContentLength, nil
}

type listResult struct {
	IsTruncated bool `xml:"IsTruncated"`
	Contents    []struct {
		Key          string `xml:"Key"`
		Size         int64  `xml:"Size"`
		LastModified string `xml:"LastModified"`
	} `xml:"Contents"`
}

func (s *S3) List(ctx context.Context, prefix string, max int) ([]Object, bool, error) {
	return s.ListAfter(ctx, prefix, "", max)
}

func (s *S3) ListAfter(ctx context.Context, prefix, startAfter string, max int) ([]Object, bool, error) {
	query := url.Values{}
	query.Set("list-type", "2")
	query.Set("prefix", s.config.Prefix+prefix)
	query.Set("max-keys", strconv.Itoa(max))
	if startAfter != "" {
		// start-after rather than a continuation token: the caller resumes
		// from the last key it saw, which needs no state carried between
		// pages and works the same against every S3-compatible store.
		query.Set("start-after", s.config.Prefix+startAfter)
	}

	resp, err := s.do(ctx, http.MethodGet, s.bucketURL(), query, nil, nil, -1, emptyPayloadHash)
	if err != nil {
		return nil, false, err
	}
	if resp.StatusCode/100 != 2 {
		return nil, false, statusError(resp)
	}
	defer resp.Body.Close() //nolint:errcheck // read-only body; a close error loses nothing

	var parsed listResult
	if err := xml.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&parsed); err != nil {
		return nil, false, fmt.Errorf("decode listing: %w", err)
	}
	objects := make([]Object, 0, len(parsed.Contents))
	for _, item := range parsed.Contents {
		object := Object{Key: strings.TrimPrefix(item.Key, s.config.Prefix), Size: item.Size}
		if item.LastModified != "" {
			modified, err := time.Parse(time.RFC3339Nano, item.LastModified)
			if err != nil {
				return nil, false, fmt.Errorf("listing for %q has an unreadable LastModified %q: %w",
					item.Key, item.LastModified, err)
			}
			object.LastModified = modified
		}
		objects = append(objects, object)
	}
	return objects, parsed.IsTruncated, nil
}

func (s *S3) Stat(ctx context.Context, key string) (Object, error) {
	resp, err := s.do(ctx, http.MethodHead, s.objectURL(key), nil, nil, nil, -1, emptyPayloadHash)
	if err != nil {
		return Object{}, err
	}
	if resp.StatusCode/100 != 2 {
		return Object{}, statusError(resp)
	}
	drain(resp)
	object := Object{Key: key, Size: resp.ContentLength}
	if value := resp.Header.Get("Last-Modified"); value != "" {
		if modified, err := http.ParseTime(value); err == nil {
			object.LastModified = modified
		}
	}
	return object, nil
}

func (s *S3) Delete(ctx context.Context, key string) error {
	resp, err := s.do(ctx, http.MethodDelete, s.objectURL(key), nil, nil, nil, 0, emptyPayloadHash)
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		if err := statusError(resp); !errors.Is(err, ErrNotFound) {
			return err
		}
		return nil
	}
	drain(resp)
	return nil
}

func (s *S3) PresignGet(_ context.Context, key string, ttl time.Duration) (string, error) {
	if ttl <= 0 {
		return "", errors.New("presigned URL lifetime must be positive")
	}
	now := s.now()
	return presignGetWithKey(s.objectURL(key), s.creds, signingKeyCached(s.creds, &s.signingCache, now), ttl, now), nil
}

func (s *S3) NewUpload(_ context.Context, key string) (Upload, error) {
	return &s3Upload{store: s, key: key}, nil
}

type pendingPart struct {
	body   io.Reader
	offset int64
	size   int64
}

type completedPart struct {
	Number int    `xml:"PartNumber"`
	ETag   string `xml:"ETag"`
}

// multiReadCloser pairs an io.MultiReader with any closers owned by its slices,
// so closing a multipart part body releases its file descriptors immediately.
// Close is synchronized with sync.Once because net/http's writeLoop and the
// part worker's deferred cleanup can close the body concurrently on early error
// or cancellation.
type multiReadCloser struct {
	io.Reader
	closeOnce sync.Once
	closeErr  error
	closers   []io.Closer
}

func (m *multiReadCloser) Close() error {
	m.closeOnce.Do(func() {
		for _, closer := range m.closers {
			if err := closer.Close(); err != nil && m.closeErr == nil {
				m.closeErr = err
			}
		}
		m.closers = nil
	})
	return m.closeErr
}

// s3Upload maps a stream of arbitrary-sized appends onto S3 multipart parts.
//
// The coalescing is the point. BuildKit stages 1 MiB Azure blocks (capture
// L081-L084) and S3 refuses any part under 5 MiB that is not the last one, so
// one-block-one-part would fail every BuildKit upload. Bytes are held as
// readers rather than copied when the caller supplies independent slices
// (*io.SectionReader or SliceReader), so parallel part uploads stream straight
// from disk with no extra memory copy.
type s3Upload struct {
	store    *S3
	key      string
	pending  []pendingPart
	buffered int64
	uploadID string
	nextPart int
	done     bool

	sem          chan struct{}
	uploadCtx    context.Context
	uploadCancel context.CancelFunc
	wg           sync.WaitGroup

	partMu    sync.Mutex
	parts     []completedPart
	uploadErr error
}

func (u *s3Upload) firstErr() error {
	u.partMu.Lock()
	defer u.partMu.Unlock()
	return u.uploadErr
}

func (u *s3Upload) recordErr(err error) {
	u.partMu.Lock()
	if u.uploadErr == nil {
		u.uploadErr = err
	}
	u.partMu.Unlock()
	if u.uploadCancel != nil {
		u.uploadCancel()
	}
}

func (u *s3Upload) waitAndCancel() {
	if u.uploadCancel != nil {
		u.uploadCancel()
	}
	u.wg.Wait()
}

func (u *s3Upload) AddPart(ctx context.Context, body io.Reader, size int64) error {
	if size <= 0 {
		return nil
	}
	if err := u.firstErr(); err != nil {
		return err
	}
	u.pending = append(u.pending, pendingPart{body: body, size: size})
	u.buffered += size
	// Flush in whole PartBytes units, not "everything buffered once we cross the
	// threshold". S3 tolerates parts of any size >= 5 MiB, but R2 refuses a
	// completion whose parts are not all the same size, and an arbitrary chunk
	// stream (BuildKit's 1 MiB Azure blocks) crosses the threshold by a different
	// remainder each time. Emitting exact PartBytes parts and carrying the
	// overshoot forward keeps every part but the last identical.
	for u.buffered >= u.store.config.PartBytes {
		if err := u.flush(ctx, u.store.config.PartBytes); err != nil {
			return err
		}
	}
	return nil
}

// flush schedules exactly n bytes as the next multipart part, leaving any
// buffered remainder for the next part. n must be <= u.buffered.
func (u *s3Upload) flush(ctx context.Context, n int64) error {
	if n <= 0 {
		return nil
	}
	if err := u.firstErr(); err != nil {
		return err
	}
	if u.uploadID == "" {
		if err := u.begin(ctx); err != nil {
			return err
		}
	}
	if u.nextPart >= maxParts {
		return fmt.Errorf("cache entry needs more than %d parts", maxParts)
	}

	// Acquire a worker slot before taking the part so streaming callers face
	// bounded memory backpressure if the object store is slower than the client.
	select {
	case u.sem <- struct{}{}:
	case <-u.uploadCtx.Done():
		if err := u.firstErr(); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return u.uploadCtx.Err()
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := u.firstErr(); err != nil {
		<-u.sem
		return err
	}

	body, err := u.takePart(n)
	if err != nil {
		<-u.sem
		return err
	}

	u.nextPart++
	number := u.nextPart
	u.wg.Add(1)
	go func() {
		defer u.wg.Done()
		defer func() { <-u.sem }()
		defer body.Close() //nolint:errcheck // read-only part reader; a close error loses nothing

		query := url.Values{}
		query.Set("partNumber", strconv.Itoa(number))
		query.Set("uploadId", u.uploadID)

		resp, err := u.store.do(u.uploadCtx, http.MethodPut, u.store.objectURL(u.key), query, nil,
			body, n, unsignedPayload)
		if err != nil {
			u.recordErr(err)
			return
		}
		if resp.StatusCode/100 != 2 {
			u.recordErr(statusError(resp))
			return
		}
		etag := resp.Header.Get("ETag")
		drain(resp)
		if etag == "" {
			u.recordErr(fmt.Errorf("object store returned no ETag for part %d", number))
			return
		}
		u.partMu.Lock()
		u.parts = append(u.parts, completedPart{Number: number, ETag: etag})
		u.partMu.Unlock()
	}()
	return nil
}

// takePart removes exactly n bytes from the front of the pending queue and
// returns an independent io.ReadCloser safe for concurrent upload. Disk-backed
// readers (*io.SectionReader and SliceReader) are sliced with zero copying;
// sequential readers are read synchronously before returning so subsequent
// parts never race on the caller's stream. n must be <= u.buffered.
func (u *s3Upload) takePart(n int64) (io.ReadCloser, error) {
	readers := make([]io.Reader, 0, len(u.pending))
	var closers []io.Closer
	var taken int64
	i := 0
	for i < len(u.pending) && taken < n {
		part := u.pending[i]
		take := min(part.size, n-taken)
		switch r := part.body.(type) {
		case *io.SectionReader:
			readers = append(readers, io.NewSectionReader(r, part.offset, take))
		case SliceReader:
			slice := r.Slice(part.offset, take)
			readers = append(readers, slice)
			if closer, ok := slice.(io.Closer); ok {
				closers = append(closers, closer)
			}
		default:
			buf := make([]byte, take)
			if _, err := io.ReadFull(part.body, buf); err != nil {
				for _, closer := range closers {
					_ = closer.Close()
				}
				return nil, err
			}
			readers = append(readers, bytes.NewReader(buf))
		}
		taken += take
		if take == part.size {
			i++
		} else {
			u.pending[i] = pendingPart{body: part.body, offset: part.offset + take, size: part.size - take}
		}
	}
	u.pending = u.pending[i:]
	u.buffered -= n
	return &multiReadCloser{Reader: io.MultiReader(readers...), closers: closers}, nil
}

// takeReaders removes exactly n bytes from the front of the pending queue for
// the single-PUT fast path (no concurrent reader sharing). n must be <= u.buffered.
func (u *s3Upload) takeReaders(n int64) io.Reader {
	readers := make([]io.Reader, 0, len(u.pending))
	var taken int64
	i := 0
	for i < len(u.pending) && taken < n {
		part := u.pending[i]
		want := n - taken
		if part.size <= want {
			readers = append(readers, io.LimitReader(part.body, part.size))
			taken += part.size
			i++
			continue
		}
		readers = append(readers, io.LimitReader(part.body, want))
		u.pending[i] = pendingPart{body: part.body, size: part.size - want}
		break
	}
	u.pending = u.pending[i:]
	u.buffered -= n
	return io.MultiReader(readers...)
}

func (u *s3Upload) begin(ctx context.Context) error {
	query := url.Values{}
	query.Set("uploads", "")
	resp, err := u.store.do(ctx, http.MethodPost, u.store.objectURL(u.key), query, nil, nil, 0, emptyPayloadHash)
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		return statusError(resp)
	}
	defer resp.Body.Close() //nolint:errcheck // read-only body; a close error loses nothing
	var parsed struct {
		UploadID string `xml:"UploadId"`
	}
	if err := xml.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&parsed); err != nil {
		return fmt.Errorf("decode multipart start: %w", err)
	}
	if parsed.UploadID == "" {
		return errors.New("object store started a multipart upload with no upload id")
	}
	u.uploadID = parsed.UploadID
	u.sem = make(chan struct{}, uploadPartConcurrency)
	u.uploadCtx, u.uploadCancel = context.WithCancel(ctx)
	return nil
}

func (u *s3Upload) Complete(ctx context.Context) error {
	if u.done {
		return nil
	}
	if u.uploadID == "" {
		// Never grew past one part. Most cache entries land here: BuildKit's
		// index blob is about 2 KiB (capture L070) and its empty-layer blob is
		// 116 bytes (capture L058).
		n := u.buffered
		resp, err := u.store.do(ctx, http.MethodPut, u.store.objectURL(u.key), nil, nil,
			u.takeReaders(n), n, unsignedPayload)
		if err != nil {
			return err
		}
		if resp.StatusCode/100 != 2 {
			return statusError(resp)
		}
		drain(resp)
		u.done = true
		return nil
	}
	// The remainder is the last part, which may be any size (S3's floor and R2's
	// uniform-size rule both exempt it). It can also be zero when the stream ended
	// on a PartBytes boundary, in which case the parts already uploaded stand.
	if err := u.flush(ctx, u.buffered); err != nil {
		u.waitAndCancel()
		return err
	}
	stop := context.AfterFunc(ctx, u.uploadCancel)
	defer stop()
	u.wg.Wait()
	if u.uploadCancel != nil {
		u.uploadCancel()
	}
	if err := u.firstErr(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	sort.Slice(u.parts, func(i, j int) bool {
		return u.parts[i].Number < u.parts[j].Number
	})

	body, err := xml.Marshal(struct {
		XMLName xml.Name        `xml:"CompleteMultipartUpload"`
		Parts   []completedPart `xml:"Part"`
	}{Parts: u.parts})
	if err != nil {
		return err
	}
	query := url.Values{}
	query.Set("uploadId", u.uploadID)
	resp, err := u.store.do(ctx, http.MethodPost, u.store.objectURL(u.key), query, nil,
		bytes.NewReader(body), int64(len(body)), hashOf(body))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		return statusError(resp)
	}
	defer resp.Body.Close() //nolint:errcheck // read-only body; a close error loses nothing
	// A multipart completion can fail inside a 200 response: the store starts
	// the body, then writes an <Error> element into it. Treating 200 as success
	// here would commit a cache entry that does not exist.
	tail, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if bytes.Contains(tail, []byte("<Error")) {
		return fmt.Errorf("object store failed the multipart completion: %s", strings.TrimSpace(string(tail)))
	}
	u.done = true
	return nil
}

// Abort discards the upload. The usual reason to abort is that ctx ended, so the
// request to the store does not run under ctx's own deadline: the uploaded parts
// would keep their space in the bucket until a lifecycle rule removes them.
func (u *s3Upload) Abort(ctx context.Context) error {
	u.waitAndCancel()
	u.pending, u.buffered = nil, 0
	if u.uploadID == "" || u.done {
		return nil
	}
	query := url.Values{}
	query.Set("uploadId", u.uploadID)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), abortTimeout)
	defer cancel()
	resp, err := u.store.do(ctx, http.MethodDelete, u.store.objectURL(u.key), query, nil, nil, 0, emptyPayloadHash)
	u.uploadID = ""
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 && resp.StatusCode != http.StatusNotFound {
		return statusError(resp)
	}
	drain(resp)
	return nil
}
