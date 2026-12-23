package moqtransport

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Eyevinn/moqtransport/internal/wire2"
	"github.com/mengelbart/qlog/moqt"
)

// Version identifies the MOQT draft a session speaks.
type Version = wire2.Version

// The drafts this build speaks. A session's Version says which one it
// negotiated; behavior that differs between them is documented where it does.
const (
	Version18 = wire2.Version18
	Version22 = wire2.Version22
)

// SupportedALPNs returns the protocol identifiers this build speaks, most
// preferred first.
//
// Use it for a QUIC NextProtos list and for a WebTransport subprotocol list.
// From draft-17 onwards the identifier is the whole of MOQT version
// negotiation: SETUP carries no version field, so a session that negotiated
// something else cannot recover in band.
func SupportedALPNs() []string { return wire2.SupportedALPNs() }

// Session is one MOQT session over a [Connection]
// (draft-ietf-moq-transport-18, Section 3.3).
//
// Fill in the handlers, then call Run. Run performs the SETUP exchange and
// returns once both control streams are up, so everything after it is on an
// established session; the background loops it starts run until the connection
// or the context ends.
type Session struct {
	// SubscribeHandler answers incoming SUBSCRIBE requests. A nil handler
	// rejects them with NOT_SUPPORTED, which is a legitimate answer and better
	// than leaving the peer waiting. The same goes for the two below.
	SubscribeHandler SubscribeHandler

	// PublishNamespaceHandler answers incoming PUBLISH_NAMESPACE requests, by
	// which a peer advertises that it has tracks under a namespace.
	PublishNamespaceHandler PublishNamespaceHandler

	// SubscribeNamespaceHandler answers incoming SUBSCRIBE_NAMESPACE requests,
	// by which a peer asks which namespaces match a prefix.
	SubscribeNamespaceHandler SubscribeNamespaceHandler

	// TrackStatusHandler answers incoming TRACK_STATUS requests, by which a
	// peer asks about a track without subscribing to it.
	TrackStatusHandler TrackStatusHandler

	// FetchHandler answers incoming FETCH requests, by which a peer asks for a
	// range of Objects that already exist.
	FetchHandler FetchHandler

	// FillHandler serves the fills a draft-22 subscriber asks for along with
	// a subscription. A nil handler refuses them, which ends the fill and
	// leaves the subscription alone.
	FillHandler FillHandler

	// Path is the PATH Setup Option, the path-abempty portion of a moqt:// URI.
	// It is for native QUIC clients only: a server that sends one, or anyone
	// who sends one over WebTransport, has the session closed with
	// INVALID_PATH. A server reads the client's with PeerPath.
	Path string

	// Authority is the AUTHORITY Setup Option, naming the server the session is
	// for when the transport does not. The same rules as for Path apply, with
	// INVALID_AUTHORITY.
	Authority string

	// Implementation is a free-form name and version reported to the peer, for
	// its logs. It has no protocol meaning.
	Implementation string

	// Qlogger receives qlog events for everything this session sends and
	// receives: control messages, data stream types, Objects and datagrams.
	// Nil disables it, which costs nothing beyond a nil check.
	//
	// Build one with qlog.NewQLOGHandler, passing [QlogSchema], or supply any
	// [QlogHandler] to filter or route events before serialization. Assign an
	// untyped nil to disable: an interface holding a nil *qlog.Logger is not
	// nil, and will be called.
	Qlogger QlogHandler

	// PriorityMapper reduces a MOQT priority to the transport's, for every data
	// stream this session opens. Nil uses [DefaultPriorityMapper].
	//
	// The reduction is lossy -- see priority.go -- so which distinctions
	// survive is an application's choice, not a default worth hiding.
	PriorityMapper PriorityMapper

	// MaxPendingStreams bounds how many streams are buffered while the control
	// streams are still being established. Zero uses a default. Section 3.3
	// says such streams SHOULD be buffered and MAY be reset instead; the bound
	// is what makes the SHOULD safe against a peer that opens streams and never
	// sends SETUP.
	MaxPendingStreams int

	// MaxObjectSize bounds, in bytes, the payload and the Properties block of
	// each Object received on a subgroup or fetch stream. Zero uses a default
	// of 64 MiB. The draft sets no limit, so an Object above it is not a
	// protocol violation: the stream carrying it is stopped with
	// EXCESSIVE_LOAD and the session goes on. Datagrams need no limit, since
	// a datagram is no larger than the path allows.
	MaxObjectSize int

	// SubgroupEndEvents makes every subscription of this session deliver a
	// synthetic Object when one of its subgroup streams ends -- EndsSubgroup
	// for a FIN, SubgroupReset for a reset -- so a consumer (a relay
	// re-emitting subgroups, say) can tell a complete subgroup from one with
	// Objects missing. Off, subgroup ends are silent as before.
	SubgroupEndEvents bool

	conn      Connection
	version   wire2.Version
	control   *controlStreamPair
	peerSetup *wire2.Setup
	qlog      qlogger

	requestIDs *requestIDGenerator
	peerIDs    *peerRequestIDs
	remote     *remoteTrackIndex
	prefixes   *prefixRegistry

	ctx    context.Context
	cancel context.CancelCauseFunc

	pendingUni  *pendingStreams[pendingUniStream]
	pendingBidi *pendingStreams[Stream]

	mu             sync.Mutex
	nextTrackAlias uint64

	// incomingSubs indexes the subscriptions this endpoint has accepted, by
	// the Request ID the peer gave them. A Joining FETCH names one of these.
	incomingSubs map[uint64]*Subscription

	// fetchReceivers indexes the fetches and fills this endpoint has asked
	// for, by the Request ID it gave them. A stream opened with FETCH_HEADER
	// carries only that ID.
	fetchReceivers map[uint64]fetchReceiver

	// goAwayMu orders sending GOAWAY against admitting the peer's requests,
	// so that every request is either admitted before the GOAWAY or refused
	// after it.
	goAwayMu   sync.Mutex
	goAwaySent bool

	// established is set once the handshake is done. Reading it true makes
	// what Run set up before then safe to use from other goroutines.
	established atomic.Bool

	// peerGoAway is the GOAWAY the peer sent on its control stream.
	peerGoAway goAwayNotice

	// openRequests counts the request streams, opened by either side, that
	// have not ended. A GOAWAY timeout that passes with any still open closes
	// the session with GOAWAY_TIMEOUT.
	openRequests atomic.Int64
}

// trackAliasWait is how long an incoming data stream waits for the control
// message that establishes its Track Alias.
//
// Section 11.4.2 allows buffering "for a brief period to handle reordering
// with the control message that establishes the Track Alias", and blocking the
// stream's reader is also what withholds its flow control meanwhile. The wait
// has to end, though: an alias we never subscribed to would otherwise hold a
// goroutine for the life of the session.
const trackAliasWait = 2 * time.Second

// Run establishes the session on conn and returns once both control streams
// are up.
//
// The accept loops start before SETUP goes out, so a peer that opens data or
// request streams first has them buffered rather than dropped -- with 0-RTT
// either side may speak first, and there is no client/server ordering in the
// handshake to rely on.
//
// ctx bounds the handshake and the session: cancelling it ends the session.
func (s *Session) Run(ctx context.Context, conn Connection) error {
	if s.conn != nil {
		return errSessionAlreadyRunning
	}
	version, err := negotiatedVersion(conn)
	if err != nil {
		return err
	}

	s.conn = conn
	s.version = version
	s.qlog = qlogger{logger: s.Qlogger}
	s.control = newControlStreamPair(s.qlog, version)
	s.requestIDs = newRequestIDGenerator(conn.Perspective())
	s.peerIDs = newPeerRequestIDs(conn.Perspective())
	s.remote = newRemoteTrackIndex()
	s.prefixes = newPrefixRegistry()
	s.incomingSubs = map[uint64]*Subscription{}
	s.fetchReceivers = map[uint64]fetchReceiver{}
	s.pendingUni = newPendingStreams[pendingUniStream](s.MaxPendingStreams)
	s.pendingBidi = newPendingStreams[Stream](s.MaxPendingStreams)
	s.ctx, s.cancel = context.WithCancelCause(context.WithoutCancel(ctx))
	s.peerGoAway.toServer = conn.Perspective() == PerspectiveServer

	// Follow the caller's context without tying the session's lifetime to a
	// context that may be a short-lived handshake one.
	go func() {
		select {
		case <-ctx.Done():
			// Nothing to report the close to: the caller has already moved on.
			_ = s.closeWithError(SessionErrorNoError, "context cancelled")
		case <-s.ctx.Done():
		}
	}()

	go s.acceptUniStreams()
	go s.acceptBidiStreams()

	// A handshake that fails takes the connection with it. The close is
	// best-effort -- the caller is being told why by the returned error, and
	// there is nothing useful to do if the close itself cannot be delivered.
	setup, err := s.setupMessage()
	if err != nil {
		_ = s.closeWithError(SessionErrorInternal, err.Error())
		return err
	}
	if err := s.control.open(ctx, conn, setup); err != nil {
		_ = s.closeWithError(SessionErrorInternal, err.Error())
		return err
	}
	peerSetup, err := s.control.awaitPeerSetup(ctx)
	if err != nil {
		_ = s.closeWithError(SessionErrorProtocolViolation, err.Error())
		return err
	}
	if err := s.checkPeerSetup(peerSetup); err != nil {
		s.fail(err)
		return err
	}
	s.peerSetup = peerSetup
	s.established.Store(true)

	// The handshake is done, so anything held while it ran can be handled now.
	for _, held := range s.pendingUni.release() {
		go s.dispatchUniStream(held)
	}
	for _, stream := range s.pendingBidi.release() {
		go s.handleBidiStream(stream)
	}
	go s.readControlStream()
	go s.receiveDatagrams()
	return nil
}

// Version returns the draft this session speaks.
func (s *Session) Version() Version { return s.version }

// PeerPath returns the PATH Setup Option the client sent, and whether it sent
// one. Only a server can receive one: Run refuses it from a server or over
// WebTransport. A server that does not serve the path closes the session with
// SessionErrorInvalidPath (draft-18 Section 10.3.1.2, draft-22 Section 9.1.2).
func (s *Session) PeerPath() (string, bool) {
	if s.peerSetup == nil {
		return "", false
	}
	return s.peerSetup.Path()
}

// PeerAuthority returns the AUTHORITY Setup Option the client sent, and
// whether it sent one, on the same terms as PeerPath. A server that does not
// serve the authority closes the session with SessionErrorInvalidAuthority.
func (s *Session) PeerAuthority() (string, bool) {
	if s.peerSetup == nil {
		return "", false
	}
	return s.peerSetup.Authority()
}

// checkPeerSetup applies the rules on the peer's SETUP that depend on who
// sent it and over what: PATH and AUTHORITY come only from a client on native
// QUIC.
func (s *Session) checkPeerSetup(setup *wire2.Setup) error {
	err := wire2.ValidateSetup(setup,
		s.conn.Perspective() == PerspectiveServer, s.conn.Protocol() == ProtocolWebTransport)
	if err == nil {
		return nil
	}
	code := SessionErrorProtocolViolation
	var optionErr wire2.SetupOptionError
	if errors.As(err, &optionErr) {
		switch optionErr.Option {
		case wire2.SetupOptionPath:
			code = SessionErrorInvalidPath
		case wire2.SetupOptionAuthority:
			code = SessionErrorInvalidAuthority
		}
	}
	return ProtocolError{code: code, message: err.Error()}
}

// newRequest wraps the stream of a request, opened by either side, and counts
// it among the open requests until it ends. A stream this endpoint opened can
// receive GOAWAY from the peer answering the request.
func (s *Session) newRequest(stream Stream, outgoing bool) *requestStream {
	rs := newRequestStream(s.ctx, stream, s.qlog, s.version)
	rs.perspective = s.conn.Perspective()
	if outgoing {
		rs.goAway = newGoAwayNotice(rs.perspective)
	}
	s.openRequests.Add(1)
	context.AfterFunc(rs.ctx, func() { s.openRequests.Add(-1) })
	return rs
}

// Context is cancelled when the session ends. [context.Cause] says why.
func (s *Session) Context() context.Context { return s.ctx }

// Close ends the session, closing the underlying connection.
func (s *Session) Close(code SessionErrorCode, reason string) error {
	return s.closeWithError(code, reason)
}

func (s *Session) closeWithError(code SessionErrorCode, reason string) error {
	s.cancel(fmt.Errorf("session closed: %v: %v", code, reason))
	return s.conn.CloseWithError(uint64(code), reason)
}

// fail ends the session over a protocol error, using the error's own code
// where it carries one.
func (s *Session) fail(err error) {
	// Whether the close itself reaches the peer changes nothing: the session
	// is over either way, and there is no caller left to tell.
	var protocolErr ProtocolError
	if errors.As(err, &protocolErr) {
		_ = s.closeWithError(protocolErr.Code(), protocolErr.message)
		return
	}
	_ = s.closeWithError(SessionErrorProtocolViolation, err.Error())
}

// connectionLost ends the session after its connection went away underneath
// it: the peer closed it, or it timed out. There is nothing left to send on, so
// unlike fail it only records why. A handshake still waiting for the peer's
// SETUP is released with the same error rather than left to wait out its
// context.
func (s *Session) connectionLost(err error) {
	if s.ctx.Err() != nil {
		// The session ended first and closed the connection itself, which is
		// what made the accept fail. Its own cause stands.
		return
	}
	cause := fmt.Errorf("connection closed: %w", err)
	s.control.failRemote(cause)
	s.cancel(cause)
}

// setupMessage builds our SETUP. There is no version field: draft-17 removed
// it, and the version came from the ALPN before a byte of MOQT was written.
func (s *Session) setupMessage() (*wire2.Setup, error) {
	setup := &wire2.Setup{Options: wire2.KVPList{}}
	if s.Path != "" {
		if s.conn.Protocol() != ProtocolQUIC {
			return nil, errPathOverWebTransport
		}
		if s.conn.Perspective() != PerspectiveClient {
			return nil, errPathFromServer
		}
		setup.Options = append(setup.Options, wire2.PathOption(s.Path))
	}
	if s.Authority != "" {
		if s.conn.Protocol() != ProtocolQUIC {
			return nil, errAuthorityOverWebTransport
		}
		if s.conn.Perspective() != PerspectiveClient {
			return nil, errAuthorityFromServer
		}
		setup.Options = append(setup.Options, wire2.AuthorityOption(s.Authority))
	}
	if s.Implementation != "" {
		setup.Options = append(setup.Options, wire2.ImplementationOption(s.Implementation))
	}
	return setup, nil
}

// negotiatedVersion maps the negotiated protocol identifier to a version. For
// native QUIC that is the TLS ALPN; for WebTransport it is the subprotocol,
// which the connection reports through the same method.
func negotiatedVersion(conn Connection) (wire2.Version, error) {
	alpn := conn.NegotiatedALPN()
	version, ok := wire2.VersionFromALPN(alpn)
	if !ok {
		return 0, fmt.Errorf("%w: peer negotiated %q, this build speaks %v",
			errUnsupportedVersion, alpn, strings.Join(wire2.SupportedALPNs(), ", "))
	}
	return version, nil
}

// Subscribe opens a subscription to a track and waits for the publisher to
// answer it.
func (s *Session) Subscribe(ctx context.Context, namespace []string, track string, opts ...SubscribeOption) (*RemoteTrack, error) {
	msg := &wire2.Subscribe{
		RequestID:      s.requestIDs.nextID(),
		TrackNamespace: namespaceFields(namespace),
		TrackName:      []byte(track),
		Parameters:     wire2.Parameters{},
	}
	for _, opt := range opts {
		if err := opt(msg); err != nil {
			return nil, err
		}
	}
	forward, err := msg.Parameters.Forward()
	if err != nil {
		return nil, err
	}
	fillParams, hasFill := msg.Parameters.FillParameters()
	if hasFill && !s.version.AtLeast(wire2.Version22) {
		return nil, fmt.Errorf("%w: fill", ErrNotInThisDraft)
	}
	if err := checkRequest(s.version, msg); err != nil {
		return nil, err
	}

	stream, err := s.conn.OpenStreamSync(ctx)
	if err != nil {
		return nil, err
	}
	rs := s.newRequest(stream, true)
	rt := newRemoteTrack(s.ctx, rs, s, msg.RequestID, namespace, track)
	rt.paused = !forward
	rt.filter, rt.hasFilter = activeFilter(msg.Parameters.LocationFilter())
	rt.groupOrder, rt.hasGroupOrder, _ = msg.Parameters.GroupOrder()
	if hasFill {
		// Registered before the SUBSCRIBE goes out: the fill stream can
		// overtake the SUBSCRIBE_OK, and it names only the Request ID.
		rt.fill = newFillStream(rt, msg.RequestID, fillParams)
		rt.fills = append(rt.fills, rt.fill)
		s.registerFetchReceiver(msg.RequestID, rt.fill)
	}

	// The reader starts before the request goes out: the publisher may answer
	// the moment it has the bytes, and a response that arrived while we were
	// still setting up would have nobody to read it.
	go func() {
		if err := rt.run(); err != nil {
			s.failIfProtocolError(err)
		}
	}()

	// Data streams for this track wait for the answer from here on: they
	// may be meant for this subscription under an alias it does not know yet.
	s.remote.expect(rt)
	if err := rs.write(msg); err != nil {
		rs.cancel(StreamErrorInternal, err)
		return nil, err
	}
	if err := rt.awaitEstablished(ctx); err != nil {
		rs.cancel(StreamErrorCancelled, err)
		return nil, err
	}
	return rt, nil
}

// registerTrackAlias implements subscriberSession.
func (s *Session) registerTrackAlias(alias uint64, t *RemoteTrack) error {
	return s.remote.add(alias, t)
}

// nextRequestID implements subscriberSession.
func (s *Session) nextRequestID() uint64 { return s.requestIDs.nextID() }

// peerMaxRequestUpdates implements subscriberSession: the peer's
// MAX_REQUEST_UPDATES, 0 for no limit. Only draft-22 defines the option, and a
// draft-18 peer that sent one anyway is not bound by it, so neither are we.
func (s *Session) peerMaxRequestUpdates() uint64 {
	if s.peerSetup == nil || !s.version.AtLeast(wire2.Version22) {
		return 0
	}
	return s.peerSetup.MaxRequestUpdates()
}

// unregisterTrackAlias implements subscriberSession.
func (s *Session) unregisterTrackAlias(alias uint64, t *RemoteTrack) {
	s.remote.remove(alias, t)
}

// abandonTrackAlias implements subscriberSession.
func (s *Session) abandonTrackAlias(t *RemoteTrack) {
	s.remote.abandon(t)
}

// newTrackAlias implements publisherSession.
//
// Every subscription gets an alias of its own, also when it is to a track
// that another subscription on this session already receives. Two
// subscriptions to one track may share an alias (draft-22 Section 3.1.3), but
// each opens its own data streams, and a subscriber cannot tell which of two
// subscriptions sharing an alias a stream is for: it delivers the stream to
// both, and one that overtakes its own SUBSCRIBE_OK only to the older one.
func (s *Session) newTrackAlias() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	alias := s.nextTrackAlias
	s.nextTrackAlias++
	return alias
}

// registerSubscription implements publisherSession.
func (s *Session) registerSubscription(requestID uint64, sub *Subscription) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.incomingSubs[requestID] = sub
}

// unregisterSubscription implements publisherSession.
func (s *Session) unregisterSubscription(requestID uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.incomingSubs, requestID)
}

// subscriptionByRequestID implements fetchSession.
func (s *Session) subscriptionByRequestID(requestID uint64) (*Subscription, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sub, ok := s.incomingSubs[requestID]
	return sub, ok
}

// registerFetchReceiver implements fetchSession and subscriberSession.
func (s *Session) registerFetchReceiver(requestID uint64, r fetchReceiver) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fetchReceivers[requestID] = r
}

// unregisterFetchReceiver implements fetchSession and subscriberSession.
func (s *Session) unregisterFetchReceiver(requestID uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.fetchReceivers, requestID)
}

func (s *Session) fetchReceiverByRequestID(requestID uint64) (fetchReceiver, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.fetchReceivers[requestID]
	return r, ok
}

// fillHandler implements publisherSession.
func (s *Session) fillHandler() FillHandler { return s.FillHandler }

// priorityMapper implements publisherSession.
func (s *Session) priorityMapper() PriorityMapper {
	if s.PriorityMapper == nil {
		return DefaultPriorityMapper
	}
	return s.PriorityMapper
}

// openUniStream implements publisherSession.
func (s *Session) openUniStream(ctx context.Context) (SendStream, error) {
	return s.conn.OpenUniStreamSync(ctx)
}

// sendDatagram implements publisherSession.
func (s *Session) sendDatagram(b []byte) error {
	return s.conn.SendDatagram(b)
}

// pendingUniStream is a classified unidirectional stream waiting for the
// handshake to finish. The leading stream type has already been read, which is
// what makes the buffering possible at all: the control stream cannot be held
// back, since it is the very thing setup is waiting for.
type pendingUniStream struct {
	stream     ReceiveStream
	reader     *bufio.Reader
	streamType wire2.StreamType
	kind       wire2.UniStreamKind
}

// acceptUniStreams takes the peer's unidirectional streams: its control
// stream, subgroup and fetch data streams, and padding.
func (s *Session) acceptUniStreams() {
	for {
		stream, err := s.conn.AcceptUniStream(s.ctx)
		if err != nil {
			s.connectionLost(err)
			return
		}
		// Each stream is classified on its own goroutine, because reading its
		// type varint blocks and the accept loop must stay free for the
		// control stream behind it.
		go s.handleUniStream(stream)
	}
}

func (s *Session) handleUniStream(stream ReceiveStream) {
	reader := bufio.NewReader(stream)
	streamType, kind, err := wire2.ReadStreamType(reader)
	if err != nil {
		if errors.Is(err, io.EOF) {
			// A stream that carried nothing at all. Nothing to do and nothing
			// to complain about.
			return
		}
		s.headerFailed(stream, err)
		return
	}

	// The control stream is never buffered: setup completes only when it
	// arrives, so holding it would deadlock the handshake against itself.
	if kind == wire2.UniStreamControl {
		s.adoptControlStream(stream, reader)
		return
	}

	held, err := s.pendingUni.hold(pendingUniStream{
		stream:     stream,
		reader:     reader,
		streamType: streamType,
		kind:       kind,
	})
	if err != nil {
		// The buffer is full, which Section 3.3 lets us answer by resetting
		// the stream rather than buffering it.
		stream.Stop(uint32(StreamErrorExcessiveLoad))
		return
	}
	if held {
		return
	}
	s.dispatchUniStream(pendingUniStream{
		stream:     stream,
		reader:     reader,
		streamType: streamType,
		kind:       kind,
	})
}

func (s *Session) dispatchUniStream(u pendingUniStream) {
	switch u.kind {
	case wire2.UniStreamSubgroup:
		s.qlog.logStreamType(moqt.OwnerRemote, u.stream, moqt.StreamTypeSubgroupHeader)
		s.handleSubgroupStream(u.stream, u.reader, u.streamType)
	case wire2.UniStreamPadding:
		// Padding carries nothing. Read it away so the sender's flow control
		// is released, which is the only thing it wants; how the stream ends
		// is of no interest either way.
		_, _ = io.Copy(io.Discard, u.reader)
	case wire2.UniStreamFetch:
		s.qlog.logStreamType(moqt.OwnerRemote, u.stream, moqt.StreamTypeFetchHeader)
		s.handleFetchStream(u.stream, u.reader)
	}
}

func (s *Session) adoptControlStream(stream ReceiveStream, reader *bufio.Reader) {
	parser := wire2.NewControlMessageParserFromReader(reader, wire2.ScopeControl, s.version)
	if err := s.control.adoptRemote(stream, parser); err != nil {
		s.fail(err)
	}
}

// handleSubgroupStream routes one subgroup stream to the subscriptions it
// belongs to and delivers its Objects.
func (s *Session) handleSubgroupStream(stream ReceiveStream, reader *bufio.Reader, streamType wire2.StreamType) {
	header, err := wire2.ParseSubgroupHeader(streamType, reader)
	if err != nil {
		s.headerFailed(stream, err)
		return
	}

	ctx, cancel := context.WithTimeout(s.ctx, trackAliasWait)
	tracks, ok := s.remote.await(ctx, header.TrackAlias)
	cancel()
	if !ok {
		// An alias we have no subscription for. Section 11.4.2 lets us abandon
		// the stream rather than close the session: the publisher may simply
		// be slower to notice an unsubscribe than we were to send it.
		stream.Stop(uint32(StreamErrorCancelled))
		return
	}

	receiver := newSubgroupReceiver(stream, header, reader, tracks[0].defaultPriority(), s.qlog, s.version)
	receiver.reader.MaxObjectSize = s.maxObjectSize()
	err = receiver.receive(func(o *Object) error {
		for _, t := range tracks {
			if err := t.deliver(s.ctx, o); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		s.dataStreamFailed(stream, tracks[0].fullName(), err)
	}
	// The stream is over: deliver the end-of-subgroup marker (on sessions
	// that asked for one) and count the stream toward the PUBLISH_DONE
	// Stream Count that lets the subscription finish.
	for _, t := range tracks {
		t.subgroupStreamEnded(s.ctx, header, err, s.SubgroupEndEvents)
	}
}

// acceptBidiStreams takes the peer's request streams. Section 3.3 allows seven
// message types to open one, and a stream beginning with anything else is a
// PROTOCOL_VIOLATION.
func (s *Session) acceptBidiStreams() {
	for {
		stream, err := s.conn.AcceptStream(s.ctx)
		if err != nil {
			s.connectionLost(err)
			return
		}
		held, err := s.pendingBidi.hold(stream)
		if err != nil {
			stream.Reset(uint32(StreamErrorExcessiveLoad))
			stream.Stop(uint32(StreamErrorExcessiveLoad))
			continue
		}
		if held {
			continue
		}
		go s.handleBidiStream(stream)
	}
}

func (s *Session) handleBidiStream(stream Stream) {
	rs := s.newRequest(stream, false)
	msg, err := rs.readRequest()
	if err != nil {
		// A malformed request, or one that may not open a stream, ends the
		// session. A stream the peer finished or reset before its request
		// arrived is a request cancelled before it was made, which Section
		// 3.3.2 lets either side do at any time.
		var protocolErr ProtocolError
		if !errors.As(err, &protocolErr) {
			rs.cancel(StreamErrorCancelled, err)
			return
		}
		rs.cancel(StreamErrorInternal, err)
		s.fail(err)
		return
	}

	// Section 10.1: a Request ID with the wrong parity for its sender, or one
	// already used, closes the session. Checking it here covers all seven
	// request types at once, before any of them reaches a handler; the
	// REQUEST_UPDATEs that follow on the stream consume IDs too, and the
	// stream checks those as they arrive.
	if requestID, ok := wire2.RequestID(msg); ok {
		goingAway, err := s.admitRequest(requestID)
		if err != nil {
			rs.cancel(StreamErrorInternal, err)
			s.fail(err)
			return
		}
		if goingAway {
			// After our GOAWAY, draft-18 Section 10.4 requires refusing every
			// new request with GOING_AWAY, and draft-22 Section 9.2 allows
			// it. The peer is to make it on the session it moves to. Whether
			// the refusal reaches it changes nothing here.
			_ = rs.finish(&wire2.RequestError{
				ErrorCode:   uint64(RequestErrorGoingAway),
				ErrorReason: "going away",
			})
			rs.cancel(StreamErrorCancelled, errRefusedGoingAway)
			return
		}
	}
	rs.peerIDs = s.peerIDs

	switch m := msg.(type) {
	case *wire2.Subscribe:
		req := newSubscribeRequest(rs, s, m)
		if m.Parameters.HasRangeFilter() {
			// We advertise no MAX_FILTER_RANGES, so any Range Filter is over
			// the limit (draft-22 Section 3.3.2). The handler never sees it.
			_ = req.Reject(RequestErrorInvalidFilter, "range filters are not supported")
			return
		}
		if err := req.serve(s.SubscribeHandler); err != nil {
			s.failIfProtocolError(err)
		}

	case *wire2.Fetch:
		// A Joining FETCH names a subscription instead of a range, and
		// resolving it can fail in ways the draft gives specific codes for.
		// Doing it here rather than in the handler means the handler only ever
		// sees a request with a range.
		req, err := newFetchRequest(rs, s, m)
		if err != nil {
			var rangeErr *fetchRangeError
			if errors.As(err, &rangeErr) {
				_ = req.Reject(rangeErr.code, rangeErr.reason)
				return
			}
			rs.cancel(StreamErrorInternal, err)
			s.fail(err)
			return
		}
		if err := req.serve(s.FetchHandler); err != nil {
			s.failIfProtocolError(err)
		}

	case *wire2.TrackStatus:
		req := newTrackStatusRequest(rs, m)
		if err := req.serve(s.TrackStatusHandler); err != nil {
			s.failIfProtocolError(err)
		}

	case *wire2.PublishNamespace:
		req := newPublishNamespaceRequest(rs, m)
		if err := req.serve(s.PublishNamespaceHandler); err != nil {
			s.failIfProtocolError(err)
		}

	case *wire2.SubscribeNamespace:
		req := newSubscribeNamespaceRequest(rs, m)
		// The overlap rule is the library's to enforce, not the
		// application's: Sections 10.18 and 10.19 make an overlapping prefix a
		// REQUEST_ERROR rather than a decision. Reserving before the handler
		// sees the request is what keeps two overlapping requests arriving
		// together from both passing.
		if !s.prefixes.reserve(req.Prefix()) {
			_ = req.Reject(RequestErrorPrefixOverlap, "prefix overlaps an established namespace subscription")
			return
		}
		defer s.prefixes.release(req.Prefix())
		if err := req.serve(s.SubscribeNamespaceHandler); err != nil {
			s.failIfProtocolError(err)
		}

	default:
		// A request type this build does not implement. The codepoint is known
		// -- an unknown one would have failed in readRequest -- so the answer
		// is NOT_SUPPORTED rather than closing the session.
		err := rs.finish(&wire2.RequestError{
			ErrorCode:   uint64(RequestErrorNotSupported),
			ErrorReason: fmt.Sprintf("%v is not supported", msg.Type()),
		})
		rs.cancel(StreamErrorCancelled, errRequestTypeNotSupported)
		if err != nil {
			return
		}
	}
}

// readControlStream reads what follows SETUP on the peer's control stream.
// Only GOAWAY belongs there.
func (s *Session) readControlStream() {
	for {
		msg, err := s.control.read()
		if err != nil {
			s.controlStreamFailed(err)
			return
		}
		goAway, ok := msg.(*wire2.GoAwayCtrl)
		if !ok {
			s.fail(errUnexpectedMessageOnControlStream)
			return
		}
		if err := s.receivedGoAway(goAway); err != nil {
			s.fail(err)
			return
		}
	}
}

// controlStreamResetGrace is how long a failed read on the peer's control
// stream waits for the connection to be reported closed before it is taken
// for a reset; see controlStreamFailed.
const controlStreamResetGrace = time.Second

// controlStreamFailed ends the session when the peer's control stream stops
// delivering messages. Section 3.3 forbids ending a control stream for the
// life of the session, by FIN or by reset, and a message that cannot be
// parsed is a PROTOCOL_VIOLATION there as anywhere.
//
// A read also fails when the connection goes away, which is no fault of the
// stream, and the accept loops record why. The transport fails its streams
// before it reports the connection closed, so a failure that is neither a FIN
// nor a malformed message waits for that report, briefly, before it is taken
// for a reset.
func (s *Session) controlStreamFailed(err error) {
	var malformed *wire2.MalformedError
	switch {
	case errors.Is(err, io.EOF):
		err = errControlStreamClosed
	case errors.As(err, &malformed):
		err = ProtocolError{code: SessionErrorProtocolViolation, message: err.Error()}
	default:
		timer := time.NewTimer(controlStreamResetGrace)
		defer timer.Stop()
		select {
		case <-s.ctx.Done():
			return
		case <-s.conn.Context().Done():
			return
		case <-timer.C:
		}
		err = errControlStreamReset
	}
	if s.ctx.Err() != nil {
		// The session ended first, which is what failed the read.
		return
	}
	s.fail(err)
}

// receiveDatagrams delivers Objects sent with Object Forwarding Preference =
// Datagram.
func (s *Session) receiveDatagrams() {
	for {
		data, err := s.conn.ReceiveDatagram(s.ctx)
		if err != nil {
			return
		}
		if wire2.IsPaddingDatagram(data) {
			// Section 11.5.2: the receiver MUST discard it.
			continue
		}
		datagram, err := wire2.ParseObjectDatagram(data, s.version)
		var malformedTrack *wire2.MalformedTrackError
		if errors.As(err, &malformedTrack) {
			if tracks, ok := s.remote.lookup(datagram.TrackAlias); ok {
				s.trackMalformed(tracks[0].fullName(), err)
			}
			continue
		}
		if err != nil {
			s.fail(err)
			return
		}
		s.qlog.logDatagram(moqt.ObjectDatagramEventparsed, datagram)

		// Unlike a subgroup stream there is nothing to hold open here, so a
		// datagram for an alias we do not know is dropped rather than waited
		// on. Section 11.3 allows exactly that. Waiting would also hold up
		// every datagram behind it.
		tracks, ok := s.remote.lookup(datagram.TrackAlias)
		if !ok {
			continue
		}
		priority := datagram.Priority
		if datagram.DefaultPriority {
			priority = tracks[0].defaultPriority()
		}
		object := &Object{
			GroupID:              datagram.GroupID,
			ObjectID:             datagram.ObjectID,
			ForwardingPreference: ObjectForwardingPreferenceDatagram,
			Priority:             priority,
			Properties:           datagram.Properties,
			Status:               datagram.Status,
			Payload:              datagram.Payload,
			EndOfGroup:           datagram.EndOfGroup,
		}
		for _, t := range tracks {
			if err := t.deliver(s.ctx, object); err != nil {
				break
			}
		}
	}
}

// headerFailed handles a unidirectional stream whose header could not be
// read. A malformed header ends the session with a PROTOCOL_VIOLATION. A
// stream that failed underneath it costs only that stream: a publisher may
// reset a data stream before its header has arrived, and a draft-22
// publisher refusing a fill opens the stream and resets it straight away.
func (s *Session) headerFailed(stream ReceiveStream, err error) {
	var malformed *wire2.MalformedHeaderError
	if errors.As(err, &malformed) {
		s.fail(err)
		return
	}
	stream.Stop(uint32(StreamErrorCancelled))
}

// failIfProtocolError closes the session for errors that require it and lets
// everything else stay local to the request it happened on.
func (s *Session) failIfProtocolError(err error) {
	var protocolErr ProtocolError
	if errors.As(err, &protocolErr) {
		s.fail(err)
	}
}

// maxObjectSize is the MaxObjectSize the data stream readers apply. Zero
// leaves the choice to wire2.DefaultMaxObjectSize.
func (s *Session) maxObjectSize() uint64 {
	return uint64(max(s.MaxObjectSize, 0))
}

// dataStreamFailed handles a subgroup or fetch stream whose Objects could not
// all be read. A malformed Object is a PROTOCOL_VIOLATION (Section 11.4) and
// ends the session. One over MaxObjectSize stops the stream with
// EXCESSIVE_LOAD, so the peer stops sending the rest of it: the limit is ours
// rather than the draft's, so the stream goes and the session stays. An Object
// that makes its Track malformed ends what this endpoint has asked for of the
// Track named fullName. A stream that failed underneath, a reset say, costs
// only itself.
func (s *Session) dataStreamFailed(stream ReceiveStream, fullName string, err error) {
	var malformed *wire2.MalformedObjectError
	var malformedTrack *wire2.MalformedTrackError
	switch {
	case errors.As(err, &malformedTrack):
		stream.Stop(uint32(StreamErrorMalformedTrack))
		s.trackMalformed(fullName, err)
	case errors.As(err, &malformed):
		s.fail(ProtocolError{code: SessionErrorProtocolViolation, message: err.Error()})
	case errors.Is(err, wire2.ErrObjectTooLarge):
		stream.Stop(uint32(StreamErrorExcessiveLoad))
	default:
		s.failIfProtocolError(err)
	}
}

// trackMalformed cancels every subscription and fetch this endpoint has for the
// Track named fullName, as draft-18 Section 2.4.2 and draft-22 Section 12.1
// require when the Track turns out to be malformed. The rest of the session is
// not affected.
func (s *Session) trackMalformed(fullName string, err error) {
	// The parser's error is deliberately not wrapped: the Track's other data
	// streams fail with this cause, and must not be taken for new violations.
	cause := fmt.Errorf("%w: %v", ErrMalformedTrack, err)

	s.mu.Lock()
	var fetches []*FetchStream
	for _, r := range s.fetchReceivers {
		// A fill ends with its subscription.
		if f, ok := r.(*FetchStream); ok && f.fullName() == fullName {
			fetches = append(fetches, f)
		}
	}
	s.mu.Unlock()

	for _, t := range s.remote.named(fullName) {
		t.end(StreamErrorMalformedTrack, cause)
	}
	for _, f := range fetches {
		// First, so that the read this stops cannot become the cause.
		f.cancelCtx(cause)
		f.cancel(StreamErrorMalformedTrack, cause)
	}
}

// ErrMalformedTrack is why a subscription or fetch ended when the publisher
// sent an Object that the Track cannot have, such as one with a Property that
// is only allowed on a Track.
var ErrMalformedTrack = errors.New("malformed track")

func namespaceFields(namespace []string) [][]byte {
	fields := make([][]byte, len(namespace))
	for i, f := range namespace {
		fields[i] = []byte(f)
	}
	return fields
}

var (
	errSessionAlreadyRunning = errors.New("session is already running")
	errUnsupportedVersion    = errors.New("unsupported MOQT version")
	errPathOverWebTransport  = errors.New("the PATH setup option is for native QUIC only")
	errPathFromServer        = errors.New("only a client may send the PATH setup option")

	errAuthorityOverWebTransport = errors.New("the AUTHORITY setup option is for native QUIC only")
	errAuthorityFromServer       = errors.New("only a client may send the AUTHORITY setup option")

	errRequestTypeNotSupported = errors.New("request type is not supported")

	errControlStreamClosed = ProtocolError{
		code:    SessionErrorProtocolViolation,
		message: "peer closed its control stream",
	}

	errControlStreamReset = ProtocolError{
		code:    SessionErrorProtocolViolation,
		message: "peer reset its control stream",
	}

	errUnexpectedMessageOnControlStream = ProtocolError{
		code:    SessionErrorProtocolViolation,
		message: "unexpected message type on the control stream",
	}
)
