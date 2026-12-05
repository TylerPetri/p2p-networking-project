package netx

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

func proxyFixture(t *testing.T, handle func(net.Conn)) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := listener.Accept()
		if err == nil {
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
			handle(conn)
		}
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		<-done
	})
	return listener.Addr().String()
}

func TestConnectProxyPreservesBufferedStream(t *testing.T) {
	const target = "[2001:db8::1]:1234"
	proxy := proxyFixture(t, func(c net.Conn) {
		request, err := http.ReadRequest(bufio.NewReader(c))
		if err != nil || request.Method != http.MethodConnect || request.Host != target {
			t.Errorf("request: %v %v", request, err)
			return
		}
		_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\n\r\nready")
	})
	routes := map[string]string{target: proxy}
	network, err := NewRoutedTCPNetwork(routes, "")
	if err != nil {
		t.Fatal(err)
	}
	delete(routes, target)
	conn, err := network.DialContext(context.Background(), target)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	msg := make([]byte, 5)
	if _, err := io.ReadFull(conn, msg); err != nil || string(msg) != "ready" || conn.RemoteAddr() != target || !IsConnectTunnel(conn) {
		t.Fatalf("tunnel: %q %s %v", msg, conn.RemoteAddr(), err)
	}
}

func TestConnectProxyRefusesWithoutDirectFallback(t *testing.T) {
	direct, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer direct.Close()
	target := direct.Addr().String()
	for _, want := range []string{"declined", "oversized"} {
		t.Run(want, func(t *testing.T) {
			proxy := proxyFixture(t, func(c net.Conn) {
				_, _ = http.ReadRequest(bufio.NewReader(c))
				if want == "declined" {
					_, _ = io.WriteString(c, "HTTP/1.1 403 Denied\r\n\r\n")
				} else {
					_, _ = fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nHeader: %s\r\n\r\n", strings.Repeat("a", maxProxyResponse))
				}
			})
			n, err := NewRoutedTCPNetwork(map[string]string{target: proxy}, "")
			if err != nil {
				t.Fatal(err)
			}
			if conn, err := n.DialContext(context.Background(), Addr(target)); err == nil || !strings.Contains(err.Error(), want) {
				if conn != nil {
					_ = conn.Close()
				}
				t.Fatalf("expected routed error %s, got %v", want, err)
			}
		})
	}
}

func TestConnectProxyCancellationClosesSocket(t *testing.T) {
	received := make(chan struct{})
	closed := make(chan error, 1)
	proxy := proxyFixture(t, func(c net.Conn) {
		reader := bufio.NewReader(c)
		_, err := http.ReadRequest(reader)
		if err != nil {
			t.Error(err)
		}
		close(received)
		_, err = reader.ReadByte()
		closed <- err
	})
	n, err := NewRoutedTCPNetwork(map[string]string{"127.0.0.1:1234": proxy}, "")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		c, err := n.DialContext(ctx, "127.0.0.1:1234")
		if c != nil {
			_ = c.Close()
		}
		result <- err
	}()
	select {
	case <-received:
	case <-time.After(3 * time.Second):
		t.Fatal("proxy did not receive CONNECT")
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("cancelled dial blocked")
	}
	select {
	case err := <-closed:
		if err != io.EOF {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("cancelled tunnel socket remained open")
	}
}

func TestConnectProxyRejectsInvalidRoutes(t *testing.T) {
	for _, routes := range []map[string]string{
		{"some.host:80": "127.0.0.1:1234"},
		{"127.0.0.1:80": "user@127.0.0.1:1234"},
		{"127.0.0.1:80": "127.0.0.1:80"},
		{"127.0.0.1:80": "127.0.0.1:1234", "[::ffff:127.0.0.1]:80": "127.0.0.1:1234"},
	} {
		if _, err := NewRoutedTCPNetwork(routes, ""); err == nil {
			t.Fatal("accepted invalid routing configuration", routes)
		}
	}
}
