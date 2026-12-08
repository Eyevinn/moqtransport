package quicmoq

import (
	"context"

	"github.com/Eyevinn/moqtransport"
	"github.com/quic-go/quic-go"
)

type connection struct {
	connection  *quic.Conn
	perspective moqtransport.Perspective
}

func NewServer(conn *quic.Conn) moqtransport.Connection {
	return New(conn, moqtransport.PerspectiveServer)
}

func NewClient(conn *quic.Conn) moqtransport.Connection {
	return New(conn, moqtransport.PerspectiveClient)
}

func New(conn *quic.Conn, perspective moqtransport.Perspective) moqtransport.Connection {
	return &connection{conn, perspective}
}

func (c *connection) AcceptStream(ctx context.Context) (moqtransport.Stream, error) {
	s, err := c.connection.AcceptStream(ctx)
	if err != nil {
		return nil, err
	}
	// Let the peer open a new stream once this one completes, as it may by
	// default. A listener shared with WebTransport must set
	// quic.Config.RequireStreamCreditRelease, and without this call each
	// accepted stream would then count towards the peer's limit for good.
	// Without that option the call has no effect.
	s.ReleaseStreamCredit()
	return &Stream{
		stream: s,
	}, nil
}

func (c *connection) AcceptUniStream(ctx context.Context) (moqtransport.ReceiveStream, error) {
	s, err := c.connection.AcceptUniStream(ctx)
	if err != nil {
		return nil, err
	}
	s.ReleaseStreamCredit() // see AcceptStream
	return &ReceiveStream{
		stream: s,
	}, nil
}

func (c *connection) OpenStream() (moqtransport.Stream, error) {
	s, err := c.connection.OpenStream()
	if err != nil {
		return nil, err
	}
	return &Stream{
		stream: s,
	}, nil
}

func (c *connection) OpenStreamSync(ctx context.Context) (moqtransport.Stream, error) {
	s, err := c.connection.OpenStreamSync(ctx)
	if err != nil {
		return nil, err
	}
	return &Stream{
		stream: s,
	}, nil
}

func (c *connection) OpenUniStream() (moqtransport.SendStream, error) {
	s, err := c.connection.OpenUniStream()
	if err != nil {
		return nil, err
	}
	return &SendStream{
		stream: s,
	}, nil
}

func (c *connection) OpenUniStreamSync(ctx context.Context) (moqtransport.SendStream, error) {
	s, err := c.connection.OpenUniStreamSync(ctx)
	if err != nil {
		return nil, err
	}
	return &SendStream{
		stream: s,
	}, nil
}

func (c *connection) SendDatagram(b []byte) error {
	return c.connection.SendDatagram(b)
}

func (c *connection) ReceiveDatagram(ctx context.Context) ([]byte, error) {
	return c.connection.ReceiveDatagram(ctx)
}

func (c *connection) CloseWithError(e uint64, msg string) error {
	return c.connection.CloseWithError(quic.ApplicationErrorCode(e), msg)
}

func (c *connection) Context() context.Context {
	return c.connection.Context()
}

func (c *connection) Protocol() moqtransport.Protocol {
	return moqtransport.ProtocolQUIC
}

func (c *connection) Perspective() moqtransport.Perspective {
	return c.perspective
}

func (c *connection) NegotiatedALPN() string {
	return c.connection.ConnectionState().TLS.NegotiatedProtocol
}
