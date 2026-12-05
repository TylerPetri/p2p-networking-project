package engine

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/netip"
	"sync"
	"time"

	"github.com/TylerPetri/p2p-networking-project/internal/crypto/noiseconn"
)

// StreamPeer pairs the Noise transport identity with the signing identity.
type StreamPeer struct{ PeerID, SigningID string }

// StreamConfig scopes an opt-in, direct TCP stream protocol. Timeout bounds the
// entire socket lifetime, including a handshake of at most five seconds.
type StreamConfig struct {
	Identity                         *Identity
	NetworkID, Application, Protocol string
	Timeout                          time.Duration
}

type streamHello struct {
	NetworkID, Application, Protocol string
	SigningKey, Binding              []byte
}

type scopedStream struct {
	io.ReadWriteCloser
	stop func() bool
}

func (s *scopedStream) Close() error {
	s.stop()
	return s.ReadWriteCloser.Close()
}

func (c StreamConfig) validate() error {
	if c.Identity.PeerID() == "" || !invitationID(c.NetworkID) || !validApplication(c.Application) ||
		!validApplication(c.Protocol) || c.Timeout <= 0 || c.Timeout > 5*time.Minute {
		return errors.New("engine: invalid stream identity, scope or timeout")
	}
	return nil
}

// DialStream opens a dedicated Noise XX stream to an explicit numeric TCP
// endpoint. It verifies both peer keys and the exact scope before returning.
// The caller's context owns the connection. Close it when finished.
func DialStream(ctx context.Context, address string, cfg StreamConfig, expected StreamPeer) (io.ReadWriteCloser, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	endpoint, err := netip.ParseAddrPort(address)
	if ctx == nil || err != nil || endpoint.Port() == 0 || endpoint.Addr().Zone() != "" ||
		!(endpoint.Addr().IsLoopback() || endpoint.Addr().IsGlobalUnicast()) ||
		!invitationID(expected.PeerID) || !invitationID(expected.SigningID) {
		return nil, errors.New("engine: invalid stream endpoint, context or expected peer")
	}
	dialer := net.Dialer{Timeout: min(cfg.Timeout, 5*time.Second)}
	raw, err := dialer.DialContext(ctx, "tcp", endpoint.String())
	if err != nil {
		return nil, err
	}
	stream, _, err := authenticateStream(ctx, raw, cfg, false, func(peer StreamPeer) bool { return peer == expected })
	return stream, err
}

// ServeStreams takes ownership of a dedicated TCP listener once configuration
// is validated. It closes on cancellation and joins its handlers before
// returning. limit is shared by pending handshakes and established handlers.
// authorize must be concurrency-safe and handlers should honor cancellation.
func ServeStreams(ctx context.Context, listener *net.TCPListener, cfg StreamConfig, limit int, authorize func(StreamPeer) bool, handle func(context.Context, StreamPeer, io.ReadWriteCloser)) error {
	if err := cfg.validate(); err != nil {
		return err
	}
	if ctx == nil || listener == nil || limit < 1 || limit > 32 || authorize == nil || handle == nil {
		return errors.New("engine: invalid stream server")
	}
	life, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	stop := context.AfterFunc(life, func() { _ = listener.Close() })
	defer func() {
		cancel()
		stop()
		_ = listener.Close()
		workers.Wait()
	}()
	slots := make(chan struct{}, limit)
	for {
		socket, err := listener.AcceptTCP()
		if err != nil {
			if life.Err() != nil {
				return nil
			}
			return err
		}
		select {
		case slots <- struct{}{}:
		default:
			_ = socket.Close()
			continue
		}
		workers.Add(1)
		go func() {
			defer workers.Done()
			defer func() { <-slots }()
			call, finish := context.WithTimeout(life, cfg.Timeout)
			defer finish()
			stream, peer, err := authenticateStream(call, socket, cfg, true, authorize)
			if err != nil {
				return
			}
			defer stream.Close()
			handle(call, peer, stream)
		}()
	}
}

func streamBinding(static []byte) []byte {
	return append([]byte("p2p-engine/standalone-stream/noise-signing/v1\x00"), static...)
}

func authenticateStream(ctx context.Context, raw net.Conn, cfg StreamConfig, server bool, approve func(StreamPeer) bool) (_ io.ReadWriteCloser, _ StreamPeer, result error) {
	stop := context.AfterFunc(ctx, func() { _ = raw.Close() })
	defer func() {
		if result != nil {
			stop()
			_ = raw.Close()
		}
	}()
	start := time.Now()
	if err := raw.SetDeadline(start.Add(min(cfg.Timeout, 5*time.Second))); err != nil {
		return nil, StreamPeer{}, err
	}
	id := cfg.Identity.id
	local, err := json.Marshal(streamHello{
		cfg.NetworkID, cfg.Application, cfg.Protocol, id.SignPub,
		ed25519.Sign(id.SignPriv, streamBinding(id.NoisePub[:])),
	})
	if err != nil {
		return nil, StreamPeer{}, err
	}
	handshake := noiseconn.NewSecureClient
	if server {
		handshake = noiseconn.NewSecureServer
	}
	noise, err := handshake(raw, id.NoisePriv[:], id.NoisePub[:], local)
	if err != nil {
		return nil, StreamPeer{}, err
	}
	var hello streamHello
	if len(noise.RemotePayload) > 512 || json.Unmarshal(noise.RemotePayload, &hello) != nil ||
		hello.NetworkID != cfg.NetworkID || hello.Application != cfg.Application || hello.Protocol != cfg.Protocol ||
		len(hello.SigningKey) != ed25519.PublicKeySize ||
		!ed25519.Verify(hello.SigningKey, streamBinding(noise.RemoteStatic), hello.Binding) {
		return nil, StreamPeer{}, ErrAdmissionDenied
	}
	peer := StreamPeer{hex.EncodeToString(noise.RemoteStatic), hex.EncodeToString(hello.SigningKey)}
	if !approve(peer) {
		return nil, StreamPeer{}, ErrAdmissionDenied
	}
	// Mutual authenticated acceptance before the application can send bytes.
	var ready [1]byte
	read := func() error {
		if _, err := io.ReadFull(noise.Conn, ready[:]); err != nil {
			return err
		}
		if ready[0] != 1 {
			return ErrAdmissionDenied
		}
		return nil
	}
	write := func() error { _, err := noise.Conn.Write([]byte{1}); return err }
	if server {
		err = read()
		if err == nil {
			err = write()
		}
	} else {
		err = write()
		if err == nil {
			err = read()
		}
	}
	if err != nil {
		return nil, StreamPeer{}, err
	}
	if err := raw.SetDeadline(start.Add(cfg.Timeout)); err != nil {
		return nil, StreamPeer{}, err
	}
	if err := ctx.Err(); err != nil {
		return nil, StreamPeer{}, err
	}
	return &scopedStream{noise.Conn, stop}, peer, nil
}
