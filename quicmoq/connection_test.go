package quicmoq

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"io"
	"math/big"
	"testing"
	"time"

	"github.com/Eyevinn/moqtransport"
	"github.com/quic-go/quic-go"
)

// A listener shared with WebTransport sets RequireStreamCreditRelease. The
// peer must still be able to open more streams than the limit over native
// QUIC, as each one completes.
func TestAcceptReleasesStreamCredit(t *testing.T) {
	const limit, streams = 2, 6
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	listener, err := quic.ListenAddr("127.0.0.1:0", serverTLSConfig(t), &quic.Config{
		RequireStreamCreditRelease: true,
		MaxIncomingStreams:         limit,
		MaxIncomingUniStreams:      limit,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()

	served := make(chan error, 1)
	go func() {
		conn, err := listener.Accept(ctx)
		if err != nil {
			served <- err
			return
		}
		served <- drain(ctx, NewServer(conn), streams)
	}()

	conn, err := quic.DialAddr(ctx, listener.Addr().String(),
		&tls.Config{InsecureSkipVerify: true, NextProtos: []string{"test"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.CloseWithError(0, "") }()

	for i := range streams {
		uni, err := conn.OpenUniStreamSync(ctx)
		if err != nil {
			t.Fatalf("uni stream %d of %d: %v", i+1, streams, err)
		}
		_, _ = uni.Write([]byte{byte(i)})
		_ = uni.Close()
		bidi, err := conn.OpenStreamSync(ctx)
		if err != nil {
			t.Fatalf("bidi stream %d of %d: %v", i+1, streams, err)
		}
		_, _ = bidi.Write([]byte{byte(i)})
		_ = bidi.Close()
		if _, err := io.ReadAll(bidi); err != nil {
			t.Fatalf("bidi stream %d of %d: %v", i+1, streams, err)
		}
	}
	if err := <-served; err != nil {
		t.Fatal(err)
	}
}

// drain accepts n streams of each kind and completes them.
func drain(ctx context.Context, c moqtransport.Connection, n int) error {
	for range n {
		uni, err := c.AcceptUniStream(ctx)
		if err != nil {
			return err
		}
		if _, err := io.ReadAll(uni); err != nil {
			return err
		}
		bidi, err := c.AcceptStream(ctx)
		if err != nil {
			return err
		}
		if _, err := io.ReadAll(bidi); err != nil {
			return err
		}
		if err := bidi.Close(); err != nil {
			return err
		}
	}
	return nil
}

func serverTLSConfig(t *testing.T) *tls.Config {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
		NextProtos:   []string{"test"},
	}
}
