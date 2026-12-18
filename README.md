# Media over QUIC Transport (MoQT)

[![Go Reference](https://pkg.go.dev/badge/github.com/Eyevinn/moqtransport.svg)](https://pkg.go.dev/github.com/Eyevinn/moqtransport)

`moqtransport` is a Go implementation of [Media over QUIC Transport](https://datatracker.ietf.org/doc/draft-ietf-moq-transport/), on top of [quic-go](https://github.com/quic-go/quic-go) and optionally [webtransport-go](https://github.com/quic-go/webtransport-go/).

## Protocol version

Two drafts are spoken, the two the working group named as interop targets in October 2026: [draft-ietf-moq-transport-22](https://www.ietf.org/archive/id/draft-ietf-moq-transport-22.txt) and [draft-ietf-moq-transport-18](https://www.ietf.org/archive/id/draft-ietf-moq-transport-18.txt). They share one architecture: one set of message declarations with per-draft codecs generated from it, a per-draft parameter registry, and a session whose behavior follows the draft it negotiated.

There is no version field on the wire from draft-17 onwards: SETUP does not carry one, and the version is settled out of band before a byte of MOQT is written. The ALPN string is therefore the whole interop contract — `moqt-22` or `moqt-18` for native QUIC, and the same identifiers as the WebTransport subprotocol. `SupportedALPNs()` offers both, draft-22 first, and `Session.Version()` says which one a session got.

Where the drafts differ, the API is the same and the library translates: a `LocationFilter` is draft-22's LOCATION_FILTER and draft-18's SUBSCRIPTION_FILTER, and a FETCH range is a `LocationFilter` in both, though draft-18 sends it as explicit Start and End Locations. What exists in only one draft fails with `ErrNotInThisDraft` in the other: draft-18's Joining FETCH, and draft-22's fill fetch streams and PUBLISH_STATE_NOTIFY.

Drafts 14 and 16 are **not** supported. draft-17 changed the varint encoding, moved SETUP onto a pair of unidirectional streams, gave every request its own bidirectional stream, and reused codepoints across the break, so nothing of the older wire format survives. Use the `v0.10.x` line for draft-14 and draft-16.

## Status

The session and every request type are implemented and tested end to end over
an in-process transport:

- the `vi64` wire format, the message codecs and their generator
- the Message Parameter, Setup Option and Property registries, and subscription
  filters
- the SETUP control stream pair, per-request bidirectional streams, and the
  subgroup, datagram and FETCH data planes
- SUBSCRIBE, FETCH, TRACK_STATUS, PUBLISH_NAMESPACE and SUBSCRIBE_NAMESPACE,
  in both directions, on both drafts
- draft-18's joining FETCH; draft-22's fill fetch streams (`WithFill`,
  `RemoteTrack.Refill`, `Session.FillHandler`), PUBLISH_STATE_NOTIFY
  (`Subscription.NotifyState`, `RemoteTrack.StateUpdates`) and
  MAX_REQUEST_UPDATES
- GOAWAY in both directions: `Session.GoAway` and `Subscription.GoAway` send
  one, with its timeout enforced, and `PeerGoAway` and `PeerGoingAway` on the
  `Session` and on each outgoing request report the peer's

Every request type is logged to qlog when a `Session.Qlogger` is set: control
messages both ways, data stream types, Objects on subgroup and fetch streams,
and datagrams.

Streams are scheduled as Section 7.2 asks over native QUIC (quic-go v0.62.0 and
later): the control streams first, then the request streams, then Objects,
which a replaceable `Session.PriorityMapper` orders by their priorities.
WebTransport sessions are not scheduled, as webtransport-go exposes no stream
priority.

Not yet done: incoming PUBLISH and SUBSCRIBE_TRACKS, which are answered with
`NOT_SUPPORTED`; moving subscriptions to a new session after a GOAWAY, which
is left to the application; and draft-22's Range Filters, which are refused
with `INVALID_FILTER` since no MAX_FILTER_RANGES is advertised.

## Design

Three things about draft-18 shape the API, and none of them is cosmetic.

**A request is an object with a lifetime.** The bidirectional stream *is* the identity of a request, so responses carry no Request ID. More to the point, `UNSUBSCRIBE`, `UNANNOUNCE`, `ANNOUNCE_CANCEL`, `UNSUBSCRIBE_ANNOUNCES` and `FETCH_CANCEL` are all gone: a peer that loses interest resets the stream and no message arrives at all. Every request therefore has a `Context()` that ends when the peer goes away, which is how a publisher learns it can stop publishing.

**Accepting a request returns the thing you publish on.** `Accept` answers with SUBSCRIBE_OK and hands back a `*Subscription`, rather than being both the response writer and the publisher. Writing Objects on a subscription the peer has not been told about is not representable.

**Requests carry their own updates.** `REQUEST_UPDATE` travels on the stream of the request it updates, so it belongs to the subscription rather than to the session.

The handler side of that:

```go
session.SubscribeHandler = moqtransport.SubscribeHandlerFunc(func(r *moqtransport.SubscribeRequest) {
	if r.Track() != "video0" {
		r.Reject(moqtransport.RequestErrorDoesNotExist, "no such track")
		return
	}

	sub, err := r.Accept(moqtransport.WithLargestObject(largest))
	if err != nil {
		return
	}
	defer sub.Close(moqtransport.PublishDoneTrackEnded, "")

	for group := range groups {
		// The subscriber going away cancels the context; there is no
		// message to wait for.
		if sub.Context().Err() != nil {
			return
		}
		sg, err := sub.OpenSubgroup(group.ID, 0, 128, moqtransport.WithEndOfGroup())
		if err != nil {
			return
		}
		for i, object := range group.Objects {
			sg.WriteObject(uint64(i), object)
		}
		sg.Close()
	}
})
```

A nil handler rejects its request type with `NOT_SUPPORTED`, which is a legitimate answer and better than leaving the peer waiting.

## Usage

[`examples/date`](examples/date/README.md) is a working publisher and
subscriber for a track of timestamps, over both transports. It covers
announcements, subscriptions, both kinds of FETCH, subscription updates, and a
subscriber leaving — and it is tested against itself over a real QUIC stack.

```shell
cd examples/date
go run . -server -publish    # in one shell
go run . -subscribe -join 4  # in another
```

`-join 4` fills the four seconds behind the live edge before playing from it,
with the publisher resolving the range so that what the join returns and what
the subscription delivers meet exactly. On draft-22 that is a fill fetch stream
asked for in the SUBSCRIBE itself; on draft-18 (`-draft 18`) it is a joining
FETCH sent after it. That is the pattern a player uses to fill a buffer, and
the example's README shows the group numbers proving there is no gap and no
duplicate at the join point.

## Project structure

- `examples/date/`: a publisher and subscriber for a clock track
- `quicmoq/`: adapter for native QUIC connections
- `webtransportmoq/`: adapter for WebTransport sessions
- `internal/wire2/`: the draft-18 and draft-22 wire formats — message codecs, the three Key-Value-Pair registries, and the hand-written data-plane bitfields
- `wiregen/`: the code generator that writes the message codecs from a declaration file

## Requirements

Go 1.26 or later. Dependencies are managed with Go modules.

## Origin

This project began as a fork of [github.com/mengelbart/moqtransport](https://github.com/mengelbart/moqtransport), taken over in March 2026 when development there had slowed. The draft-14 and draft-16 work, and the draft-18 rewrite that replaced the wire format and session layers outright, are Eyevinn's; little of the original code remains. The design of `wiregen` still derives from upstream's generator, so the original copyright is retained alongside Eyevinn's in [LICENSE](LICENSE).

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md).

## License

MIT. See [LICENSE](LICENSE).
