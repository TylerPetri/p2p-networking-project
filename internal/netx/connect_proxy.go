package netx

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/netip"
	"time"
)

const (
	maxProxyRoutes   = 32
	maxProxyResponse = 8192
	proxyTimeout     = 5 * time.Second
)

// NewRoutedTCPNetwork adds exact-target outbound tunnel routes to the existing
// TCP listener and direct dialer. The maps and addresses are owned by the caller
// only until this constructor returns.
func NewRoutedTCPNetwork(routes map[string]string, sourceIP string) (Network, error) {
	if len(routes) > maxProxyRoutes {
		return nil, errors.New("netx: too many HTTP CONNECT routes")
	}
	copied := make(map[Addr]Addr, len(routes))
	for target, proxy := range routes {
		dest, err := numericAddress(target)
		if err != nil {
			return nil, fmt.Errorf("netx: invalid route target: %w", err)
		}
		endpoint, err := numericAddress(proxy)
		if err != nil {
			return nil, fmt.Errorf("netx: invalid proxy endpoint: %w", err)
		}
		if dest == endpoint || copied[dest] != "" {
			return nil, errors.New("netx: duplicate or self-referential HTTP CONNECT route")
		}
		copied[dest] = endpoint
	}
	var source *net.TCPAddr
	if sourceIP != "" {
		ip, err := netip.ParseAddr(sourceIP)
		if err != nil || ip.Zone() != "" || (!ip.IsGlobalUnicast() && !ip.IsLoopback()) || ip.IsLinkLocalUnicast() {
			return nil, errors.New("netx: expected an assigned numeric unicast direct source IP")
		}
		source = &net.TCPAddr{IP: ip.Unmap().AsSlice()}
	}
	return &tcpNetwork{proxyRoutes: copied, directSource: source}, nil
}

func numericAddress(raw string) (Addr, error) {
	ap, err := netip.ParseAddrPort(raw)
	if err != nil || ap.Port() == 0 || ap.Addr().Zone() != "" {
		return "", errors.New("expected numeric IP and port")
	}
	ip := ap.Addr().Unmap()
	if !ip.IsLoopback() && (!ip.IsGlobalUnicast() || ip.IsLinkLocalUnicast()) {
		return "", errors.New("expected unicast IP")
	}
	return Addr(netip.AddrPortFrom(ip, ap.Port()).String()), nil
}

type connectTunnel struct {
	*tcpConn
	target Addr
	reader io.Reader
}

func (c *connectTunnel) RemoteAddr() Addr           { return c.target }
func (c *connectTunnel) Read(b []byte) (int, error) { return c.reader.Read(b) }

func IsConnectTunnel(conn Conn) bool {
	_, ok := conn.(*connectTunnel)
	return ok
}

func dialConnectProxy(ctx context.Context, target, proxy Addr) (_ Conn, retErr error) {
	ctx, cancel := context.WithTimeout(ctx, proxyTimeout)
	defer cancel()
	dialer := &net.Dialer{}
	conn, err := dialer.DialContext(ctx, "tcp", string(proxy))
	if err != nil {
		return nil, err
	}
	defer func() {
		if retErr != nil {
			_ = conn.Close()
		}
	}()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	deadline, _ := ctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		return nil, err
	}
	// target is a numeric AddrPort from netip. No user-supplied headers,
	// credentials, schemes, DNS names, redirects or request bodies are used.
	if _, err := fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target); err != nil {
		return nil, proxyError(ctx, err)
	}
	limited := &io.LimitedReader{R: conn, N: maxProxyResponse}
	reader := bufio.NewReader(limited)
	var header bytes.Buffer
	for {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			return nil, proxyError(ctx, errors.New("incomplete or oversized HTTP CONNECT response"))
		}
		header.Write(line)
		if bytes.Equal(line, []byte("\r\n")) {
			break
		}
	}
	resp, err := http.ReadResponse(bufio.NewReader(&header), &http.Request{Method: http.MethodConnect})
	if err != nil {
		return nil, errors.New("netx: invalid HTTP CONNECT response")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("netx: HTTP CONNECT declined (status %d)", resp.StatusCode)
	}
	if !stop() || ctx.Err() != nil {
		return nil, proxyError(ctx, context.Canceled)
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		return nil, err
	}
	limited.N = math.MaxInt64 // Keep any bytes read ahead into the tunnel.
	return &connectTunnel{tcpConn: &tcpConn{Conn: conn}, target: target, reader: reader}, nil
}

func proxyError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}
