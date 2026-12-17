package moqtransport

import (
	"context"
	"testing"

	"github.com/Eyevinn/moqtransport/internal/wire2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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
