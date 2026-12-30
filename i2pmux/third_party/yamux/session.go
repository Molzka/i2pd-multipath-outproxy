package yamux

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"io/ioutil"
	"log"
	"math"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type Session struct {
	remoteGoAway int32

	localGoAway int32

	nextStreamID uint32

	config *Config

	logger Logger

	conn io.ReadWriteCloser

	bufRead    *bufio.Reader
	recvBuffer [32 << 10]byte

	pings    map[uint32]chan struct{}
	pingID   uint32
	pingLock sync.Mutex

	streams    map[uint32]*Stream
	inflight   map[uint32]struct{}
	streamLock sync.Mutex

	synCh chan struct{}

	acceptCh chan *Stream

	sendCh chan *sendReady

	recvDoneCh chan struct{}
	sendDoneCh chan struct{}

	shutdown        bool
	shutdownErr     error
	shutdownCh      chan struct{}
	shutdownLock    sync.Mutex
	shutdownErrLock sync.Mutex
}

type sendReady struct {
	Hdr      []byte
	mu       sync.Mutex
	Body     []byte
	Err      chan error
	wait     sendWait
	expires  time.Time
	started  bool
	canceled bool
	finished bool
}

// sendWait describes the operation that owns a frame. Deadlines are loaded
// again after notifications, so SetWriteDeadline also affects pending writes.
type sendWait struct {
	ctx      context.Context
	closed   <-chan struct{}
	deadline func() time.Time
	notify   <-chan struct{}
	// Used only for owned, header-only PING frames. Once started, the writer
	// can finish independently after the diagnostic caller stops waiting.
	finishOnCancel bool
}

func (w sendWait) err() error {
	if w.ctx != nil && w.ctx.Err() != nil {
		return w.ctx.Err()
	}
	select {
	case <-w.closed:
		return ErrConnectionReset
	default:
	}
	if w.deadline != nil {
		if deadline := w.deadline(); !deadline.IsZero() && !time.Now().Before(deadline) {
			return ErrTimeout
		}
	}
	return nil
}

func (r *sendReady) finish(err error) {
	r.mu.Lock()
	r.finished = true
	asyncSendErr(r.Err, err)
	r.mu.Unlock()
}

func newSession(config *Config, conn io.ReadWriteCloser, client bool) *Session {
	logger := config.Logger
	if logger == nil {
		logger = log.New(config.LogOutput, "", log.LstdFlags)
	}

	s := &Session{
		config:     config,
		logger:     logger,
		conn:       conn,
		bufRead:    bufio.NewReader(conn),
		pings:      make(map[uint32]chan struct{}),
		streams:    make(map[uint32]*Stream),
		inflight:   make(map[uint32]struct{}),
		synCh:      make(chan struct{}, config.AcceptBacklog),
		acceptCh:   make(chan *Stream, config.AcceptBacklog),
		sendCh:     make(chan *sendReady, 64),
		recvDoneCh: make(chan struct{}),
		sendDoneCh: make(chan struct{}),
		shutdownCh: make(chan struct{}),
	}
	if client {
		s.nextStreamID = 1
	} else {
		s.nextStreamID = 2
	}
	go s.recv()
	go s.send()
	if config.EnableKeepAlive {
		go s.keepalive()
	}
	return s
}

func (s *Session) IsClosed() bool {
	select {
	case <-s.shutdownCh:
		return true
	default:
		return false
	}
}

func (s *Session) CloseChan() <-chan struct{} {
	return s.shutdownCh
}

func (s *Session) NumStreams() int {
	s.streamLock.Lock()
	num := len(s.streams)
	s.streamLock.Unlock()
	return num
}

// SendQueueLen reports the instantaneous number of frames waiting for the
// session writer. It excludes the frame already being written.
func (s *Session) SendQueueLen() int { return len(s.sendCh) }

func (s *Session) Open() (net.Conn, error) {
	conn, err := s.OpenStream()
	if err != nil {
		return nil, err
	}
	return conn, nil
}

func (s *Session) OpenStream() (*Stream, error) {
	return s.OpenStreamContext(context.Background())
}

// OpenStreamContext opens a stream without waiting for the peer's ACK, like
// OpenStream. The context bounds admission and sending the opening frame.
func (s *Session) OpenStreamContext(ctx context.Context) (*Stream, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.IsClosed() {
		return nil, ErrSessionShutdown
	}
	if atomic.LoadInt32(&s.remoteGoAway) == 1 {
		return nil, ErrRemoteGoAway
	}

	select {
	case s.synCh <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.shutdownCh:
		return nil, ErrSessionShutdown
	}
	if err := ctx.Err(); err != nil {
		<-s.synCh
		return nil, err
	}

GET_ID:
	id := atomic.LoadUint32(&s.nextStreamID)
	if id >= math.MaxUint32-1 {
		<-s.synCh
		return nil, ErrStreamsExhausted
	}
	if !atomic.CompareAndSwapUint32(&s.nextStreamID, id, id+2) {
		goto GET_ID
	}

	stream := newStream(s, id, streamInit)
	s.streamLock.Lock()
	s.streams[id] = stream
	s.inflight[id] = struct{}{}
	s.streamLock.Unlock()

	if s.config.StreamOpenTimeout > 0 {
		go s.setOpenTimeout(stream)
	}

	if err := stream.sendWindowUpdateContext(ctx); err != nil {
		stream.Abort()
		return nil, err
	}
	return stream, nil
}

func (s *Session) setOpenTimeout(stream *Stream) {
	timer := time.NewTimer(s.config.StreamOpenTimeout)
	defer timer.Stop()

	select {
	case <-stream.establishCh:
		return
	case <-s.shutdownCh:
		return
	case <-timer.C:
		s.logger.Printf("[ERR] yamux: aborted stream open (destination=%s): %v", s.RemoteAddr().String(), ErrTimeout.err)
		s.Close()
	}
}

func (s *Session) Accept() (net.Conn, error) {
	conn, err := s.AcceptStream()
	if err != nil {
		return nil, err
	}
	return conn, err
}

func (s *Session) AcceptStream() (*Stream, error) {
	select {
	case stream := <-s.acceptCh:
		if err := stream.sendWindowUpdate(); err != nil {
			return nil, err
		}
		return stream, nil
	case <-s.shutdownCh:
		return nil, s.shutdownErr
	}
}

func (s *Session) AcceptStreamWithContext(ctx context.Context) (*Stream, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case stream := <-s.acceptCh:
		if err := stream.sendWindowUpdate(); err != nil {
			return nil, err
		}
		return stream, nil
	case <-s.shutdownCh:
		return nil, s.shutdownErr
	}
}

func (s *Session) Close() error {
	s.shutdownLock.Lock()
	defer s.shutdownLock.Unlock()

	if s.shutdown {
		return nil
	}
	s.shutdown = true

	s.shutdownErrLock.Lock()
	if s.shutdownErr == nil {
		s.shutdownErr = ErrSessionShutdown
	}
	s.shutdownErrLock.Unlock()

	close(s.shutdownCh)

	s.conn.Close()
	<-s.recvDoneCh

	s.streamLock.Lock()
	defer s.streamLock.Unlock()
	for _, stream := range s.streams {
		stream.forceClose()
	}
	<-s.sendDoneCh
	return nil
}

func (s *Session) exitErr(err error) {
	s.shutdownErrLock.Lock()
	if s.shutdownErr == nil {
		s.shutdownErr = err
	}
	s.shutdownErrLock.Unlock()
	s.Close()
}

func (s *Session) GoAway() error {
	return s.waitForSend(s.goAway(goAwayNormal), nil)
}

func (s *Session) goAway(reason uint32) header {
	atomic.SwapInt32(&s.localGoAway, 1)
	hdr := header(make([]byte, headerSize))
	hdr.encode(typeGoAway, 0, 0, reason)
	return hdr
}

func (s *Session) Ping() (time.Duration, error) {
	return s.ping(context.Background(), false)
}

// PingContext measures a fresh round trip, including the local send queue.
// Canceling it removes its waiter without closing the session. A queued PING
// is skipped; a header already being written is allowed to finish intact.
func (s *Session) PingContext(ctx context.Context) (time.Duration, error) {
	return s.ping(ctx, true)
}

func (s *Session) ping(ctx context.Context, includeQueue bool) (time.Duration, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	start := time.Now()
	ch := make(chan struct{})

	s.pingLock.Lock()
	id := s.pingID
	for s.pings[id] != nil {
		id++
	}
	s.pingID = id
	s.pingID++
	s.pings[id] = ch
	s.pingLock.Unlock()
	defer func() {
		s.pingLock.Lock()
		if s.pings[id] == ch {
			delete(s.pings, id)
		}
		s.pingLock.Unlock()
	}()

	hdr := header(make([]byte, headerSize))
	hdr.encode(typePing, flagSYN, 0, id)
	if err := s.waitForSendErr(hdr, nil, sendWait{ctx: ctx, finishOnCancel: true}); err != nil {
		return 0, err
	}

	if !includeQueue {
		start = time.Now()
	}
	timer := time.NewTimer(s.config.ConnectionWriteTimeout)
	defer timer.Stop()
	select {
	case <-ch:
	case <-ctx.Done():
		return 0, ctx.Err()
	case <-timer.C:
		return 0, ErrTimeout
	case <-s.shutdownCh:
		return 0, ErrSessionShutdown
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	return time.Since(start), nil
}

func (s *Session) keepalive() {
	for {
		select {
		case <-time.After(s.config.KeepAliveInterval):
			_, err := s.Ping()
			if err != nil {
				if err != ErrSessionShutdown {
					s.logger.Printf("[ERR] yamux: keepalive failed: %v", err)
					s.exitErr(ErrKeepAliveTimeout)
				}
				return
			}
		case <-s.shutdownCh:
			return
		}
	}
}

func (s *Session) waitForSend(hdr header, body []byte) error {
	return s.waitForSendErr(hdr, body, sendWait{})
}

func (s *Session) waitForSendErr(hdr header, body []byte, wait sendWait) error {
	if err := wait.err(); err != nil {
		return err
	}
	t := timerPool.Get()
	timer := t.(*time.Timer)
	defer func() {
		timer.Stop()
		select {
		case <-timer.C:
		default:
		}
		timerPool.Put(t)
	}()

	ready := &sendReady{
		Hdr: append([]byte(nil), hdr...), Body: body, Err: make(chan error, 1),
		wait: wait, expires: time.Now().Add(s.config.ConnectionWriteTimeout),
	}
	queue := s.sendCh
	var canceled <-chan struct{}
	if wait.ctx != nil {
		canceled = wait.ctx.Done()
	}
	for {
		if err := wait.err(); err != nil {
			return s.cancelSend(ready, err)
		}
		deadline := ready.expires
		if wait.deadline != nil {
			if d := wait.deadline(); !d.IsZero() && d.Before(deadline) {
				deadline = d
			}
		}
		timer.Stop()
		select {
		case <-timer.C:
		default:
		}
		timer.Reset(time.Until(deadline))
		select {
		case queue <- ready:
			queue = nil
		case err := <-ready.Err:
			return err
		case <-s.shutdownCh:
			return s.cancelSend(ready, ErrSessionShutdown)
		case <-canceled:
			return s.cancelSend(ready, wait.ctx.Err())
		case <-wait.closed:
			return s.cancelSend(ready, ErrConnectionReset)
		case <-wait.notify:
		case <-timer.C:
			// A deadline may have been extended at the same time as this timer.
			if err := wait.err(); err != nil {
				return s.cancelSend(ready, err)
			}
			if !time.Now().Before(ready.expires) {
				return s.cancelSend(ready, ErrConnectionWriteTimeout)
			}
		}
	}
}

func (s *Session) cancelSend(ready *sendReady, err error) error {
	ready.mu.Lock()
	if ready.finished {
		ready.mu.Unlock()
		return <-ready.Err
	}
	if ready.started && ready.wait.finishOnCancel && ready.wait.ctx.Err() != nil {
		// The copied PING header remains owned by the writer; no caller
		// buffer or stream state needs to survive until it finishes.
		ready.mu.Unlock()
		return err
	}
	ready.canceled = true
	ready.Body = nil
	started := ready.started
	ready.mu.Unlock()
	if started {
		// A partial frame cannot be skipped on a shared byte stream. Closing
		// the transport unblocks its writer and prevents framing corruption.
		s.conn.Close()
		go s.exitErr(err)
	}
	return err
}

func (s *Session) sendNoWait(hdr header) error {
	t := timerPool.Get()
	timer := t.(*time.Timer)
	timer.Reset(s.config.ConnectionWriteTimeout)
	defer func() {
		timer.Stop()
		select {
		case <-timer.C:
		default:
		}
		timerPool.Put(t)
	}()

	select {
	case s.sendCh <- &sendReady{Hdr: hdr, expires: time.Now().Add(s.config.ConnectionWriteTimeout)}:
		return nil
	case <-s.shutdownCh:
		return ErrSessionShutdown
	case <-timer.C:
		return ErrConnectionWriteTimeout
	}
}

func (s *Session) send() {
	if err := s.sendLoop(); err != nil {
		s.exitErr(err)
	}
}

func (s *Session) sendLoop() error {
	defer close(s.sendDoneCh)
	var bodyBuf bytes.Buffer
	for {
		bodyBuf.Reset()

		select {
		case ready := <-s.sendCh:
			ready.mu.Lock()
			if ready.canceled {
				ready.mu.Unlock()
				continue
			}
			err := ready.wait.err()
			if err == nil && !time.Now().Before(ready.expires) {
				err = ErrConnectionWriteTimeout
			}
			if err != nil {
				ready.Body = nil
				ready.mu.Unlock()
				ready.finish(err)
				continue
			}
			bodyBuf.Write(ready.Body)
			ready.Body = nil
			ready.started = true
			ready.mu.Unlock()

			if conn, ok := s.conn.(interface{ SetWriteDeadline(time.Time) error }); ok {
				err = conn.SetWriteDeadline(ready.expires)
			}
			for _, part := range [][]byte{ready.Hdr, bodyBuf.Bytes()} {
				if err == nil && len(part) > 0 {
					var n int
					n, err = s.conn.Write(part)
					if err == nil && n != len(part) {
						err = io.ErrShortWrite
					}
				}
			}
			ready.finish(err)
			if err != nil {
				return err
			}
		case <-s.shutdownCh:
			return nil
		}
	}
}

func (s *Session) recv() {
	if err := s.recvLoop(); err != nil {
		s.exitErr(err)
	}
}

var (
	handlers = []func(*Session, header) error{
		typeData:         (*Session).handleStreamMessage,
		typeWindowUpdate: (*Session).handleStreamMessage,
		typePing:         (*Session).handlePing,
		typeGoAway:       (*Session).handleGoAway,
	}
)

func (s *Session) recvLoop() error {
	defer close(s.recvDoneCh)
	hdr := header(make([]byte, headerSize))
	for {
		if _, err := io.ReadFull(s.bufRead, hdr); err != nil {
			if err != io.EOF && !strings.Contains(err.Error(), "closed") && !strings.Contains(err.Error(), "reset by peer") {
				s.logger.Printf("[ERR] yamux: Failed to read header: %v", err)
			}
			return err
		}

		if hdr.Version() != protoVersion {
			s.logger.Printf("[ERR] yamux: Invalid protocol version: %d", hdr.Version())
			return ErrInvalidVersion
		}

		mt := hdr.MsgType()
		if mt < typeData || mt > typeGoAway {
			return ErrInvalidMsgType
		}

		if err := handlers[mt](s, hdr); err != nil {
			return err
		}
	}
}

func (s *Session) handleStreamMessage(hdr header) error {
	id := hdr.StreamID()
	flags := hdr.Flags()
	if flags&flagSYN == flagSYN {
		if err := s.incomingStream(id); err != nil {
			return err
		}
	}

	s.streamLock.Lock()
	stream := s.streams[id]
	s.streamLock.Unlock()

	if stream == nil {
		if hdr.MsgType() == typeData && hdr.Length() > 0 {
			s.logger.Printf("[WARN] yamux: Discarding data for stream: %d", id)
			if _, err := io.CopyN(ioutil.Discard, s.bufRead, int64(hdr.Length())); err != nil {
				s.logger.Printf("[ERR] yamux: Failed to discard data: %v", err)
				return nil
			}
		} else {
			s.logger.Printf("[WARN] yamux: frame for missing stream: %v", hdr)
		}
		return nil
	}

	if hdr.MsgType() == typeWindowUpdate {
		if err := stream.incrSendWindow(hdr, flags); err != nil {
			if sendErr := s.sendNoWait(s.goAway(goAwayProtoErr)); sendErr != nil {
				s.logger.Printf("[WARN] yamux: failed to send go away: %v", sendErr)
			}
			return err
		}
		return nil
	}

	if err := stream.readData(hdr, flags, s.bufRead); err != nil {
		if sendErr := s.sendNoWait(s.goAway(goAwayProtoErr)); sendErr != nil {
			s.logger.Printf("[WARN] yamux: failed to send go away: %v", sendErr)
		}
		return err
	}
	return nil
}

func (s *Session) handlePing(hdr header) error {
	flags := hdr.Flags()
	pingID := hdr.Length()

	if flags&flagSYN == flagSYN {
		go func() {
			hdr := header(make([]byte, headerSize))
			hdr.encode(typePing, flagACK, 0, pingID)
			if err := s.sendNoWait(hdr); err != nil {
				s.logger.Printf("[WARN] yamux: failed to send ping reply: %v", err)
			}
		}()
		return nil
	}

	s.pingLock.Lock()
	ch := s.pings[pingID]
	if ch != nil {
		delete(s.pings, pingID)
		close(ch)
	}
	s.pingLock.Unlock()
	return nil
}

func (s *Session) handleGoAway(hdr header) error {
	code := hdr.Length()
	switch code {
	case goAwayNormal:
		atomic.SwapInt32(&s.remoteGoAway, 1)
	case goAwayProtoErr:
		s.logger.Printf("[ERR] yamux: received protocol error go away")
		return fmt.Errorf("yamux protocol error")
	case goAwayInternalErr:
		s.logger.Printf("[ERR] yamux: received internal error go away")
		return fmt.Errorf("remote yamux internal error")
	default:
		s.logger.Printf("[ERR] yamux: received unexpected go away")
		return fmt.Errorf("unexpected go away received")
	}
	return nil
}

func (s *Session) incomingStream(id uint32) error {
	if atomic.LoadInt32(&s.localGoAway) == 1 {
		hdr := header(make([]byte, headerSize))
		hdr.encode(typeWindowUpdate, flagRST, id, 0)
		return s.sendNoWait(hdr)
	}

	stream := newStream(s, id, streamSYNReceived)

	s.streamLock.Lock()

	if _, ok := s.streams[id]; ok {
		s.streamLock.Unlock()
		s.logger.Printf("[ERR] yamux: duplicate stream declared")
		if sendErr := s.sendNoWait(s.goAway(goAwayProtoErr)); sendErr != nil {
			s.logger.Printf("[WARN] yamux: failed to send go away: %v", sendErr)
		}
		return ErrDuplicateStream
	}

	s.streams[id] = stream

	select {
	case s.acceptCh <- stream:
		s.streamLock.Unlock()
		return nil
	default:
		s.logger.Printf("[WARN] yamux: backlog exceeded, forcing connection reset")
		delete(s.streams, id)
		s.streamLock.Unlock()
		hdr := header(make([]byte, headerSize))
		hdr.encode(typeWindowUpdate, flagRST, id, 0)
		return s.sendNoWait(hdr)
	}
}

func (s *Session) closeStream(id uint32) {
	s.streamLock.Lock()
	if _, ok := s.inflight[id]; ok {
		delete(s.inflight, id)
		select {
		case <-s.synCh:
		default:
			s.logger.Printf("[ERR] yamux: SYN tracking out of sync")
		}
	}
	delete(s.streams, id)
	s.streamLock.Unlock()
}

func (s *Session) establishStream(id uint32) {
	s.streamLock.Lock()
	if _, ok := s.inflight[id]; ok {
		delete(s.inflight, id)
		select {
		case <-s.synCh:
		default:
			s.logger.Printf("[ERR] yamux: established stream without inflight SYN (didn't have semaphore)")
		}
	}
	s.streamLock.Unlock()
}
