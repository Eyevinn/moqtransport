package moqtransport

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/Eyevinn/moqtransport/internal/wire2"
)

// GoAway is a GOAWAY from the peer (draft-ietf-moq-transport-18 Section
// 10.4, draft-22 Section 9.2). On the control stream it says the peer intends
// to close the session soon; on a request stream it asks for that one request
// to be issued again.
//
// The draft asks the receiver to move: a client to a new session at
// NewSessionURI, or at the current URI when that is empty, and the sender of
// a request to issue it again there. This package reports the GOAWAY and
// leaves the move to the application.
type GoAway struct {
	// NewSessionURI is where to continue. Empty means the current URI. Only a
	// server sends one.
	NewSessionURI string

	// Timeout is how long the peer intends to wait before closing the session
	// or resetting the request stream. Zero means no specific timeout, but the
	// draft still asks for the move to happen as soon as possible.
	Timeout time.Duration
}

// maxGoAwayURILength is the longest New Session URI the drafts allow.
const maxGoAwayURILength = 8192

// goAwayNotice records the GOAWAY received on one stream: the peer's control
// stream for a Session, or a request stream this endpoint opened. Embedded in
// the requests that can receive one, it gives them PeerGoAway and
// PeerGoingAway.
//
// A nil notice belongs to a request that cannot receive a GOAWAY, and never
// reports one.
type goAwayNotice struct {
	// toServer is whether the receiver is a server, which must not be sent a
	// New Session URI. It is set before anything is received.
	toServer bool

	mu       sync.Mutex
	received bool
	goAway   GoAway
	done     chan struct{}
}

func newGoAwayNotice(p Perspective) *goAwayNotice {
	return &goAwayNotice{toServer: p == PerspectiveServer}
}

// PeerGoAway returns the GOAWAY the peer sent, once it has sent one.
func (n *goAwayNotice) PeerGoAway() (GoAway, bool) {
	if n == nil {
		return GoAway{}, false
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.goAway, n.received
}

// PeerGoingAway returns a channel that is closed when the peer sends GOAWAY;
// PeerGoAway then says what it asked for.
func (n *goAwayNotice) PeerGoingAway() <-chan struct{} {
	if n == nil {
		return nil
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.doneLocked()
}

func (n *goAwayNotice) doneLocked() chan struct{} {
	if n.done == nil {
		n.done = make(chan struct{})
	}
	return n.done
}

// receive records a GOAWAY. Both drafts make two things about one a
// PROTOCOL_VIOLATION: a second GOAWAY on the same stream, and a New Session
// URI sent to a server.
func (n *goAwayNotice) receive(uri string, timeoutMillis uint64) error {
	if n.toServer && uri != "" {
		return errGoAwayURIToServer
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.received {
		return errDuplicateGoAway
	}
	n.received = true
	n.goAway = GoAway{NewSessionURI: uri, Timeout: wire2.Millis(timeoutMillis)}
	close(n.doneLocked())
	return nil
}

// GoAway tells the peer that this endpoint intends to close the session, by
// sending GOAWAY on the control stream. A server may name the session the
// client should move to in uri; a client must leave it empty.
//
// Requests that arrive afterwards are refused with REQUEST_ERROR(GOING_AWAY),
// which draft-18 requires and draft-22 allows; requests already open carry
// on. timeout is sent to the peer, in whole milliseconds, as how long the
// session stays open. Once it has passed the session is closed: with
// GOAWAY_TIMEOUT if requests are still open, which means the peer did not
// move them, and with NO_ERROR otherwise. A timeout under a millisecond means
// no specific timeout, and the session stays open until either side closes
// it.
//
// The draft allows one GOAWAY per session; a second call returns
// [ErrGoAwaySent]. A call before Run has returned fails without sending
// anything, and may be repeated once it has.
func (s *Session) GoAway(uri string, timeout time.Duration) error {
	if !s.established.Load() {
		return errSessionNotRunning
	}
	if err := checkGoAway(s.conn.Perspective(), uri, timeout); err != nil {
		return err
	}
	s.goAwayMu.Lock()
	if s.goAwaySent {
		s.goAwayMu.Unlock()
		return ErrGoAwaySent
	}
	s.goAwaySent = true
	msg := &wire2.GoAwayCtrl{
		NewSessionURI: uri,
		Timeout:       uint64(timeout.Milliseconds()),
		// Draft-18 only: the smallest of the peer's Request IDs not
		// processed. Every request admitted from here on is refused, so it is
		// the first the peer has not used yet. Taken under goAwayMu, which
		// admitRequest holds too, so no request slips between the two.
		RequestID: s.peerIDs.next(),
	}
	s.goAwayMu.Unlock()

	if err := s.control.write(msg); err != nil {
		// The peer was not told, so its requests must not be refused for it.
		s.goAwayMu.Lock()
		s.goAwaySent = false
		s.goAwayMu.Unlock()
		return err
	}
	if msg.Timeout > 0 {
		go s.closeAfterGoAway(wire2.Millis(msg.Timeout))
	}
	return nil
}

// PeerGoAway returns the GOAWAY the peer sent on its control stream, once it
// has sent one.
func (s *Session) PeerGoAway() (GoAway, bool) { return s.peerGoAway.PeerGoAway() }

// PeerGoingAway returns a channel that is closed when the peer sends GOAWAY
// on its control stream; PeerGoAway then says what it asked for.
//
// The session itself is not affected. The draft asks a client to move its
// subscriptions to a new session and then close this one with NO_ERROR, and
// an endpoint that received a GOAWAY not to initiate new requests on this
// session; doing either is the application's part.
func (s *Session) PeerGoingAway() <-chan struct{} { return s.peerGoAway.PeerGoingAway() }

// receivedGoAway handles a GOAWAY on the peer's control stream.
func (s *Session) receivedGoAway(msg *wire2.GoAwayCtrl) error {
	if s.version == wire2.Version18 {
		// The Request ID is one of ours: the first the peer did not process.
		// With the wrong parity it cannot be (draft-18 Section 10.4).
		ours := uint64(0)
		if s.conn.Perspective() == PerspectiveServer {
			ours = 1
		}
		if msg.RequestID%2 != ours {
			return errGoAwayRequestIDParity
		}
	}
	return s.peerGoAway.receive(msg.NewSessionURI, msg.Timeout)
}

// admitRequest records the Request ID of a request the peer opened a stream
// for, and reports whether it arrived after this endpoint sent GOAWAY.
func (s *Session) admitRequest(requestID uint64) (goingAway bool, err error) {
	s.goAwayMu.Lock()
	defer s.goAwayMu.Unlock()
	if err := s.peerIDs.use(requestID); err != nil {
		return false, err
	}
	return s.goAwaySent, nil
}

// closeAfterGoAway closes the session once the timeout its GOAWAY announced
// has passed, unless it ended first.
func (s *Session) closeAfterGoAway(timeout time.Duration) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-s.ctx.Done():
		return
	case <-timer.C:
	}
	// Nothing to report a failed close to: the session is over either way.
	if s.openRequests.Load() > 0 {
		_ = s.closeWithError(SessionErrorGoAwayTimeout, "requests still open when the GOAWAY timeout expired")
		return
	}
	_ = s.closeWithError(SessionErrorNoError, "GOAWAY timeout expired")
}

// GoAway asks the subscriber to subscribe again, on the session at uri or on
// this one if uri is empty, by sending GOAWAY on the subscription's request
// stream. It moves one subscription without draining the whole session, to
// gather the publishers and subscribers of a track on one relay, say. Only a
// server may name a uri.
//
// The subscription carries on meanwhile. timeout is sent to the subscriber,
// in whole milliseconds; once it has passed, the request stream is reset with
// GOING_AWAY unless the subscription has ended. A timeout under a millisecond
// means no specific timeout, and nothing is reset.
//
// The draft allows one GOAWAY per request stream; a second call returns
// [ErrGoAwaySent].
func (s *Subscription) GoAway(uri string, timeout time.Duration) error {
	return s.sendGoAway(uri, timeout)
}

// sendGoAway sends GOAWAY on a request stream the peer opened.
func (r *requestStream) sendGoAway(uri string, timeout time.Duration) error {
	if err := checkGoAway(r.perspective, uri, timeout); err != nil {
		return err
	}
	r.mu.Lock()
	if r.goAwaySent {
		r.mu.Unlock()
		return ErrGoAwaySent
	}
	r.goAwaySent = true
	r.mu.Unlock()

	msg := &wire2.GoAwayReq{NewSessionURI: uri, Timeout: uint64(timeout.Milliseconds())}
	if err := r.write(msg); err != nil {
		return err
	}
	if msg.Timeout > 0 {
		go r.resetAfterGoAway(wire2.Millis(msg.Timeout))
	}
	return nil
}

// resetAfterGoAway resets the request stream with GOING_AWAY once the timeout
// its GOAWAY announced has passed, unless the request ended first. The draft
// asks for it with a SHOULD.
func (r *requestStream) resetAfterGoAway(timeout time.Duration) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-r.ctx.Done():
	case <-timer.C:
		r.cancel(StreamErrorGoingAway, errGoAwayTimeout)
	}
}

// checkGoAway checks a GOAWAY this endpoint is about to send.
func checkGoAway(p Perspective, uri string, timeout time.Duration) error {
	if uri != "" && p != PerspectiveServer {
		return errGoAwayURIFromClient
	}
	if len(uri) > maxGoAwayURILength {
		return errGoAwayURITooLong
	}
	if timeout < 0 {
		return fmt.Errorf("GOAWAY timeout is negative: %v", timeout)
	}
	return nil
}

// ErrGoAwaySent means GOAWAY has already been sent on the session or request
// stream; the draft allows one.
var ErrGoAwaySent = errors.New("GOAWAY already sent")

var (
	errSessionNotRunning   = errors.New("session is not running")
	errGoAwayURIFromClient = errors.New("only a server may send a GOAWAY with a New Session URI")
	errGoAwayURITooLong    = fmt.Errorf("GOAWAY New Session URI is longer than %d bytes", maxGoAwayURILength)
	errGoAwayTimeout       = errors.New("GOAWAY timeout expired")
	errRefusedGoingAway    = errors.New("request refused after sending GOAWAY")

	errDuplicateGoAway = ProtocolError{
		code:    SessionErrorProtocolViolation,
		message: "peer sent a second GOAWAY on one stream",
	}
	errGoAwayURIToServer = ProtocolError{
		code:    SessionErrorProtocolViolation,
		message: "client sent a GOAWAY with a New Session URI",
	}
	errGoAwayRequestIDParity = ProtocolError{
		code:    SessionErrorInvalidRequestID,
		message: "GOAWAY Request ID has the wrong parity",
	}
)
