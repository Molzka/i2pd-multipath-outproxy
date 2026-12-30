package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/yamux"
)

type Client struct {
	upstreams []string
	pickMu    sync.Mutex // protects the active prefix, picker and scaling decisions
	slots     []*slot
	nextPick  int
	probes    int
	scale     *scaler

	up, down atomic.Int64
	sessions atomic.Int64
}

type slot struct {
	c        *Client
	upstream string
	ctx      context.Context
	cancel   context.CancelFunc
	metrics  slotMetrics // protected by c.pickMu

	mu          sync.Mutex
	sess        *yamux.Session
	connecting  chan struct{}
	backoff     time.Duration
	nextTry     time.Time
	lastErr     string
	lastErrKind string

	ready   atomic.Bool
	rttMs   atomic.Int64
	bytes   atomic.Int64
	pending atomic.Int64
}

func NewClient(upstream string, sessions int) *Client {
	c := &Client{upstreams: strings.Split(upstream, ",")}
	for i := 0; i < max(1, sessions); i++ {
		c.addSlot()
	}
	return c
}

func (c *Client) addSlot() *slot {
	ctx, cancel := context.WithCancel(context.Background())
	s := &slot{c: c, upstream: c.upstreams[len(c.slots)%len(c.upstreams)], ctx: ctx, cancel: cancel}
	c.slots = append(c.slots, s)
	return s
}

// A retired slot is never reused. Late dials and old ACKs cannot affect its
// replacement. Closing a transport may block, so do it outside the picker.
func (s *slot) retire() {
	s.cancel()
	s.mu.Lock()
	sess := s.sess
	s.sess = nil
	s.mu.Unlock()
	if sess != nil {
		go sess.Close()
	}
}

var errNoSession = errors.New("outproxy session is not available yet")

func (s *slot) session(ctx context.Context) (*yamux.Session, error) {
	s.mu.Lock()
	if s.ctx.Err() != nil {
		s.mu.Unlock()
		return nil, errNoSession
	}
	if s.sess != nil && !s.sess.IsClosed() {
		sess := s.sess
		s.mu.Unlock()
		return sess, nil
	}
	ch := s.connecting
	if ch == nil {
		ch = make(chan struct{})
		s.connecting = ch
		go s.connect(ch, time.Until(s.nextTry))
	}
	s.mu.Unlock()

	select {
	case <-ch:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sess == nil || s.sess.IsClosed() {
		if s.lastErr != "" {
			return nil, fmt.Errorf("%w: %s", errNoSession, s.lastErr)
		}
		return nil, errNoSession
	}
	return s.sess, nil
}

func (s *slot) connect(done chan struct{}, wait time.Duration) {
	defer close(done)
	if wait > 0 {
		select {
		case <-time.After(wait):
		case <-s.ctx.Done():
			return
		}
	}
	var sess *yamux.Session
	dialer := net.Dialer{Timeout: 5 * time.Second}
	conn, err := dialer.DialContext(s.ctx, "tcp", s.upstream)
	if err == nil {
		lowLatency(conn)
		if _, err = io.WriteString(conn, preamble); err == nil {
			sess, err = yamux.Client(conn, yamuxConfig())
		}
		if err != nil {
			conn.Close()
		}
	}

	s.mu.Lock()
	if s.ctx.Err() != nil {
		s.mu.Unlock()
		if sess != nil {
			sess.Close()
		}
		return
	}
	if err != nil {
		s.lastErr = "local tunnel: " + err.Error()
		s.lastErrKind = "local_tunnel"
		if s.backoff == 0 {
			s.backoff = 500 * time.Millisecond
		} else if s.backoff < 10*time.Second {
			s.backoff *= 2
		}
		s.nextTry = time.Now().Add(s.backoff)
	} else {
		s.sess = sess
		s.ready.Store(false)
		s.rttMs.Store(0)
		s.lastErr, s.lastErrKind = "", ""
		s.c.sessions.Add(1)
		s.nextTry = time.Now().Add(2 * time.Second)
	}
	s.connecting = nil
	s.mu.Unlock()

	if sess != nil {
		go func() {
			<-sess.CloseChan()
			s.mu.Lock()
			if s.sess == sess {
				s.ready.Store(false)
				if s.lastErrKind == "" {
					s.lastErr, s.lastErrKind = "outproxy session closed", "outproxy_unavailable"
				}
			}
			s.mu.Unlock()
		}()
	}
}

func (c *Client) pick() *slot {
	c.pickMu.Lock()
	defer c.pickMu.Unlock()
	// Reserve an opening before waiting for the network. Otherwise a burst of
	// requests all sees the same idle slot until its first handshake finishes.
	var best *slot
	bestIndex, bestRank := 0, -1
	var bestCost int64
	now := time.Now()
	for offset := range c.slots {
		i := (c.nextPick + offset) % len(c.slots)
		s := c.slots[i]
		rank, cost := s.cost(now)
		if c.scale != nil && c.scale.drain && i == len(c.slots)-1 {
			// Prefer any other ready path while the unsuccessful trial drains.
			cost = 1 << 60
		}
		if best == nil || rank > bestRank || (rank == bestRank && cost < bestCost) {
			best, bestIndex, bestRank, bestCost = s, i, rank, cost
		}
	}
	best.pending.Add(1)
	best.metrics.lastPick = now
	c.nextPick = (bestIndex + 1) % len(c.slots)
	return best
}

func (c *Client) open(ctx context.Context, cmd byte, a Addr) (*yamux.Stream, *slot, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		sl := c.pick()
		s, err := sl.session(ctx)
		if err != nil {
			sl.pending.Add(-1)
			return nil, nil, err
		}
		st, err := s.OpenStreamContext(ctx)
		if err != nil {
			sl.pending.Add(-1)
			lastErr = err
			if ctx.Err() != nil {
				return nil, nil, ctx.Err()
			}
			if errors.Is(err, yamux.ErrRemoteGoAway) || errors.Is(err, yamux.ErrStreamsExhausted) {
				// These sessions can no longer admit streams. Cancellation of
				// an individual opening, in contrast, must leave siblings alive.
				s.Close()
			}
			continue
		}
		deadline, _ := ctx.Deadline()
		st.SetDeadline(deadline)
		stop := context.AfterFunc(ctx, func() { st.Abort() })
		err = writeRequest(st, cmd, a)
		if err == nil {
			var status [1]byte
			_, err = io.ReadFull(st, status[:])
			if err == nil && status[0] != statusOK {
				err = statusError(status[0])
			}
		}
		stop()
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		if err != nil {
			st.Abort()
			sl.pending.Add(-1)
			return nil, nil, err
		}
		st.SetDeadline(time.Time{})
		sl.pending.Add(-1)
		return st, sl, nil
	}
	return nil, nil, lastErr
}

func (c *Client) DialTCP(ctx context.Context, a Addr) (net.Conn, error) {
	st, sl, err := c.open(ctx, cmdTCP, a)
	if err != nil {
		return nil, err
	}
	return &tcpConn{Stream: st, s: sl}, nil
}

func (c *Client) DialUDP(ctx context.Context, a Addr, dst net.Addr) (*udpConn, error) {
	st, sl, err := c.open(ctx, cmdUDP, a)
	if err != nil {
		return nil, err
	}
	return &udpConn{st: st, s: sl, dst: dst}, nil
}

func (s *slot) count(up, down int) {
	s.bytes.Add(int64(up + down))
	s.c.up.Add(int64(up))
	s.c.down.Add(int64(down))
}

func (c *Client) Run(ctx context.Context) {
	for _, s := range c.slots {
		go s.run()
	}
	t := time.NewTicker(time.Second)
	defer t.Stop()
	var idle idleReleaser
	last := time.Now()
	for {
		select {
		case <-ctx.Done():
			for _, s := range c.slots {
				s.retire()
			}
			return
		case now := <-t.C:
			c.sample(now, now.Sub(last))
			last = now
			idle.tick(c.up.Load() + c.down.Load())
		}
	}
}

type idleReleaser struct {
	last  int64
	quiet int
	busy  bool
}

const (
	idleReleaseAfter = 10
	idleRate         = 32 << 10
	busyRate         = 256 << 10
)

func (r *idleReleaser) tick(total int64) {
	rate := total - r.last
	r.last = total
	switch {
	case rate >= busyRate:
		r.busy, r.quiet = true, 0
	case rate > idleRate:
		r.quiet = 0
	case r.busy:
		if r.quiet++; r.quiet >= idleReleaseAfter {
			debug.FreeOSMemory()
			r.busy = false
		}
	}
}

func (s *slot) run() {
	t := time.NewTimer(0)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
		}
		next := 15 * time.Second
		sctx, cancel := context.WithTimeout(s.ctx, 20*time.Second)
		sess, err := s.session(sctx)
		cancel()
		if err == nil {
			var rtt time.Duration
			rtt, err = sess.Ping()
			s.mu.Lock()
			// An old session's delayed ACK/error must not mark its replacement.
			if s.sess == sess {
				if err == nil && !sess.IsClosed() {
					s.rttMs.Store(rtt.Milliseconds())
					s.ready.Store(true)
					s.backoff, s.lastErr, s.lastErrKind = 0, "", ""
				} else {
					s.ready.Store(false)
					s.lastErrKind = "outproxy_unavailable"
					if errors.Is(err, yamux.ErrTimeout) || errors.Is(err, yamux.ErrConnectionWriteTimeout) {
						s.lastErrKind = "outproxy_timeout"
					}
					if err != nil {
						s.lastErr = fmt.Sprintf("outproxy did not answer: %v", err)
					} else {
						s.lastErr = "outproxy session closed"
					}
				}
			}
			s.mu.Unlock()
		}
		if err != nil {
			next = 2 * time.Second
		}
		t.Reset(next)
	}
}

type Status struct {
	State     string `json:"state"`
	RttMs     int64  `json:"rtt_ms"`
	Up        int64  `json:"up"`
	Down      int64  `json:"down"`
	Streams   int    `json:"streams"`
	Sessions  int64  `json:"sessions"`
	Ready     int    `json:"ready_sessions"`
	Total     int    `json:"total_sessions"`
	Groups    int    `json:"active_groups"`
	Error     string `json:"error,omitempty"`
	ErrorKind string `json:"error_kind,omitempty"`
}

func (c *Client) Status() Status {
	c.pickMu.Lock()
	slots := slices.Clone(c.slots)
	c.pickMu.Unlock()
	st := Status{Up: c.up.Load(), Down: c.down.Load(), State: "connecting", Total: len(slots),
		Groups: min(len(slots), len(c.upstreams)), Sessions: c.sessions.Load()}
	anyLive := false
	allLocal, timedOut, unavailable := true, false, false
	for _, s := range slots {
		s.mu.Lock()
		live := s.sess != nil && !s.sess.IsClosed()
		if live {
			anyLive = true
			st.Streams += s.sess.NumStreams()
		}
		if st.Error == "" {
			st.Error = s.lastErr
		}
		allLocal = allLocal && s.lastErrKind == "local_tunnel"
		timedOut = timedOut || s.lastErrKind == "outproxy_timeout"
		unavailable = unavailable || s.lastErrKind == "outproxy_unavailable"
		if live && s.ready.Load() {
			if rtt := s.rttMs.Load(); st.Ready == 0 || rtt < st.RttMs {
				st.RttMs = rtt
			}
			st.Ready++
		}
		s.mu.Unlock()
	}
	switch {
	case st.Ready > 0:
		st.State = "ready"
		st.Error = ""
	case anyLive:
		st.State = "handshake"
	}
	if st.Ready == 0 {
		switch {
		case timedOut:
			st.ErrorKind = "outproxy_timeout"
		case !anyLive && allLocal:
			st.ErrorKind = "local_tunnel"
		case unavailable:
			st.ErrorKind = "outproxy_unavailable"
		}
	}
	return st
}

type PingResult struct {
	ID       int64 `json:"ping_id"`
	Answered int   `json:"answered"`
	Total    int   `json:"total_sessions"`
	RttMs    int64 `json:"rtt_ms"`
}

// Ping checks only sessions already present at the start; it neither connects
// new sessions nor changes the background readiness state.
func (c *Client) Ping(ctx context.Context, id int64) PingResult {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	type reply struct {
		slot *slot
		sess *yamux.Session
		rtt  time.Duration
		err  error
	}
	var sessions []reply
	c.pickMu.Lock()
	slots := slices.Clone(c.slots)
	c.probes++
	c.pickMu.Unlock()
	defer func() {
		c.pickMu.Lock()
		c.probes--
		c.pickMu.Unlock()
	}()
	for _, sl := range slots {
		sl.mu.Lock()
		if sl.sess != nil && !sl.sess.IsClosed() {
			sessions = append(sessions, reply{slot: sl, sess: sl.sess})
		}
		sl.mu.Unlock()
	}
	replies := make(chan reply, len(sessions))
	for _, session := range sessions {
		go func(r reply) {
			r.rtt, r.err = r.sess.PingContext(ctx)
			replies <- r
		}(session)
	}
	for i := range sessions {
		sessions[i] = <-replies
	}
	result := PingResult{ID: id, Total: len(slots)}
	for _, r := range sessions {
		r.slot.mu.Lock()
		current := r.slot.sess == r.sess && !r.sess.IsClosed()
		r.slot.mu.Unlock()
		if r.err == nil && current {
			if ms := r.rtt.Milliseconds(); result.Answered == 0 || ms < result.RttMs {
				result.RttMs = ms
			}
			result.Answered++
		}
	}
	return result
}

type tcpConn struct {
	*yamux.Stream
	s *slot
}

func (t *tcpConn) Read(p []byte) (int, error) {
	n, err := t.Stream.Read(p)
	t.s.count(0, n)
	return n, err
}

func (t *tcpConn) Write(p []byte) (int, error) {
	n, err := t.Stream.Write(p)
	t.s.count(n, 0)
	return n, err
}

func (t *tcpConn) CloseWrite() error { return t.Stream.Close() }

func (t *tcpConn) Close() error { return t.Stream.Abort() }

type udpConn struct {
	st  *yamux.Stream
	s   *slot
	dst net.Addr
}

func (u *udpConn) ReadFrom(p []byte) (int, net.Addr, error) {
	n, err := readFrame(u.st, p)
	u.s.count(0, n)
	return n, u.dst, err
}

func (u *udpConn) WriteTo(p []byte, _ net.Addr) (int, error) {
	if err := writeFrame(u.st, p); err != nil {
		return 0, err
	}
	u.s.count(len(p), 0)
	return len(p), nil
}

func (u *udpConn) Close() error                       { return u.st.Abort() }
func (u *udpConn) LocalAddr() net.Addr                { return &net.UDPAddr{IP: net.IPv4zero} }
func (u *udpConn) SetDeadline(t time.Time) error      { return u.st.SetDeadline(t) }
func (u *udpConn) SetReadDeadline(t time.Time) error  { return u.st.SetReadDeadline(t) }
func (u *udpConn) SetWriteDeadline(t time.Time) error { return u.st.SetWriteDeadline(t) }
