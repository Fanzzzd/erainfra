// Package logrelay uploads a job's step logs to GitHub in parallel, from
// inside the guest, while GitHub's runner believes it uploads them one by one.
//
// The runner uploads every step's log on its own: it asks GitHub for a signed
// URL, writes the log to blob storage and tells GitHub the log is complete.
// It does these in order and one log at a time, and it reports the job as
// completed only after the last one. A Worker far from GitHub pays three round
// trips per log, so the logs of a job's last few steps hold the job open for
// seconds after its work is done, and hold every job that needs it too.
//
// The guest already terminates TLS for GitHub's results host (package
// cacheintercept). For a step log the runner writes in one piece, the relay
// answers each of the three requests at once and sends the real ones in the
// background, several logs at a time. The runner uploads the job's own log last,
// to GitHub, without the relay. That log's completion is the barrier: the relay
// lets it through only after every upload it still owes has ended or
// barrierTimeout has passed. So a job GitHub shows as completed has its logs
// stored, except a log that failed or was still stuck then. The journal reports
// both.
//
// The relay learns what GitHub's answers look like from the first log, which
// it forwards unchanged. Every request it does not recognize, a log written in
// several pieces among them, goes to GitHub as the runner sent it. The runner
// treats a log upload as best effort and goes on after a failure; the relay
// retries one as often as the runner would and then logs it.
package logrelay

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	receiver    = "/twirp/results.services.receiver.Receiver/"
	signStep    = receiver + "GetStepLogsSignedBlobURL"
	stepDone    = receiver + "CreateStepLogsMetadata"
	jobDone     = receiver + "CreateJobLogsMetadata"
	localPrefix = "/_erainfra-log/"

	azureStorage = "BLOB_STORAGE_TYPE_AZURE"
	blobExists   = "BlobAlreadyExists" // Azure's error code
	appendBlock  = "appendblock"       // Azure's operation that adds to a blob

	// maxLogBytes is the largest log the relay holds in memory, and
	// maxPendingBytes the most it holds at a time. A log past either is
	// written while the runner waits, as without the relay.
	maxLogBytes     = 1 << 20
	maxPendingBytes = 32 << 20
	// maxMessageBytes bounds a request or answer of the results API.
	maxMessageBytes = 64 << 10
	// parallelUploads is how many background requests are in flight at a time.
	parallelUploads = 8
	// maxLogs is how many logs the relay keeps track of at a time. Past it, a
	// log is signed by GitHub and the relay does not see its content.
	maxLogs = 256
	// attempts and attemptTimeout are the runner's own for a blob upload.
	attempts       = 4
	attemptTimeout = 30 * time.Second
	// barrierTimeout is how long the job log's completion waits for the
	// step logs before it. The runner gives up on a request after 100 seconds,
	// and a step log that is stuck must not cost the job its whole log.
	barrierTimeout = 90 * time.Second
)

// Config is what [New] needs.
type Config struct {
	// Results is the results host's real base URL, and ResultsTransport
	// reaches it past the guest's own pin of that host. Required.
	Results          *url.URL
	ResultsTransport http.RoundTripper
	// BlobTransport reaches blob storage. Required.
	BlobTransport http.RoundTripper
	// RetryWait is the pause before the first retry; it doubles. Zero is one
	// second.
	RetryWait time.Duration
	// Barrier overrides barrierTimeout when it is not zero.
	Barrier time.Duration
	// Logf writes one line to the guest journal. Nil discards.
	Logf func(format string, args ...any)
}

// Relay answers the runner's log requests. Its zero value is not usable.
type Relay struct {
	config Config
	slots  chan struct{}
	// attemptTimeout is the constant, except in a test.
	attemptTimeout time.Duration

	mu      sync.Mutex
	answer  map[string]any     // GitHub's first signed-URL answer
	logs    map[string]*upload // by the ID in the local URL
	byOwner map[string]*upload // by what the log belongs to
	pending int                // bytes held
	owed    int                // uploads and completions not sent yet
	idle    chan struct{}      // closed when owed is back at zero
}

// upload is one log on its way to GitHub.
type upload struct {
	id       string
	step     string // GitHub's ID of the step, for the journal
	signPath string
	signBody []byte
	header   http.Header // of the signing request, its credential included

	signOnce sync.Once
	signed   *url.URL
	signErr  error
	// signDone is true once signed or signErr is set.
	signDone atomic.Bool

	// sum is the content's checksum, set with written.
	sum [sha256.Size]byte

	// written is nil until the relay has the log's whole content, and never
	// changes after that; Relay.mu guards it. It is closed when blob storage has
	// the log or the relay gave up, which writeErr says.
	written  chan struct{}
	writeErr error
	// completed is true once the runner has sent the log's completion. Relay.mu
	// guards it.
	completed bool
	// forwarded is true once any of the log's content went to blob storage while
	// the runner waited. The relay does not take the log after that: it cannot
	// tell whether blob storage kept what it was sent. Relay.mu guards it.
	forwarded bool
}

// New returns a Relay for one guest.
func New(config Config) (*Relay, error) {
	if config.Results == nil || config.Results.Scheme != "https" || config.ResultsTransport == nil || config.BlobTransport == nil {
		return nil, errors.New("logrelay: an https results URL and both transports are required")
	}
	if config.RetryWait <= 0 {
		config.RetryWait = time.Second
	}
	if config.Barrier <= 0 {
		config.Barrier = barrierTimeout
	}
	if config.Logf == nil {
		config.Logf = func(string, ...any) {}
	}
	return &Relay{
		config: config,
		slots:  make(chan struct{}, parallelUploads),

		attemptTimeout: attemptTimeout,

		logs:    map[string]*upload{},
		byOwner: map[string]*upload{},
	}, nil
}

// Serve answers r when it is one of the runner's step log requests, and reports
// whether it did. github forwards a request unchanged. The completion of the
// job's own log is not answered here, only held back.
func (l *Relay) Serve(w http.ResponseWriter, r *http.Request, github http.Handler) bool {
	if id, ok := strings.CutPrefix(r.URL.Path, localPrefix); ok {
		l.serveBlob(w, r, id)
		return true
	}
	if r.Method != http.MethodPost {
		return false
	}
	switch r.URL.Path {
	case jobDone:
		// The barrier. The runner reports the job's result after this answer.
		ctx, cancel := context.WithTimeout(r.Context(), l.config.Barrier)
		l.Wait(ctx)
		cancel()
		return false
	case signStep, stepDone:
	default:
		return false
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxMessageBytes+1))
	if err != nil {
		http.Error(w, "log request unreadable", http.StatusBadGateway)
		return true
	}
	forward := r.Clone(r.Context())
	forward.Body = io.NopCloser(io.MultiReader(bytes.NewReader(body), r.Body))
	owner, step, ok := ownerOf(body)
	if !ok || len(body) > maxMessageBytes {
		github.ServeHTTP(w, forward)
		return true
	}
	if r.URL.Path == signStep {
		l.serveSign(w, r, forward, body, owner, step, github)
	} else {
		l.serveStepDone(w, r, forward, body, owner, github)
	}
	return true
}

// Wait returns when no upload is owed, or when ctx ends. It logs how many
// requests are still owed then, because the guest may reset before they end.
func (l *Relay) Wait(ctx context.Context) {
	l.mu.Lock()
	idle := l.idle
	l.mu.Unlock()
	if idle == nil {
		return
	}
	select {
	case <-idle:
	case <-ctx.Done():
		l.mu.Lock()
		owed := l.owed
		l.mu.Unlock()
		if owed > 0 {
			l.config.Logf("log relay: stopped waiting for %d step log requests that have not reached GitHub", owed)
		}
	}
}

// owe and paid count what Wait waits for. The caller of owe holds mu.
func (l *Relay) owe() {
	if l.owed == 0 {
		l.idle = make(chan struct{})
	}
	l.owed++
}

func (l *Relay) paid() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.owed--; l.owed == 0 {
		close(l.idle)
	}
}

// ownerOf names the log a message is about. The signing and the completing
// message of one log carry the same backend IDs.
func ownerOf(body []byte) (owner, step string, ok bool) {
	var ids struct {
		Run  string `json:"workflow_run_backend_id"`
		Job  string `json:"workflow_job_run_backend_id"`
		Step string `json:"step_backend_id"`
	}
	if json.Unmarshal(body, &ids) != nil || ids.Run == "" || ids.Job == "" || ids.Step == "" {
		return "", "", false
	}
	return ids.Run + "/" + ids.Job + "/" + ids.Step, ids.Step, true
}

// serveSign gives the runner a URL on this relay instead of a signed one. The
// first answer is GitHub's own and is remembered: every step log gets the same
// fields.
func (l *Relay) serveSign(w http.ResponseWriter, r, forward *http.Request, body []byte, owner, step string, github http.Handler) {
	id := rand.Text()
	header := r.Header.Clone()
	header.Del("Accept-Encoding")
	log := &upload{id: id, step: step, signPath: r.URL.Path, signBody: body, header: header}
	l.mu.Lock()
	answer, earlier := l.answer, l.byOwner[owner]
	// The runner asks for a new URL for each piece of a log. Once one piece was
	// forwarded, GitHub signs the rest: signing inside a blob write would use up
	// that write's own timeout, and a repeated append stores its piece twice.
	known := earlier != nil && (earlier.written != nil || earlier.forwarded)
	full := len(l.logs) >= maxLogs
	if answer != nil && !full && !known {
		if earlier != nil {
			delete(l.logs, earlier.id)
		}
		l.logs[id], l.byOwner[owner] = log, log
	}
	l.mu.Unlock()
	if full || known {
		github.ServeHTTP(w, forward)
		return
	}
	if answer == nil {
		recorder := &recorder{ResponseWriter: w}
		// The answer is read here, so it must come uncompressed.
		forward.Header.Del("Accept-Encoding")
		github.ServeHTTP(recorder, forward)
		l.learn(recorder)
		return
	}
	local := make(map[string]any, len(answer))
	for key, value := range answer {
		local[key] = value
	}
	// The runner splits the query off as the URL's signature and requires one.
	local["logs_url"] = "https://" + r.Host + localPrefix + id + "?sig=local"
	writeJSON(w, local)
}

func (l *Relay) learn(answer *recorder) {
	if answer.code != http.StatusOK || answer.Header().Get("Content-Encoding") != "" {
		return
	}
	var fields map[string]any
	if json.Unmarshal(answer.body.Bytes(), &fields) != nil || fields["blob_storage_type"] != azureStorage {
		return
	}
	if signed, _ := fields["logs_url"].(string); signed == "" {
		return
	}
	l.mu.Lock()
	l.answer = fields
	l.mu.Unlock()
}

// serveBlob takes the runner's write to a URL serveSign gave it.
func (l *Relay) serveBlob(w http.ResponseWriter, r *http.Request, id string) {
	l.mu.Lock()
	log := l.logs[id]
	l.mu.Unlock()
	if log == nil {
		http.NotFound(w, r)
		return
	}
	whole := r.Method == http.MethodPut && r.URL.Query().Get("comp") == "" &&
		r.Header.Get("X-Ms-Blob-Type") == "BlockBlob" && r.ContentLength >= 0 && r.ContentLength <= maxLogBytes
	size := int(r.ContentLength)
	held, forward := l.admit(log, whole, size)
	if held {
		// A repeated write needs no memory: only its checksum matters.
		sum := sha256.New()
		if _, err := io.CopyN(sum, r.Body, r.ContentLength); err != nil {
			http.Error(w, "log unreadable", http.StatusBadRequest)
			return
		}
		_, same := l.take(log, [sha256.Size]byte(sum.Sum(nil)))
		answerWrite(w, r, id, same)
		return
	}
	if forward {
		l.forwardBlob(w, r, log)
		return
	}
	content := make([]byte, size)
	if _, err := io.ReadFull(r.Body, content); err != nil {
		// The runner sends the log again, and the relay has not taken it.
		l.release(size)
		http.Error(w, "log unreadable", http.StatusBadRequest)
		return
	}
	first, same := l.take(log, sha256.Sum256(content))
	if !first {
		l.release(size)
	}
	if first {
		header, query := r.Header.Clone(), r.URL.Query()
		go func() {
			l.slots <- struct{}{}
			defer func() { <-l.slots }()
			l.settle(log, size, l.store(log, header, query, content))
		}()
	}
	answerWrite(w, r, id, same)
}

// answerWrite answers a whole write as Azure would: stored, or a conflict when
// the log already has other content.
func answerWrite(w http.ResponseWriter, r *http.Request, id string, same bool) {
	if !same {
		w.Header().Set("X-Ms-Error-Code", blobExists)
		w.WriteHeader(http.StatusConflict)
		return
	}
	// What Azure's client reads from a finished upload.
	now := time.Now().UTC().Format(http.TimeFormat)
	w.Header().Set("ETag", `"`+id+`"`)
	w.Header().Set("Last-Modified", now)
	w.Header().Set("X-Ms-Request-Id", id)
	w.Header().Set("X-Ms-Version", r.Header.Get("X-Ms-Version"))
	w.Header().Set("X-Ms-Request-Server-Encrypted", "true")
	w.WriteHeader(http.StatusCreated)
}

// admit decides what becomes of a write. held: the relay has the log's content
// already. forward: the write goes to blob storage while the runner waits, and
// so does every later one. Neither: size bytes are set aside to take the log.
// One lock covers the decision, because a repeated write can overlap the first.
func (l *Relay) admit(log *upload, whole bool, size int) (held, forward bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if whole && log.written != nil {
		return true, false
	}
	if !whole || log.forwarded || l.pending+size > maxPendingBytes {
		log.forwarded = true
		return false, true
	}
	l.pending += size
	return false, false
}

func (l *Relay) release(size int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.pending -= size
}

// take makes the relay responsible for a log's content, once. same reports
// whether the log's content has this checksum: the runner repeats a write whose
// answer it did not get. A log that a newer signing request replaced is not
// taken, because its completion would not wait for it. Nor is one that another
// write of it forwarded while this write was being read.
func (l *Relay) take(log *upload, sum [sha256.Size]byte) (first, same bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if log.written != nil {
		return false, log.sum == sum
	}
	if l.logs[log.id] != log || log.forwarded {
		return false, false
	}
	log.written, log.sum = make(chan struct{}), sum
	l.owe()
	return true, true
}

// forget drops a log whose completion the relay has dealt with.
func (l *Relay) forget(owner string, log *upload) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.logs, log.id)
	if l.byOwner[owner] == log {
		delete(l.byOwner, owner)
	}
}

func (l *Relay) settle(log *upload, size int, err error) {
	if err != nil {
		l.config.Logf("log relay: the log of step %s did not reach GitHub: %v", log.step, err)
	}
	l.release(size)
	log.writeErr = err
	close(log.written)
	l.paid()
}

// serveStepDone answers a step log's completing message and sends the real one
// when the log is stored. A log the relay did not take is completed by GitHub.
func (l *Relay) serveStepDone(w http.ResponseWriter, r, forward *http.Request, body []byte, owner string, github http.Handler) {
	l.mu.Lock()
	log := l.byOwner[owner]
	taken := log != nil && log.written != nil
	repeated := taken && log.completed
	if taken && !repeated {
		log.completed = true
		l.owe()
	}
	l.mu.Unlock()
	if !taken {
		github.ServeHTTP(w, forward)
		if log != nil {
			l.forget(owner, log)
		}
		return
	}
	if repeated {
		writeJSON(w, map[string]any{"ok": true})
		return
	}
	header, path := r.Header.Clone(), r.URL.Path
	header.Del("Accept-Encoding")
	go func() {
		defer l.paid()
		<-log.written
		if log.writeErr != nil {
			// The log stays known, so a repeated completion does not reach GitHub
			// without its blob.
			return
		}
		defer l.forget(owner, log)
		l.slots <- struct{}{}
		defer func() { <-l.slots }()
		err := l.retry(func(ctx context.Context, _ bool) (bool, error) {
			answer, again, err := l.call(ctx, path, header, body)
			if err != nil {
				return again, err
			}
			var result struct {
				OK bool `json:"ok"`
			}
			if json.Unmarshal(answer, &result) != nil || !result.OK {
				return false, fmt.Errorf("%s did not answer ok", path)
			}
			return false, nil
		})
		if err != nil {
			l.config.Logf("log relay: GitHub did not take the completion of step %s's log: %v", log.step, err)
		}
	}()
	writeJSON(w, map[string]any{"ok": true})
}

// sign asks GitHub for the log's real URL, once.
func (l *Relay) sign(log *upload) (*url.URL, error) {
	log.signOnce.Do(func() {
		log.signErr = l.retry(func(ctx context.Context, _ bool) (bool, error) {
			answer, again, err := l.call(ctx, log.signPath, log.header, log.signBody)
			if err != nil {
				return again, err
			}
			var fields struct {
				URL     string `json:"logs_url"`
				Storage string `json:"blob_storage_type"`
			}
			if json.Unmarshal(answer, &fields) != nil || fields.Storage != azureStorage {
				return false, errors.New("the answer is not a signed Azure URL")
			}
			signed, err := url.Parse(fields.URL)
			if err != nil || signed.Scheme != "https" || signed.Host == "" {
				// The URL is a credential, so the error does not repeat it.
				return false, errors.New("the signed URL is not an absolute https URL")
			}
			log.signed = signed
			return false, nil
		})
		log.signDone.Store(true)
	})
	return log.signed, log.signErr
}

// call sends one results API message.
func (l *Relay) call(ctx context.Context, path string, header http.Header, body []byte) (answer []byte, again bool, err error) {
	target := *l.config.Results
	target.Path = path
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, target.String(), bytes.NewReader(body))
	if err != nil {
		return nil, false, err
	}
	request.Header = header.Clone()
	response, err := l.config.ResultsTransport.RoundTrip(request)
	if err != nil {
		return nil, true, err
	}
	defer response.Body.Close() //nolint:errcheck // the status is the answer
	answer, err = io.ReadAll(io.LimitReader(response.Body, maxMessageBytes))
	if response.StatusCode != http.StatusOK {
		return nil, retryable(response.StatusCode), fmt.Errorf("%s answered %d", path, response.StatusCode)
	}
	return answer, true, err
}

// store signs a whole log and writes it to blob storage.
func (l *Relay) store(log *upload, header http.Header, query url.Values, content []byte) error {
	signed, err := l.sign(log)
	if err != nil {
		return fmt.Errorf("sign: %w", err)
	}
	return l.retry(func(ctx context.Context, again bool) (bool, error) {
		return l.put(ctx, signed, header, query, content, again)
	})
}

// put writes a whole log to blob storage once, with the runner's own headers.
func (l *Relay) put(ctx context.Context, signed *url.URL, header http.Header, query url.Values, content []byte, again bool) (bool, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPut, blobURL(signed, query), bytes.NewReader(content))
	if err != nil {
		return false, errors.New("build the blob request")
	}
	request.Header = header.Clone()
	response, err := l.config.BlobTransport.RoundTrip(request)
	if err != nil {
		return true, errors.New("blob storage did not answer")
	}
	defer response.Body.Close() //nolint:errcheck // the status is the answer
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, maxMessageBytes))
	switch {
	case response.StatusCode == http.StatusCreated:
		return false, nil
	case again && response.StatusCode == http.StatusConflict && response.Header.Get("X-Ms-Error-Code") == blobExists:
		// The runner writes with "If-None-Match: *" to a URL signed for this log
		// alone, and a blob write is all or nothing. So the blob is the one an
		// earlier attempt stored before its answer was lost.
		return false, nil
	}
	return retryable(response.StatusCode), fmt.Errorf("blob storage answered %d", response.StatusCode)
}

// forwardBlob sends a blob request the relay does not take to the log's real
// URL while the runner waits.
func (l *Relay) forwardBlob(w http.ResponseWriter, r *http.Request, log *upload) {
	waited := !log.signDone.Load()
	signed, err := l.sign(log)
	if err != nil {
		http.Error(w, "no signed URL", http.StatusBadGateway)
		return
	}
	if waited && r.URL.Query().Get("comp") == appendBlock {
		// The signing used up part of this request's timeout. An append that
		// times out after blob storage took it is repeated, and stored twice. So
		// the runner's client is told to send this one again, which then has all
		// of its time. It can happen once per log: GitHub signs the later pieces.
		_, _ = io.Copy(io.Discard, r.Body)
		http.Error(w, "the signed URL is ready now", http.StatusServiceUnavailable)
		return
	}
	request, err := http.NewRequestWithContext(r.Context(), r.Method, blobURL(signed, r.URL.Query()), r.Body)
	if err != nil {
		http.Error(w, "blob request", http.StatusBadGateway)
		return
	}
	request.Header, request.ContentLength = r.Header.Clone(), r.ContentLength
	if r.ContentLength == 0 {
		request.Body = http.NoBody
	}
	response, err := l.config.BlobTransport.RoundTrip(request)
	if err != nil {
		http.Error(w, "blob storage did not answer", http.StatusBadGateway)
		return
	}
	defer response.Body.Close() //nolint:errcheck // the copy below reports nothing either
	for key, values := range response.Header {
		w.Header()[key] = values
	}
	w.WriteHeader(response.StatusCode)
	_, _ = io.Copy(w, response.Body)
}

// blobURL is the signed URL with the operation the runner asked for, which
// Azure's client puts in the query beside the signature.
func blobURL(signed *url.URL, operation url.Values) string {
	target := *signed
	for key, values := range operation {
		if key == "sig" {
			continue
		}
		for _, value := range values {
			target.RawQuery += "&" + url.QueryEscape(key) + "=" + url.QueryEscape(value)
		}
	}
	return target.String()
}

// retry runs attempt until it succeeds, says another try is useless, or has
// been tried often enough. again is true from the second try on.
func (l *Relay) retry(attempt func(ctx context.Context, again bool) (retry bool, err error)) error {
	wait := l.config.RetryWait
	for try := 1; ; try++ {
		ctx, cancel := context.WithTimeout(context.Background(), l.attemptTimeout)
		retry, err := attempt(ctx, try > 1)
		cancel()
		if err == nil || !retry || try == attempts {
			return err
		}
		time.Sleep(wait)
		wait *= 2
	}
}

func retryable(status int) bool {
	return status >= 500 || status == http.StatusTooManyRequests || status == http.StatusRequestTimeout
}

func writeJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}

// recorder passes an answer through and keeps a copy of it.
type recorder struct {
	http.ResponseWriter
	code int
	body bytes.Buffer
}

func (r *recorder) WriteHeader(code int) {
	r.code = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *recorder) Write(data []byte) (int, error) {
	if r.code == 0 {
		r.code = http.StatusOK
	}
	if r.body.Len()+len(data) <= maxMessageBytes {
		r.body.Write(data)
	}
	return r.ResponseWriter.Write(data)
}
