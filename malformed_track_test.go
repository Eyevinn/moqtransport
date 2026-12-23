package moqtransport

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Eyevinn/locmaf/vi64"
	"github.com/Eyevinn/moqtransport/internal/wire2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// badProperties is a Properties block, length included, with a Mandatory
// Track Property, which no Object may carry.
func badProperties() []byte {
	property := vi64.Append(vi64.Append(nil, 0x4000), 1)
	return append(vi64.Append(nil, uint64(len(property))), property...)
}

// malformedTrackSessions is a client with two subscriptions and a fetch of the
// track "bad", and a subscription and a fetch of "good".
type malformedTrackSessions struct {
	client, server    *Session
	bad1, bad2, good  *RemoteTrack
	badFetch, okFetch *FetchStream
	badAlias          uint64
	goodSub           *Subscription
	badResp, okResp   *FetchResponse
}

func newMalformedTrackSessions(t *testing.T, ctx context.Context, version wire2.Version) *malformedTrackSessions {
	t.Helper()
	subs := make(chan *Subscription, 1)
	responses := make(chan *FetchResponse, 1)
	m := &malformedTrackSessions{client: &Session{}}
	m.server = &Session{
		SubscribeHandler: SubscribeHandlerFunc(func(r *SubscribeRequest) {
			if sub, err := r.Accept(); err == nil {
				subs <- sub
			}
		}),
		FetchHandler: FetchHandlerFunc(func(r *FetchRequest) {
			if response, err := r.Accept(WithFetchEndLocation(Location{Group: 5})); err == nil {
				responses <- response
			}
		}),
	}
	runSessionsVersion(t, version, m.client, m.server)

	subscribe := func(name string) (*RemoteTrack, *Subscription) {
		track, err := m.client.Subscribe(ctx, []string{"ns"}, name)
		require.NoError(t, err)
		return track, <-subs
	}
	fetch := func(name string) (*FetchStream, *FetchResponse) {
		f, err := m.client.Fetch(ctx, []string{"ns"}, name, AbsoluteRange(Location{Group: 1}, Location{Group: 5}))
		require.NoError(t, err)
		return f, <-responses
	}
	var sub *Subscription
	m.bad1, sub = subscribe("bad")
	m.badAlias = sub.TrackAlias()
	m.bad2, _ = subscribe("bad")
	m.good, m.goodSub = subscribe("good")
	m.badFetch, m.badResp = fetch("bad")
	m.okFetch, m.okResp = fetch("good")
	return m
}

// assertOnlyBadEnded checks that everything asked for of "bad" has ended with
// ErrMalformedTrack, and that the session and "good" carry on.
func (m *malformedTrackSessions) assertOnlyBadEnded(t *testing.T, ctx context.Context) {
	t.Helper()
	for _, track := range []*RemoteTrack{m.bad1, m.bad2} {
		_, err := track.ReadObject(ctx)
		assert.ErrorIs(t, err, ErrMalformedTrack)
	}
	_, err := m.badFetch.ReadObject(ctx)
	assert.ErrorIs(t, err, ErrMalformedTrack)

	synctest.Wait()
	require.NoError(t, m.client.Context().Err())
	require.NoError(t, m.server.Context().Err())

	subgroup, err := m.goodSub.OpenSubgroup(0, 0, 0)
	require.NoError(t, err)
	_, err = subgroup.WriteObject(0, []byte("live"))
	require.NoError(t, err)
	object, err := m.good.ReadObject(ctx)
	require.NoError(t, err)
	assert.Equal(t, []byte("live"), object.Payload)

	require.NoError(t, m.okResp.WriteObject(Object{GroupID: 1, Payload: []byte("old")}))
	fetched, err := m.okFetch.ReadObject(ctx)
	require.NoError(t, err)
	assert.Equal(t, []byte("old"), fetched.Payload)

	// The track can be asked for again.
	again, err := m.client.Subscribe(ctx, []string{"ns"}, "bad")
	require.NoError(t, err)
	assert.NoError(t, again.Context().Err())
}

// An Object with a Property that only a Track may have makes its Track
// malformed (draft-18 Section 2.5.1, draft-22 Section 3.7). That ends every
// subscription and fetch of the Track, and nothing else, however the Object
// was delivered.
func TestMalformedTrackEndsOnlyThatTrack(t *testing.T) {
	for name, send := range map[string]func(*testing.T, context.Context, *malformedTrackSessions){
		"subgroup": func(t *testing.T, ctx context.Context, m *malformedTrackSessions) {
			stream, err := m.server.conn.OpenUniStreamSync(ctx)
			require.NoError(t, err)
			buf, err := wire2.AppendSubgroupHeader(nil, &wire2.SubgroupHeader{
				TrackAlias: m.badAlias, GroupID: 1, SubgroupIDMode: wire2.SubgroupIDZero,
				DefaultPriority: true, HasProperties: true,
			})
			require.NoError(t, err)
			buf = append(append(append(buf, 0), badProperties()...), 1, 'x')
			_, err = stream.Write(buf)
			require.NoError(t, err)
		},
		"datagram": func(t *testing.T, _ context.Context, m *malformedTrackSessions) {
			// Type 0x01 is PROPERTIES; Track Alias, Group ID, Object ID and
			// Publisher Priority follow.
			buf := vi64.Append([]byte{0x01}, m.badAlias)
			buf = append(append(append(buf, 1, 0, 128), badProperties()...), 'x')
			require.NoError(t, m.server.conn.SendDatagram(buf))
		},
		"fetch": func(t *testing.T, _ context.Context, m *malformedTrackSessions) {
			// Subgroup 0, with Object ID Delta, Group ID Delta, Priority and
			// Properties present.
			buf := append([]byte{0x3C, 1, 0, 128}, badProperties()...)
			_, err := m.badResp.stream.Write(append(buf, 1, 'x'))
			require.NoError(t, err)
		},
	} {
		t.Run(name, func(t *testing.T) {
			forEachVersion(t, func(t *testing.T, version wire2.Version) {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				m := newMalformedTrackSessions(t, ctx, version)
				send(t, ctx, m)
				m.assertOnlyBadEnded(t, ctx)
			})
		})
	}
}

// LOC's old Timestamp codepoint, 0x06, is a Track Property in draft-18. An
// Object with it costs the Track, not the session.
func TestOldLOCTimestampOnDraft18(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		m := newMalformedTrackSessions(t, ctx, wire2.Version18)
		buf := vi64.Append([]byte{0x01}, m.badAlias)
		require.NoError(t, m.server.conn.SendDatagram(append(buf, 1, 0, 128, 2, 0x06, 1, 'x')))
		m.assertOnlyBadEnded(t, ctx)
	})
}

// A malformed Object in a fill ends the subscription the fill belongs to.
func TestMalformedTrackInAFill(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var server *Session
		server = &Session{SubscribeHandler: SubscribeHandlerFunc(func(r *SubscribeRequest) {
			stream, err := server.conn.OpenUniStreamSync(r.Context())
			if err != nil {
				return
			}
			buf := append(wire2.AppendFetchHeader(nil, r.RequestID()), 0x3C, 1, 0, 128)
			_, _ = stream.Write(append(append(buf, badProperties()...), 1, 'x'))
			_ = r.write(&wire2.SubscribeOk{TrackAlias: 7, Parameters: wire2.Parameters{
				wire2.LocationParameter(wire2.ParamLargestObject, wire2.Location{Group: 5}),
			}})
		})}
		client := &Session{}
		runSessionsVersion(t, wire2.Version22, client, server)

		track, err := client.Subscribe(ctx, []string{"ns"}, "t",
			WithFill(FillRange(AbsoluteRange(Location{}, Location{Group: 5})), FillGroupOrder(GroupOrderAscending)))
		if err == nil {
			_, err = track.Fill().ReadObject(ctx)
			assert.ErrorIs(t, err, ErrMalformedTrack)
			_, err = track.ReadObject(ctx)
		}
		assert.ErrorIs(t, err, ErrMalformedTrack)
		synctest.Wait()
		assert.NoError(t, client.Context().Err())
	})
}
