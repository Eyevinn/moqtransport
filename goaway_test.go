package moqtransport

import (
	"context"
	"errors"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Eyevinn/moqtransport/internal/wire2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A server's GOAWAY reaches the client as a notice, and neither session ends
// because of it.
func TestGoAwayOnTheControlStream(t *testing.T) {
	forEachVersion(t, func(t *testing.T, version wire2.Version) {
		client, server := &Session{}, &Session{}
		runSessionsVersion(t, version, client, server)

		_, received := client.PeerGoAway()
		assert.False(t, received)

		require.NoError(t, server.GoAway("moqt://relay.example.com/live", 30*time.Second))
		<-client.PeerGoingAway()
		goAway, received := client.PeerGoAway()
		assert.True(t, received)
		assert.Equal(t, GoAway{NewSessionURI: "moqt://relay.example.com/live", Timeout: 30 * time.Second}, goAway)

		synctest.Wait()
		assert.NoError(t, client.Context().Err())
		assert.NoError(t, server.Context().Err())
		assert.ErrorIs(t, server.GoAway("", 0), ErrGoAwaySent)
	})
}

// A GOAWAY that could not be sent does not count as sent: the peer's requests
// are still served, and GoAway can be called again.
func TestGoAwayDuringTheHandshake(t *testing.T) {
	forEachVersion(t, func(t *testing.T, version wire2.Version) {
		server := &Session{SubscribeHandler: SubscribeHandlerFunc(func(r *SubscribeRequest) { _, _ = r.Accept() })}
		client := &Session{}
		clientConn, serverConn := newMemConnPair(version.ALPN())
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		errs := make(chan error, 2)
		go func() { errs <- server.Run(ctx, serverConn) }()
		synctest.Wait() // The server has sent its SETUP and waits for the client's.
		assert.ErrorIs(t, server.GoAway("", 0), errSessionNotRunning)

		go func() { errs <- client.Run(ctx, clientConn) }()
		require.NoError(t, <-errs)
		require.NoError(t, <-errs)
		defer func() { _ = client.Close(SessionErrorNoError, "test over") }()

		_, err := client.Subscribe(ctx, []string{"ns"}, "t")
		require.NoError(t, err)
		require.NoError(t, server.GoAway("", 0))
		<-client.PeerGoingAway()
	})
}

// failingWrites is a SendStream whose writes fail.
type failingWrites struct{ SendStream }

func (failingWrites) Write([]byte) (int, error) { return 0, errors.New("write failed") }

func TestGoAwayWriteFails(t *testing.T) {
	forEachVersion(t, func(t *testing.T, version wire2.Version) {
		client, server := &Session{}, &Session{}
		runSessionsVersion(t, version, client, server)

		local := server.control.local
		server.control.local = failingWrites{local}
		assert.ErrorContains(t, server.GoAway("", 0), "write failed")
		goingAway, err := server.admitRequest(0)
		require.NoError(t, err)
		assert.False(t, goingAway)

		server.control.local = local
		assert.NoError(t, server.GoAway("", 0))
	})
}

// A client may send GOAWAY too, but without a New Session URI: clients cannot
// tell servers where to connect.
func TestGoAwayFromAClient(t *testing.T) {
	forEachVersion(t, func(t *testing.T, version wire2.Version) {
		client, server := &Session{}, &Session{}
		runSessionsVersion(t, version, client, server)

		assert.ErrorIs(t, client.GoAway("moqt://elsewhere/", 0), errGoAwayURIFromClient)
		require.NoError(t, client.GoAway("", 0))
		<-server.PeerGoingAway()
		synctest.Wait()
		assert.NoError(t, server.Context().Err())
	})
}

// What both drafts make a PROTOCOL_VIOLATION about a GOAWAY on the control
// stream: a second one, and one that gives a server a New Session URI.
func TestGoAwayViolationsOnTheControlStream(t *testing.T) {
	for name, tc := range map[string]struct {
		messages []*wire2.GoAwayCtrl
		want     string
	}{
		// The Request ID is the server's, so odd, for draft-18.
		"second GOAWAY": {[]*wire2.GoAwayCtrl{{RequestID: 1}, {RequestID: 1}}, "second GOAWAY"},
		"URI to server": {[]*wire2.GoAwayCtrl{{NewSessionURI: "moqt://x/", RequestID: 1}}, "New Session URI"},
	} {
		t.Run(name, func(t *testing.T) {
			forEachVersion(t, func(t *testing.T, version wire2.Version) {
				client, server := &Session{}, &Session{}
				runSessionsVersion(t, version, client, server)

				for _, msg := range tc.messages {
					require.NoError(t, client.control.write(msg))
				}
				awaitViolation(t, server, tc.want)
			})
		})
	}
}

// A draft-18 GOAWAY names one of the receiver's Request IDs, and the wrong
// parity for it is INVALID_REQUEST_ID.
func TestGoAwayRequestIDParity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, server := &Session{}, &Session{}
		runSessionsVersion(t, wire2.Version18, client, server)

		// Even is a client's, and this one goes to the server.
		require.NoError(t, client.control.write(&wire2.GoAwayCtrl{RequestID: 2}))
		awaitClosed(t, server, SessionErrorInvalidRequestID)
	})
}

// After its GOAWAY a server refuses new requests with GOING_AWAY, and the
// ones already open carry on.
func TestGoAwayRefusesNewRequests(t *testing.T) {
	forEachVersion(t, func(t *testing.T, version wire2.Version) {
		accepted := make(chan *Subscription, 2)
		server := &Session{SubscribeHandler: SubscribeHandlerFunc(func(r *SubscribeRequest) {
			if sub, err := r.Accept(); err == nil {
				accepted <- sub
			}
		})}
		client := &Session{}
		runSessionsVersion(t, version, client, server)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		track, err := client.Subscribe(ctx, []string{"ns"}, "before")
		require.NoError(t, err)
		sub := <-accepted

		require.NoError(t, server.GoAway("", 0))
		<-client.PeerGoingAway()

		_, err = client.Subscribe(ctx, []string{"ns"}, "after")
		var reqErr *RequestError
		require.ErrorAs(t, err, &reqErr)
		assert.Equal(t, RequestErrorGoingAway, reqErr.Code)
		assert.Empty(t, accepted, "the handler never saw the refused request")

		subgroup, err := sub.OpenSubgroup(0, 0, 0)
		require.NoError(t, err)
		_, err = subgroup.WriteObject(0, []byte("still here"))
		require.NoError(t, err)
		object, err := track.ReadObject(ctx)
		require.NoError(t, err)
		assert.Equal(t, []byte("still here"), object.Payload)
	})
}

// Once the timeout a GOAWAY announced has passed, the session is closed:
// with GOAWAY_TIMEOUT when the peer left requests open, and with NO_ERROR
// when it did not.
func TestGoAwayTimeout(t *testing.T) {
	for name, tc := range map[string]struct {
		subscribe bool
		code      SessionErrorCode
	}{
		"requests open": {subscribe: true, code: SessionErrorGoAwayTimeout},
		"nothing open":  {subscribe: false, code: SessionErrorNoError},
	} {
		t.Run(name, func(t *testing.T) {
			forEachVersion(t, func(t *testing.T, version wire2.Version) {
				server := &Session{SubscribeHandler: SubscribeHandlerFunc(func(r *SubscribeRequest) {
					_, _ = r.Accept()
				})}
				client := &Session{}
				runSessionsVersion(t, version, client, server)

				if tc.subscribe {
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					_, err := client.Subscribe(ctx, []string{"ns"}, "t")
					require.NoError(t, err)
				}

				start := time.Now()
				require.NoError(t, server.GoAway("", 2*time.Second))
				<-server.Context().Done()
				assert.Equal(t, 2*time.Second, time.Since(start))
				assert.ErrorContains(t, context.Cause(server.Context()), tc.code.String())
			})
		})
	}
}

// A request that ends before the timeout stops counting as open.
func TestGoAwayTimeoutAfterTheRequestsEnded(t *testing.T) {
	forEachVersion(t, func(t *testing.T, version wire2.Version) {
		server := &Session{SubscribeHandler: SubscribeHandlerFunc(func(r *SubscribeRequest) {
			_, _ = r.Accept()
		})}
		client := &Session{}
		runSessionsVersion(t, version, client, server)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		track, err := client.Subscribe(ctx, []string{"ns"}, "t")
		require.NoError(t, err)

		require.NoError(t, server.GoAway("", 2*time.Second))
		<-client.PeerGoingAway()
		require.NoError(t, track.Close())

		<-server.Context().Done()
		assert.ErrorContains(t, context.Cause(server.Context()), SessionErrorNoError.String())
	})
}

// A FETCH ends when its response does, closed or reset, even if the client
// leaves its half of the request stream open. On draft-22 the client is told
// with a FIN (Section 6.4.2.2); draft-18 gives a FIN there no meaning, so none
// is sent.
func TestServedFetchIsNotAnOpenRequest(t *testing.T) {
	for name, end := range map[string]func(*FetchResponse){
		"closed": func(r *FetchResponse) { _ = r.Close() },
		"reset":  func(r *FetchResponse) { r.Reset(StreamErrorInternal) },
	} {
		t.Run(name, func(t *testing.T) {
			forEachVersion(t, func(t *testing.T, version wire2.Version) {
				requests := make(chan *FetchRequest, 1)
				responses := make(chan *FetchResponse, 1)
				server := &Session{FetchHandler: FetchHandlerFunc(func(r *FetchRequest) {
					response, err := r.Accept(WithFetchEndLocation(Location{Group: 1}))
					if err != nil {
						return
					}
					requests <- r
					responses <- response
				})}
				client := &Session{}
				runSessionsVersion(t, version, client, server)

				// A client that sends its FETCH by hand and leaves its half open.
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				stream, err := client.conn.OpenStreamSync(ctx)
				require.NoError(t, err)
				msg := &wire2.Fetch{
					RequestID: client.nextRequestID(), FetchType: wire2.FetchTypeStandalone,
					TrackNamespace: [][]byte{[]byte("ns")}, TrackName: []byte("t"),
					Parameters: wire2.Parameters{},
				}
				if version == wire2.Version18 {
					msg.StartLocation, msg.EndLocation, err = wire2.V18FetchRange(
						AbsoluteRange(Location{Group: 1}, Location{Group: 1}))
					require.NoError(t, err)
				}
				buf, err := wire2.AppendControlMessage(nil, msg, version)
				require.NoError(t, err)
				_, err = stream.Write(buf)
				require.NoError(t, err)

				request, response := <-requests, <-responses
				assert.NoError(t, request.Context().Err())
				assert.Equal(t, int64(1), server.openRequests.Load())

				finished := make(chan error, 1)
				go func() {
					_, err := io.Copy(io.Discard, stream)
					finished <- err
				}()
				synctest.Wait()
				assert.Empty(t, finished, "no FIN while the response is open")

				end(response)
				synctest.Wait()
				assert.ErrorIs(t, context.Cause(request.Context()), errFetchServed)
				assert.Zero(t, server.openRequests.Load())
				if version == wire2.Version22 {
					require.Len(t, finished, 1)
					assert.NoError(t, <-finished)
				} else {
					assert.Empty(t, finished)
				}

				// An update that crosses the end of the fetch does no harm.
				buf, err = wire2.AppendControlMessage(nil, &wire2.RequestUpdate{
					RequestID: client.nextRequestID(), Parameters: wire2.Parameters{},
				}, version)
				require.NoError(t, err)
				_, err = stream.Write(buf)
				require.NoError(t, err)
				synctest.Wait()
				require.NoError(t, server.Context().Err())

				require.NoError(t, server.GoAway("", 2*time.Second))
				<-server.Context().Done()
				assert.ErrorContains(t, context.Cause(server.Context()), SessionErrorNoError.String())
			})
		})
	}
}

// A GOAWAY on a subscription's request stream asks the subscriber to
// subscribe again, and nothing else: the subscription and the session carry
// on.
func TestGoAwayOnASubscription(t *testing.T) {
	forEachVersion(t, func(t *testing.T, version wire2.Version) {
		accepted := make(chan *Subscription, 1)
		server := &Session{SubscribeHandler: SubscribeHandlerFunc(func(r *SubscribeRequest) {
			if sub, err := r.Accept(); err == nil {
				accepted <- sub
			}
		})}
		client := &Session{}
		runSessionsVersion(t, version, client, server)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		track, err := client.Subscribe(ctx, []string{"ns"}, "t")
		require.NoError(t, err)
		sub := <-accepted

		require.NoError(t, sub.GoAway("moqt://relay.example.com/", 0))
		<-track.PeerGoingAway()
		goAway, received := track.PeerGoAway()
		assert.True(t, received)
		assert.Equal(t, "moqt://relay.example.com/", goAway.NewSessionURI)
		assert.ErrorIs(t, sub.GoAway("", 0), ErrGoAwaySent)

		subgroup, err := sub.OpenSubgroup(0, 0, 0)
		require.NoError(t, err)
		_, err = subgroup.WriteObject(0, []byte("still here"))
		require.NoError(t, err)
		_, err = track.ReadObject(ctx)
		require.NoError(t, err)
		assert.NoError(t, client.Context().Err())
		_, received = client.PeerGoAway()
		assert.False(t, received, "a request's GOAWAY is not the session's")
	})
}

// Once the timeout of a request's GOAWAY has passed, the publisher resets the
// request stream with GOING_AWAY.
func TestGoAwayOnASubscriptionTimesOut(t *testing.T) {
	forEachVersion(t, func(t *testing.T, version wire2.Version) {
		accepted := make(chan *Subscription, 1)
		server := &Session{SubscribeHandler: SubscribeHandlerFunc(func(r *SubscribeRequest) {
			if sub, err := r.Accept(); err == nil {
				accepted <- sub
			}
		})}
		client := &Session{}
		runSessionsVersion(t, version, client, server)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		track, err := client.Subscribe(ctx, []string{"ns"}, "t")
		require.NoError(t, err)
		sub := <-accepted

		start := time.Now()
		require.NoError(t, sub.GoAway("", time.Second))
		<-sub.Context().Done()
		assert.Equal(t, time.Second, time.Since(start))
		assert.ErrorIs(t, context.Cause(sub.Context()), errGoAwayTimeout)

		<-track.Context().Done()
		synctest.Wait()
		assert.NoError(t, client.Context().Err())
	})
}

// Both drafts make a second GOAWAY on one request stream a
// PROTOCOL_VIOLATION, and only the side answering a request may send one at
// all (draft-23 Section 9.2 says so outright).
func TestGoAwayViolationsOnARequestStream(t *testing.T) {
	t.Run("second GOAWAY", func(t *testing.T) {
		forEachVersion(t, func(t *testing.T, version wire2.Version) {
			accepted := make(chan *Subscription, 1)
			server := &Session{SubscribeHandler: SubscribeHandlerFunc(func(r *SubscribeRequest) {
				if sub, err := r.Accept(); err == nil {
					accepted <- sub
				}
			})}
			client := &Session{}
			runSessionsVersion(t, version, client, server)

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, err := client.Subscribe(ctx, []string{"ns"}, "t")
			require.NoError(t, err)
			sub := <-accepted

			require.NoError(t, sub.write(&wire2.GoAwayReq{}))
			require.NoError(t, sub.write(&wire2.GoAwayReq{}))
			awaitViolation(t, client, "second GOAWAY")
		})
	})
	t.Run("from the requester", func(t *testing.T) {
		forEachVersion(t, func(t *testing.T, version wire2.Version) {
			server := &Session{SubscribeHandler: SubscribeHandlerFunc(func(r *SubscribeRequest) {
				_, _ = r.Accept()
			})}
			client := &Session{}
			runSessionsVersion(t, version, client, server)

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			track, err := client.Subscribe(ctx, []string{"ns"}, "t")
			require.NoError(t, err)

			require.NoError(t, track.write(&wire2.GoAwayReq{}))
			awaitClosed(t, server, SessionErrorProtocolViolation)
		})
	})
}

// GOAWAY reaches every kind of request this endpoint makes, not only
// subscriptions.
func TestGoAwayOnANamespaceSubscription(t *testing.T) {
	forEachVersion(t, func(t *testing.T, version wire2.Version) {
		answered := make(chan *SubscribeNamespaceRequest, 1)
		server := &Session{SubscribeNamespaceHandler: SubscribeNamespaceHandlerFunc(func(r *SubscribeNamespaceRequest) {
			if _, err := r.Accept(); err == nil {
				answered <- r
			}
		})}
		client := &Session{}
		runSessionsVersion(t, version, client, server)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		subscription, err := client.SubscribeNamespace(ctx, []string{"ns"})
		require.NoError(t, err)
		request := <-answered

		require.NoError(t, request.write(&wire2.GoAwayReq{Timeout: 500}))
		<-subscription.PeerGoingAway()
		goAway, _ := subscription.PeerGoAway()
		assert.Equal(t, 500*time.Millisecond, goAway.Timeout)
		assert.NoError(t, client.Context().Err())
	})
}

// GOAWAY needs a running session, and its arguments are checked before
// anything is sent.
func TestGoAwayArguments(t *testing.T) {
	assert.ErrorIs(t, (&Session{}).GoAway("", 0), errSessionNotRunning)
	forEachVersion(t, func(t *testing.T, version wire2.Version) {
		client, server := &Session{}, &Session{}
		runSessionsVersion(t, version, client, server)

		assert.ErrorIs(t, server.GoAway(string(make([]byte, maxGoAwayURILength+1)), 0), errGoAwayURITooLong)
		assert.Error(t, server.GoAway("", -time.Second))
		require.NoError(t, server.GoAway("", 0), "a refused GOAWAY is not a sent one")
	})
}

// The draft-18 GOAWAY Request ID is the first of the peer's IDs not yet used.
func TestPeerRequestIDsNext(t *testing.T) {
	ids := newPeerRequestIDs(PerspectiveServer)
	assert.Equal(t, uint64(0), ids.next())
	require.NoError(t, ids.use(0))
	require.NoError(t, ids.use(4))
	assert.Equal(t, uint64(2), ids.next(), "2 is a hole")
	require.NoError(t, ids.use(2))
	assert.Equal(t, uint64(6), ids.next())
}
