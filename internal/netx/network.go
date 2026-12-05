package netx

import (
	"context"
	"io"
)

type PeerID string
type Addr string

// Conn is an ordered, reliable, full-duplex byte stream. Close must unblock I/O.
// RemoteAddr supplies the endpoint for session address validation. It does not
// authenticate the peer.
type Conn interface {
	io.ReadWriteCloser
	RemoteAddr() Addr
}

type Network interface {
	Listen(bindAddr string) (listenAddr Addr, err error)
	Accept() (Conn, error)
	DialContext(context.Context, Addr) (Conn, error)
	Close() error
}
