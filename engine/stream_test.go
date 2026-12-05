package engine

import (
	"context"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

func TestStandaloneStreamScopeAndBudget(t *testing.T) {
	ctx, stop := context.WithTimeout(context.Background(), 4*time.Second)
	defer stop()
	a, err := GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	b, err := GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	server := StreamConfig{a, strings.Repeat("1", 64), "app", "bulk-v1", time.Second}
	client := StreamConfig{b, server.NetworkID, server.Application, server.Protocol, time.Second}
	destination := StreamPeer{a.PeerID(), a.SigningID()}
	handled := make(chan struct{}, 1)
	stopped := make(chan error, 1)
	go func() {
		stopped <- ServeStreams(ctx, listener, server, 1,
			func(peer StreamPeer) bool { return peer == (StreamPeer{b.PeerID(), b.SigningID()}) },
			func(_ context.Context, _ StreamPeer, stream io.ReadWriteCloser) {
				handled <- struct{}{}
				_, _ = io.Copy(io.Discard, stream)
			})
	}()
	wrong := client
	wrong.Protocol = "bulk-v2"
	if stream, err := DialStream(ctx, listener.Addr().String(), wrong, destination); err == nil {
		_ = stream.Close()
		t.Fatal("accepted mismatched bulk version")
	}
	bad := StreamPeer{a.PeerID(), b.SigningID()}
	if stream, err := DialStream(ctx, listener.Addr().String(), client, bad); err == nil {
		_ = stream.Close()
		t.Fatal("accepted wrong signing pin")
	}
	var stream io.ReadWriteCloser
	qualificationWait(t, func() bool {
		stream, err = DialStream(ctx, listener.Addr().String(), client, destination)
		return err == nil
	})
	defer stream.Close()
	select {
	case <-handled:
	case <-ctx.Done():
		t.Fatal("authorized stream did not reach handler")
	}
	if extra, err := DialStream(ctx, listener.Addr().String(), client, destination); err == nil {
		_ = extra.Close()
		t.Fatal("exceeded bulk connection budget")
	}
	stop()
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("stream server did not cancel a stalled handler")
	}
}
