package moqtransport

import (
	"context"
	"math"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Eyevinn/locmaf/vi64"
	"github.com/Eyevinn/moqtransport/internal/wire2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// awaitClosed waits for s to close with code.
func awaitClosed(t *testing.T, s *Session, code SessionErrorCode) {
	t.Helper()
	select {
	case <-s.Context().Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the session did not close")
	}
	assert.ErrorContains(t, context.Cause(s.Context()), code.String())
}

// Section 3.3: a control stream must not be closed for the life of the
// session, and a reset closes it as surely as a FIN does.
func TestControlStreamResetClosesTheSession(t *testing.T) {
	forEachVersion(t, func(t *testing.T, version wire2.Version) {
		client, server := &Session{}, &Session{}
		runSessionsVersion(t, version, client, server)

		client.control.local.Reset(uint32(StreamErrorInternal))
		awaitViolation(t, server, "reset its control stream")
	})
}

// Whatever follows SETUP on the control stream is read as a control message,
// and one that is malformed or does not belong there closes the session.
func TestBadMessageOnTheControlStream(t *testing.T) {
	for name, raw := range map[string]func(wire2.Version) []byte{
		// SUBSCRIBE opens a request stream of its own.
		"request message": func(version wire2.Version) []byte {
			buf, _ := wire2.AppendControlMessage(nil, &wire2.Subscribe{
				RequestID: 0, TrackNamespace: [][]byte{[]byte("ns")}, TrackName: []byte("t"),
				Parameters: wire2.Parameters{},
			}, version)
			return buf
		},
		// A GOAWAY whose New Session URI Length runs past its body.
		"malformed GOAWAY": func(wire2.Version) []byte { return []byte{0x10, 0x00, 0x03, 0xFF, 0xFF, 0xFF} },
	} {
		t.Run(name, func(t *testing.T) {
			forEachVersion(t, func(t *testing.T, version wire2.Version) {
				client, server := &Session{}, &Session{}
				runSessionsVersion(t, version, client, server)

				_, err := client.control.local.Write(raw(version))
				require.NoError(t, err)
				awaitClosed(t, server, SessionErrorProtocolViolation)
			})
		})
	}
}

// The connection closing underneath the control stream is not the peer
// resetting it: the session ends with the connection's own cause.
func TestControlStreamFailsWithTheConnection(t *testing.T) {
	forEachVersion(t, func(t *testing.T, version wire2.Version) {
		client, server := &Session{}, &Session{}
		runSessionsVersion(t, version, client, server)

		require.NoError(t, client.Close(SessionErrorNoError, "bye"))
		synctest.Wait()
		time.Sleep(2 * controlStreamResetGrace)
		require.Error(t, server.Context().Err())
		assert.ErrorContains(t, context.Cause(server.Context()), "connection closed")
	})
}

// Section 11.5: padding is discarded, on a stream and in a datagram alike.
func TestPaddingIsDiscarded(t *testing.T) {
	forEachVersion(t, func(t *testing.T, version wire2.Version) {
		client, server := &Session{}, &Session{}
		runSessionsVersion(t, version, client, server)

		stream, err := client.conn.OpenUniStreamSync(context.Background())
		require.NoError(t, err)
		_, err = stream.Write(append(vi64.Append(nil, uint64(wire2.StreamTypePadding)), make([]byte, 100)...))
		require.NoError(t, err)
		require.NoError(t, stream.Close())

		datagram := append(vi64.Append(nil, wire2.DatagramTypePadding), make([]byte, 20)...)
		require.NoError(t, client.conn.SendDatagram(datagram))

		synctest.Wait()
		assert.NoError(t, server.Context().Err())
	})
}

// PATH and AUTHORITY come only from a client, and a server that sends either
// has the session closed with the option's own code.
func TestSetupOptionFromAServer(t *testing.T) {
	for name, tc := range map[string]struct {
		option wire2.KeyValuePair
		code   SessionErrorCode
	}{
		"PATH":      {wire2.PathOption("/live"), SessionErrorInvalidPath},
		"AUTHORITY": {wire2.AuthorityOption("example.com"), SessionErrorInvalidAuthority},
	} {
		t.Run(name, func(t *testing.T) {
			forEachVersion(t, func(t *testing.T, version wire2.Version) {
				clientConn, serverConn := newMemConnPair(version.ALPN())
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()

				// A server that writes its SETUP by hand, since Run would
				// refuse to send either option.
				go func() {
					stream, err := serverConn.OpenUniStreamSync(ctx)
					if err != nil {
						return
					}
					buf, _ := wire2.AppendControlMessage(nil, &wire2.Setup{Options: wire2.KVPList{tc.option}}, version)
					_, _ = stream.Write(buf)
				}()

				client := &Session{}
				err := client.Run(ctx, clientConn)
				var protocolErr ProtocolError
				require.ErrorAs(t, err, &protocolErr)
				assert.Equal(t, tc.code, protocolErr.Code())
				awaitClosed(t, client, tc.code)
			})
		})
	}
}

// webTransportConn is a memConn that says it runs over WebTransport.
type webTransportConn struct{ *memConn }

func (webTransportConn) Protocol() Protocol { return ProtocolWebTransport }

// Run refuses to send a PATH or AUTHORITY the peer would close the session
// for, and says so locally.
func TestSetupOptionRefusedLocally(t *testing.T) {
	for name, tc := range map[string]struct {
		session      *Session
		server       bool
		webTransport bool
		want         error
	}{
		"PATH over WebTransport":      {session: &Session{Path: "/live"}, webTransport: true, want: errPathOverWebTransport},
		"PATH from server":            {session: &Session{Path: "/live"}, server: true, want: errPathFromServer},
		"AUTHORITY over WebTransport": {session: &Session{Authority: "example.com"}, webTransport: true, want: errAuthorityOverWebTransport},
		"AUTHORITY from server":       {session: &Session{Authority: "example.com"}, server: true, want: errAuthorityFromServer},
	} {
		t.Run(name, func(t *testing.T) {
			client, server := newMemConnPair(wire2.Version22.ALPN())
			end := client
			if tc.server {
				end = server
			}
			var conn Connection = end
			if tc.webTransport {
				conn = webTransportConn{end}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			assert.ErrorIs(t, tc.session.Run(ctx, conn), tc.want)
		})
	}
}

// A server reads the PATH and AUTHORITY its client sent.
func TestPeerPathAndAuthority(t *testing.T) {
	forEachVersion(t, func(t *testing.T, version wire2.Version) {
		client := &Session{Path: "/live?x=1", Authority: "example.com:443"}
		server := &Session{}
		runSessionsVersion(t, version, client, server)

		path, ok := server.PeerPath()
		assert.True(t, ok)
		assert.Equal(t, "/live?x=1", path)
		authority, ok := server.PeerAuthority()
		assert.True(t, ok)
		assert.Equal(t, "example.com:443", authority)

		_, ok = client.PeerPath()
		assert.False(t, ok)
	})
}

// A parameter value outside its defined range closes the session before the
// request reaches a handler, rather than leaving it unanswered.
func TestSubscribeWithAnInvalidParameterValue(t *testing.T) {
	for name, param := range map[string]wire2.Parameter{
		"FORWARD":     wire2.Uint8Parameter(wire2.ParamForward, 2),
		"GROUP_ORDER": wire2.Uint8Parameter(wire2.ParamGroupOrder, 3),
	} {
		t.Run(name, func(t *testing.T) {
			forEachVersion(t, func(t *testing.T, version wire2.Version) {
				handled := false
				server := &Session{SubscribeHandler: SubscribeHandlerFunc(func(r *SubscribeRequest) {
					handled = true
					_, _ = r.Accept()
				})}
				client := &Session{}
				runSessionsVersion(t, version, client, server)

				stream, err := client.conn.OpenStreamSync(context.Background())
				require.NoError(t, err)
				buf, err := wire2.AppendControlMessage(nil, &wire2.Subscribe{
					RequestID: client.nextRequestID(), TrackNamespace: [][]byte{[]byte("ns")}, TrackName: []byte("t"),
					Parameters: wire2.Parameters{param},
				}, version)
				require.NoError(t, err)
				_, err = stream.Write(buf)
				require.NoError(t, err)

				awaitViolation(t, server, "invalid value")
				assert.False(t, handled)
			})
		})
	}
}

// subscribeWithRawSubgroup establishes a subscription and opens a subgroup
// stream for it by hand, header written, so that a test can follow the header
// with Objects the library would refuse to write.
func subscribeWithRawSubgroup(t *testing.T, version wire2.Version) (client *Session, track *RemoteTrack, stream SendStream) {
	t.Helper()
	accepted := make(chan *Subscription, 1)
	server := &Session{SubscribeHandler: SubscribeHandlerFunc(func(r *SubscribeRequest) {
		if sub, err := r.Accept(); err == nil {
			accepted <- sub
		}
	})}
	client = &Session{}
	runSessionsVersion(t, version, client, server)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	track, err := client.Subscribe(ctx, []string{"ns"}, "t")
	require.NoError(t, err)
	sub := <-accepted

	stream, err = server.conn.OpenUniStreamSync(ctx)
	require.NoError(t, err)
	header, err := wire2.AppendSubgroupHeader(nil, &wire2.SubgroupHeader{
		TrackAlias: sub.TrackAlias(), GroupID: 1, SubgroupIDMode: wire2.SubgroupIDZero, DefaultPriority: true,
	})
	require.NoError(t, err)
	_, err = stream.Write(header)
	require.NoError(t, err)
	return client, track, stream
}

// An Object that cannot be parsed is a PROTOCOL_VIOLATION (Section 11.4),
// not merely the end of its stream.
func TestMalformedSubgroupObjectClosesTheSession(t *testing.T) {
	object := func(delta, length uint64, rest ...byte) []byte {
		return append(vi64.Append(vi64.Append(nil, delta), length), rest...)
	}
	for name, tc := range map[string]struct {
		objects []byte
		fin     bool
	}{
		// The first Object is 2^64-1, so the next one has no ID.
		"object ID overflow": {objects: append(object(math.MaxUint64, 1, 'a'), object(0, 1, 'b')...)},
		// A zero-length Object whose status is none of the three defined.
		"invalid status": {objects: object(0, 0, 99)},
		// Ten bytes of payload promised, three sent, then FIN.
		"truncated object": {objects: object(0, 10, 'a', 'b', 'c'), fin: true},
		// The first byte of a two-byte Object ID Delta, then FIN.
		"truncated object ID": {objects: []byte{0x80}, fin: true},
	} {
		t.Run(name, func(t *testing.T) {
			forEachVersion(t, func(t *testing.T, version wire2.Version) {
				client, _, stream := subscribeWithRawSubgroup(t, version)
				_, err := stream.Write(tc.objects)
				require.NoError(t, err)
				if tc.fin {
					require.NoError(t, stream.Close())
				}
				awaitViolation(t, client, "malformed object")
			})
		})
	}
}

// A subgroup stream reset part-way through an Object costs only the stream.
func TestSubgroupResetInsideAnObject(t *testing.T) {
	forEachVersion(t, func(t *testing.T, version wire2.Version) {
		client, _, stream := subscribeWithRawSubgroup(t, version)
		_, err := stream.Write(append(vi64.Append(vi64.Append(nil, 0), 10), 'a', 'b'))
		require.NoError(t, err)
		stream.Reset(uint32(StreamErrorCancelled))
		synctest.Wait()
		assert.NoError(t, client.Context().Err())
	})
}

// A FETCH response record that cannot be parsed closes the session too.
func TestMalformedFetchObjectClosesTheSession(t *testing.T) {
	for name, record := range map[string][]byte{
		// The first record has no prior Object to take a Group from.
		"no group delta first": vi64.Append(nil, 0x04),
		// Serialization Flags with nothing after them, then FIN.
		"truncated record": vi64.Append(nil, 0x0C),
		// The first byte of two-byte Serialization Flags, then FIN.
		"truncated flags": {0x80},
	} {
		t.Run(name, func(t *testing.T) {
			forEachVersion(t, func(t *testing.T, version wire2.Version) {
				var server *Session
				server = &Session{FetchHandler: FetchHandlerFunc(func(r *FetchRequest) {
					stream, err := server.conn.OpenUniStreamSync(r.Context())
					if err != nil {
						return
					}
					_, _ = stream.Write(append(wire2.AppendFetchHeader(nil, r.RequestID()), record...))
					_ = stream.Close()
					_ = r.write(&wire2.FetchOk{EndLocation: wire2.Location{Group: 5}, Parameters: wire2.Parameters{}})
				})}
				client := &Session{}
				runSessionsVersion(t, version, client, server)

				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_, _ = client.Fetch(ctx, []string{"ns"}, "t", AbsoluteRange(Location{Group: 1}, Location{Group: 5}))
				awaitViolation(t, client, "malformed object")
			})
		})
	}
}
