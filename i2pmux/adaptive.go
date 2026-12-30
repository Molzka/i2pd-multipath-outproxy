package main

import (
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/hashicorp/yamux"
)

func configuredClient(upstream string, sessions int, adaptive bool) (*Client, error) {
	if sessions < 1 || (adaptive && sessions > 8) {
		return nil, fmt.Errorf("sessions must be positive (1..8 in adaptive mode)")
	}
	groups := strings.Split(upstream, ",")
	for i, addr := range groups {
		addr = strings.TrimSpace(addr)
		host, port, err := net.SplitHostPort(addr)
		p, portErr := strconv.ParseUint(port, 10, 16)
		if err != nil || host == "" || portErr != nil || p == 0 {
			return nil, fmt.Errorf("invalid upstream #%d: expected host:port", i+1)
		}
		groups[i] = addr
	}
	if len(groups) > sessions {
		return nil, fmt.Errorf("need at least one session per upstream")
	}
	initial := sessions
	if adaptive {
		initial = min(2, len(groups), sessions)
	}
	c := NewClient(strings.Join(groups, ","), initial)
	if adaptive {
		c.scale = &scaler{limit: sessions}
	}
	return c, nil
}

type slotMetrics struct {
	session  *yamux.Session
	rate     int64 // bytes/s during the last sample
	capacity int64 // observed useful bytes/s, smoothed over non-idle samples
	lastPick time.Time
}

// Pick by estimated service time rather than raw traffic: moving more data
// at the same utilization should not penalize a faster path. The byte costs
// below are scheduling weights, not additional buffers.
func (s *slot) cost(now time.Time) (int, int64) {
	pending := s.pending.Load()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sess == nil || s.sess.IsClosed() {
		return 0, pending
	}
	streams, queued := int64(s.sess.NumStreams()), int64(s.sess.SendQueueLen())
	if !s.ready.Load() {
		return 1, streams + pending + queued
	}
	m := &s.metrics
	if pending+streams+queued == 0 && (m.session != s.sess || now.Sub(m.lastPick) >= 30*time.Second) {
		return 2, -1 // let a new or previously slow path demonstrate recovery
	}
	// A pending request may already own a yamux stream. Count it once.
	work := (pending*4 + max(0, streams-pending) + queued) * (16 << 10)
	work += (m.rate + s.bytes.Load()) / 8
	rtt := s.rttMs.Load() / 10 * 10 // avoid chasing sub-10ms jitter
	return 2, rtt + work*1000/max(64<<10, m.capacity)
}

type scaler struct {
	limit, quiet, offline   int
	ticks, parallel, queued int
	window                  int64
	trial                   bool
	started                 time.Time
	baseline                int64
	cooldown                time.Time
	drain                   bool
}

const (
	sampleWindow  = 8       // one-second samples
	minGrowthRate = 8 << 10 // useful bytes/s, averaged over the entire window
	warmupLimit   = 90 * time.Second
	retryGrowth   = 90 * time.Second
)

func (c *Client) sample(now time.Time, elapsed time.Duration) {
	c.pickMu.Lock()
	defer c.pickMu.Unlock()
	var rate int64
	var ready, streams, backlog int
	var tailReady, tailBusy, opening bool
	for _, s := range c.slots {
		s.mu.Lock()
		m := &s.metrics
		if s.sess != m.session {
			*m = slotMetrics{session: s.sess, lastPick: m.lastPick}
		}
		m.rate = s.bytes.Swap(0) * 1000 / max(1, elapsed.Milliseconds())
		rate += m.rate
		if m.rate > 0 {
			if m.capacity == 0 {
				m.capacity = m.rate
			} else {
				m.capacity += (m.rate - m.capacity) / 4
			}
		}
		pending := int(s.pending.Load())
		opening = opening || pending > 0 || now.Sub(m.lastPick) < time.Second
		tailReady, tailBusy = false, pending != 0
		if s.sess != nil && !s.sess.IsClosed() {
			open, queue := s.sess.NumStreams(), s.sess.SendQueueLen()
			streams += max(open, pending)
			backlog += queue
			tailBusy = tailBusy || open+queue != 0
			tailReady = s.ready.Load()
			if tailReady {
				ready++
			}
		}
		s.mu.Unlock()
	}
	if c.scale == nil {
		return
	}
	a, n := c.scale, len(c.slots)
	if ready == 0 {
		// Avoid being stranded on one dead group after an idle shrink.
		a.offline++
		a.drain, a.trial, a.quiet = false, false, 0
		a.resetWindow()
		if a.offline >= 20 && n < len(c.upstreams) {
			a.offline = 0
			go c.addSlot().run()
		}
		return
	}
	a.offline = 0
	// Idle UDP associations may outlive traffic. An open stream protects
	// its own slot from retirement without keeping every other slot alive.
	if rate == 0 && backlog == 0 {
		a.quiet++
	} else {
		a.quiet = 0
	}
	// Restore the initial pair on first payload or concurrent opens even
	// if the remaining path is too slow to reach the growth threshold.
	// Dormant UDP streams by themselves must not wake a retired group.
	if n == 1 && len(c.upstreams) > 1 && (rate > 0 || backlog > 0 || streams >= 2 && opening) {
		a.quiet = 0
		a.resetWindow()
		go c.addSlot().run()
		return
	}
	if n > 1 && (a.drain || a.quiet >= 60) {
		// pick() reserves an opening under this same lock, so no request
		// can race an empty check. Never drop the last responsive path.
		if ready == 1 && tailReady {
			a.drain = false
		} else if !tailBusy && c.probes == 0 {
			c.slots[n-1].retire()
			c.slots = c.slots[:n-1]
			a.trial, a.drain = false, false
			a.quiet = min(a.quiet, 50)
			a.resetWindow()
			return
		} else if a.drain {
			return
		}
	}
	if a.trial && now.Sub(a.started) >= warmupLimit {
		a.reject(now)
		return
	}
	if a.trial && !tailReady || elapsed > 3*time.Second || now.Before(a.cooldown) {
		a.resetWindow()
		return
	}
	// I2P delivery is bursty. Count the quiet seconds between reads in the
	// average instead of discarding the measurements that preceded them.
	if a.ticks == 0 && streams < 2 {
		return
	}
	a.window += rate
	a.ticks++
	if streams >= 2 {
		a.parallel++
	}
	if backlog > 0 {
		a.queued++
	}
	if a.ticks < sampleWindow {
		return
	}
	window := a.window
	parallel, queued := a.parallel, a.queued
	a.resetWindow()
	if parallel < sampleWindow/2 {
		return
	}
	if a.trial {
		if window <= a.baseline+a.baseline/10 {
			a.reject(now)
		} else {
			a.trial = false
		}
		return
	}
	// A completed burst and a single long transfer cannot use a new slot.
	if streams < 2 || a.quiet >= 3 && !opening {
		return
	}
	if n < a.limit && (streams >= ready || backlog > 0) &&
		(window >= minGrowthRate*sampleWindow || queued >= 2) {
		a.started, a.baseline, a.trial = now, window, true
		go c.addSlot().run()
	}
}

func (a *scaler) resetWindow() {
	a.ticks, a.parallel, a.queued, a.window = 0, 0, 0, 0
}

func (a *scaler) reject(now time.Time) {
	a.resetWindow()
	a.trial, a.drain = false, true
	a.cooldown = now.Add(retryGrowth)
}
