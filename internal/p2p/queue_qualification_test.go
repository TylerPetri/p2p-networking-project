package p2p

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/TylerPetri/p2p-networking-project/internal/wire"
)

type stalledWriter struct {
	net.Conn
	entered chan struct{}
	once    sync.Once
}

func (w *stalledWriter) Write(b []byte) (int, error) {
	w.once.Do(func() { close(w.entered) })
	return w.Conn.Write(b)
}

func TestQueueIsolationSlowWriter(t *testing.T) {
	n := newTestNode(t, "source")
	healthy := newTestNode(t, "healthy")
	connect(t, healthy, n)
	waitPeers(t, n, 1, 3*time.Second)
	ctx, cancel := context.WithCancel(n.ctx)
	defer cancel()
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	writer := &stalledWriter{Conn: a, entered: make(chan struct{})}
	identity, err := NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	slow := &peer{id: identity.ID, conn: writer, writer: json.NewEncoder(writer),
		ctx: ctx, cancel: cancel, sendCh: make(chan wire.Envelope, OutboundQueueSize)}
	if !n.addPeer(slow) {
		t.Fatal("could not install slow writer")
	}
	writerDone := make(chan struct{})
	go func() { defer close(writerDone); slow.writeLoop(n) }()
	defer n.removePeer(slow.id, slow)

	sendSlow := func() error { return n.SendGossip(slow.id, wire.Gossip{ID: NewMsgID(), Channel: "test"}) }
	if err := sendSlow(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-writer.entered:
	case <-time.After(time.Second):
		t.Fatal("writer never blocked")
	}
	workers := 4
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range OutboundQueueSize / workers {
				if err := sendSlow(); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()
	if got := n.QueueStats().PeerSendDepth[slow.id]; got != OutboundQueueSize {
		t.Fatalf("queue depth: %d", got)
	}
	start := time.Now()
	if err := n.PublishGossip(wire.Gossip{ID: NewMsgID(), Channel: "test-fanout"}); !errors.Is(err, ErrResourceLimit) {
		t.Fatalf("fanout should expose a partial failure: %v", err)
	}
	for {
		select {
		case env := <-healthy.Incoming():
			if env.Type != wire.MsgGossip {
				continue
			}
			var gossip wire.Gossip
			if err := json.Unmarshal(env.Payload, &gossip); err != nil || gossip.Channel != "test-fanout" {
				t.Fatal(err, gossip)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("healthy peer did not receive fanout")
		}
		break
	}
	elapsed := time.Since(start)
	select {
	case <-writerDone:
	case <-time.After(time.Second):
		t.Fatal("disconnection did not release blocked writer")
	}
	stats := n.QueueStats()
	if stats.SendOverflows != 1 || stats.OverflowDisconnects != 1 || len(stats.PeerSendDepth) != 1 {
		t.Fatalf("incorrect overload isolation: %+v", stats)
	}
	t.Logf("saturated_depth=%d healthy_deliveries=1 overflows=%d overload_disconnects=%d fanout_to_receipt=%s",
		OutboundQueueSize, stats.SendOverflows, stats.OverflowDisconnects, elapsed)
}
