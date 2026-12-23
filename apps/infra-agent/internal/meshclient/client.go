// Package meshclient drives one erainfra-mesh endpoint over its local NDJSON v1 API.
// It knows nothing of Convex. No request, key or relay token is logged or passed to a shell.
package meshclient

import (
	"bufio"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const MaxMessage = 4 * 1024 * 1024
const Timeout = 10 * time.Second

var ErrUnsupported = errors.New("secure mesh unsupported on this Node: install the verified erainfra-mesh sidecar (/install --role node --credential-file <path>)")

type Peer struct {
	ID          string   `json:"id"`
	RelayURLs   []string `json:"relay_urls"`
	DirectAddrs []string `json:"direct_addrs"`
}
type Relays struct {
	List       []Relay `json:"relays"`
	AuthToken  string  `json:"auth_token,omitempty"`
	N0Fallback bool    `json:"n0_fallback"`
}
type Exposure struct {
	Name           string   `json:"name"`
	Target         string   `json:"target"`
	AllowedPeers   []string `json:"allowed_peers"`
	MaxConnections *uint32  `json:"max_connections,omitempty"`
}
type Link struct {
	Name           string  `json:"name"`
	Peer           string  `json:"peer"`
	Service        string  `json:"service"`
	Listen         string  `json:"listen"`
	MaxConnections *uint32 `json:"max_connections,omitempty"`
}
type ExposureStatus struct {
	Exposure
	BytesSent     uint64 `json:"bytes_sent"`
	BytesReceived uint64 `json:"bytes_received"`
	Active        uint64 `json:"connections_active"`
	Refused       uint64 `json:"connections_refused"`
}
type LinkStatus struct {
	Link
	Bound   string `json:"bound"`
	Active  uint64 `json:"connections_active"`
	Refused uint64 `json:"connections_refused"`
}
type Status struct {
	EndpointID string           `json:"endpoint_id"`
	Addr       Peer             `json:"addr"`
	Exposures  []ExposureStatus `json:"exposures"`
	Links      []LinkStatus     `json:"links"`
	Relay      json.RawMessage  `json:"relay"`
}
type Signature struct {
	EndpointID string `json:"endpoint_id"`
	Signature  string `json:"signature"`
}

// ReconcileRequest replaces any supplied sections atomically in one daemon call,
// persisting state at most once. Nil pointers omit a section; non-nil empty
// slices clear that section.
type ReconcileRequest struct {
	Relays    *Relays     `json:"relays,omitempty"`
	Fleet     *[]Peer     `json:"fleet,omitempty"`
	Exposures *[]Exposure `json:"exposures,omitempty"`
	Links     *[]Link     `json:"links,omitempty"`
}

// ReconcileResult reports what a batch reconcile call changed.
type ReconcileResult struct {
	Changed          bool              `json:"changed"`
	RelaysChanged    bool              `json:"relays_changed"`
	FleetChanged     bool              `json:"fleet_changed"`
	ExposuresChanged int               `json:"exposures_changed"`
	LinksChanged     int               `json:"links_changed"`
	Links            map[string]string `json:"links"`
}

type rpcError struct {
	op        string
	code      string
	unknownOp bool
}

func (e *rpcError) Error() string {
	// Do not surface arbitrary response text: it can contain a token echoed by a relay.
	switch e.code {
	case "bad_request", "unsupported_version", "invalid_target", "listen_failed", "endpoint_failed", "shutting_down":
		return fmt.Sprintf("mesh %s refused (%s)", e.op, e.code)
	default:
		return fmt.Sprintf("mesh %s refused", e.op)
	}
}

func isUnknownOp(err error) bool {
	var re *rpcError
	return errors.As(err, &re) && re.unknownOp
}

func isUnknownOpReply(op, code, msg string) bool {
	switch code {
	case "unknown_op", "unsupported_op", "unsupported_operation":
		return true
	case "bad_request":
		// Older erainfra-mesh daemons deserialize Request via serde's tagged enum and report
		// `unknown variant \`<op>\`, expected one of ...` under bad_request. Never expose msg.
		lower := strings.ToLower(msg)
		return strings.Contains(lower, "unknown variant `"+strings.ToLower(op)+"`") ||
			strings.Contains(lower, "unknown op") ||
			strings.Contains(lower, "unsupported op") ||
			strings.Contains(lower, "unknown operation")
	default:
		return false
	}
}

type pooledConn struct {
	conn net.Conn
	lr   *io.LimitedReader
	br   *bufio.Reader
}

type rpcHeader struct {
	V  int    `json:"v"`
	ID uint64 `json:"id"`
	Op string `json:"op"`
}

func (h *rpcHeader) setHeader(v int, id uint64, op string) {
	h.V, h.ID, h.Op = v, id, op
}

type rpcRequest interface {
	setHeader(v int, id uint64, op string)
}

type Client struct {
	Socket string
	// Dial is injectable for local protocol tests. Production uses a Unix socket or Windows pipe.
	Dial  func(context.Context, string) (net.Conn, error)
	next  atomic.Uint64
	slots chan struct{}

	poolMu sync.Mutex
	idle   []*pooledConn
	closed bool
}

func New(socket string) *Client {
	return &Client{Socket: socket, Dial: dialLocal, slots: make(chan struct{}, 8)}
}

// Close closes any idle persistent control connections held by Client.
func (c *Client) Close() error {
	if c == nil {
		return nil
	}
	c.poolMu.Lock()
	c.closed = true
	idle := c.idle
	c.idle = nil
	c.poolMu.Unlock()
	var firstErr error
	for _, pc := range idle {
		if err := pc.conn.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (c *Client) popConn() *pooledConn {
	c.poolMu.Lock()
	defer c.poolMu.Unlock()
	if n := len(c.idle); n > 0 {
		pc := c.idle[n-1]
		c.idle[n-1] = nil
		c.idle = c.idle[:n-1]
		return pc
	}
	return nil
}

func (c *Client) drainIdle() {
	c.poolMu.Lock()
	idle := c.idle
	c.idle = nil
	c.poolMu.Unlock()
	for _, pc := range idle {
		_ = pc.conn.Close()
	}
}

func (c *Client) dialConn(ctx context.Context) (*pooledConn, error) {
	conn, err := c.Dial(ctx, c.Socket)
	if err != nil {
		return nil, fmt.Errorf("mesh socket unavailable: %w", err)
	}
	lr := &io.LimitedReader{R: conn, N: MaxMessage + 1}
	return &pooledConn{conn: conn, lr: lr, br: bufio.NewReaderSize(lr, 4096)}, nil
}

func (c *Client) putConn(pc *pooledConn) {
	c.poolMu.Lock()
	if c.closed || len(c.idle) >= 8 {
		c.poolMu.Unlock()
		_ = pc.conn.Close()
		return
	}
	c.idle = append(c.idle, pc)
	c.poolMu.Unlock()
}

func (c *Client) call(ctx context.Context, op string, req rpcRequest, out any) error {
	if c == nil || c.Socket == "" {
		return ErrUnsupported
	}
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	if c.slots != nil {
		select {
		case c.slots <- struct{}{}:
			defer func() { <-c.slots }()
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	id := c.next.Add(1)
	req.setHeader(1, id, op)
	raw, err := json.Marshal(req)
	if err != nil {
		return errors.New("cannot encode mesh request")
	}
	if len(raw)+1 > MaxMessage {
		return errors.New("mesh request exceeds 4 MiB")
	}
	raw = append(raw, '\n')

	var line []byte
	for attempt := 0; attempt < 2; attempt++ {
		var pc *pooledConn
		reused := false
		if attempt == 0 {
			if pc = c.popConn(); pc != nil {
				reused = true
			}
		}
		if pc == nil {
			var dialErr error
			pc, dialErr = c.dialConn(ctx)
			if dialErr != nil {
				return dialErr
			}
		}
		deadline, _ := ctx.Deadline()
		if err := pc.conn.SetDeadline(deadline); err != nil {
			_ = pc.conn.Close()
			if reused && ctx.Err() == nil {
				c.drainIdle()
				continue
			}
			return fmt.Errorf("mesh deadline: %w", err)
		}
		stop := context.AfterFunc(ctx, func() { _ = pc.conn.Close() })
		buf := raw
		var writeErr error
		for len(buf) > 0 {
			n, e := pc.conn.Write(buf)
			if e != nil {
				writeErr = e
				break
			}
			if n == 0 {
				writeErr = io.ErrShortWrite
				break
			}
			buf = buf[n:]
		}
		if writeErr != nil {
			stop()
			_ = pc.conn.Close()
			if reused && ctx.Err() == nil {
				c.drainIdle()
				continue
			}
			if errors.Is(writeErr, io.ErrShortWrite) {
				return writeErr
			}
			return fmt.Errorf("mesh request write: %w", writeErr)
		}
		pc.lr.N = MaxMessage + 1
		var readErr error
		line, readErr = pc.br.ReadBytes('\n')
		stopped := stop()
		if len(line) > MaxMessage {
			_ = pc.conn.Close()
			return errors.New("mesh response exceeds 4 MiB")
		}
		if readErr != nil {
			_ = pc.conn.Close()
			if reused && len(line) == 0 && ctx.Err() == nil {
				c.drainIdle()
				continue
			}
			return fmt.Errorf("mesh response read: %w", readErr)
		}
		if stopped && pc.br.Buffered() == 0 && pc.conn.SetDeadline(time.Time{}) == nil {
			c.putConn(pc)
		} else {
			_ = pc.conn.Close()
		}
		break
	}
	var reply struct {
		V      int             `json:"v"`
		ID     uint64          `json:"id"`
		OK     bool            `json:"ok"`
		Result json.RawMessage `json:"result"`
		Error  struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(line, &reply) != nil || reply.V != 1 || reply.ID != id {
		return errors.New("invalid mesh v1 response")
	}
	if !reply.OK {
		return &rpcError{
			op:        op,
			code:      reply.Error.Code,
			unknownOp: isUnknownOpReply(op, reply.Error.Code, reply.Error.Message),
		}
	}
	if out != nil && json.Unmarshal(reply.Result, out) != nil {
		return errors.New("invalid mesh result")
	}
	return nil
}
func ValidID(id string) bool { b, err := hex.DecodeString(id); return err == nil && len(b) == 32 }
func (c *Client) Status(ctx context.Context) (Status, error) {
	var s Status
	err := c.call(ctx, "status", &struct{ rpcHeader }{}, &s)
	if err == nil && (!ValidID(s.EndpointID) || s.Addr.ID != s.EndpointID) {
		err = errors.New("invalid mesh endpoint identity")
	}
	return s, err
}
func (c *Client) SetFleet(ctx context.Context, peers []Peer) error {
	if peers == nil {
		peers = []Peer{}
	}
	for i := range peers {
		if peers[i].RelayURLs == nil {
			peers[i].RelayURLs = []string{}
		}
		if peers[i].DirectAddrs == nil {
			peers[i].DirectAddrs = []string{}
		}
	}
	return c.call(ctx, "set_fleet", &struct {
		rpcHeader
		Peers []Peer `json:"peers"`
	}{Peers: peers}, nil)
}
func (c *Client) setRelays(ctx context.Context, r Relays) (bool, error) {
	if r.List == nil {
		r.List = []Relay{}
	}
	var result struct {
		Changed *bool `json:"changed"`
	}
	err := c.call(ctx, "set_relays", &struct {
		rpcHeader
		Relays
	}{Relays: r}, &result)
	if err != nil {
		return false, err
	}
	if result.Changed == nil {
		return true, nil
	}
	return *result.Changed, nil
}
func (c *Client) SetRelays(ctx context.Context, r Relays) error {
	_, err := c.setRelays(ctx, r)
	return err
}
func (c *Client) Expose(ctx context.Context, e Exposure) error {
	if e.AllowedPeers == nil {
		e.AllowedPeers = []string{}
	}
	return c.call(ctx, "expose", &struct {
		rpcHeader
		Exposure
	}{Exposure: e}, nil)
}
func (c *Client) Unexpose(ctx context.Context, name string) error {
	return c.call(ctx, "unexpose", &struct {
		rpcHeader
		Name string `json:"name"`
	}{Name: name}, nil)
}
func (c *Client) Link(ctx context.Context, l Link) (string, error) {
	var result struct {
		Listen string `json:"listen"`
	}
	err := c.call(ctx, "link", &struct {
		rpcHeader
		Link
	}{Link: l}, &result)
	return result.Listen, err
}
func (c *Client) Unlink(ctx context.Context, name string) error {
	return c.call(ctx, "unlink", &struct {
		rpcHeader
		Name string `json:"name"`
	}{Name: name}, nil)
}
func (c *Client) Reconcile(ctx context.Context, req ReconcileRequest) (ReconcileResult, error) {
	var wire ReconcileRequest
	if req.Relays != nil {
		r := *req.Relays
		if r.List == nil {
			r.List = []Relay{}
		} else {
			r.List = slices.Clone(r.List)
		}
		wire.Relays = &r
	}
	if req.Fleet != nil {
		peers := make([]Peer, len(*req.Fleet))
		for i, p := range *req.Fleet {
			if p.RelayURLs == nil {
				p.RelayURLs = []string{}
			} else {
				p.RelayURLs = slices.Clone(p.RelayURLs)
			}
			if p.DirectAddrs == nil {
				p.DirectAddrs = []string{}
			} else {
				p.DirectAddrs = slices.Clone(p.DirectAddrs)
			}
			peers[i] = p
		}
		wire.Fleet = &peers
	}
	if req.Exposures != nil {
		exps := make([]Exposure, len(*req.Exposures))
		for i, e := range *req.Exposures {
			if e.AllowedPeers == nil {
				e.AllowedPeers = []string{}
			} else {
				e.AllowedPeers = slices.Clone(e.AllowedPeers)
			}
			exps[i] = e
		}
		wire.Exposures = &exps
	}
	if req.Links != nil {
		links := make([]Link, len(*req.Links))
		copy(links, *req.Links)
		wire.Links = &links
	}
	var res ReconcileResult
	err := c.call(ctx, "reconcile", &struct {
		rpcHeader
		ReconcileRequest
	}{ReconcileRequest: wire}, &res)
	return res, err
}
func (c *Client) SignChallenge(ctx context.Context, message string) (Signature, error) {
	var s Signature
	if len(message) > 4096 || len(message) < len("erainfra/node-endpoint/v1\n") || message[:len("erainfra/node-endpoint/v1\n")] != "erainfra/node-endpoint/v1\n" {
		return s, errors.New("invalid Node endpoint challenge domain or size")
	}
	err := c.call(ctx, "sign_challenge", &struct {
		rpcHeader
		Message string `json:"message"`
	}{Message: message}, &s)
	return s, err
}
