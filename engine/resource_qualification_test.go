package engine

import (
	"context"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func resourceSample(t *testing.T, phase string) {
	t.Helper()
	fds, err := os.ReadDir("/proc/self/fd")
	fdCount := -1
	if err == nil {
		fdCount = len(fds)
	}
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	rss := "unavailable"
	if status, err := os.ReadFile("/proc/self/status"); err == nil {
		for line := range strings.SplitSeq(string(status), "\n") {
			if strings.HasPrefix(line, "VmRSS:") {
				rss = strings.TrimSpace(strings.TrimPrefix(line, "VmRSS:"))
				break
			}
		}
	}
	t.Logf("phase=%s goroutines=%d proc_fd_snapshot=%d heap_alloc_bytes=%d rss=%s",
		phase, runtime.NumGoroutine(), fdCount, stats.HeapAlloc, rss)
}

func TestSDKQueueIsolationAndChurn(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	resourceSample(t, "before")
	netID := qualificationNetwork(t)
	a, _ := qualificationEngine(t, netID, nil, nil)
	b, _ := qualificationEngine(t, netID, nil, nil)
	c, _ := qualificationEngine(t, netID, nil, nil)
	qualificationConnect(t, a, b)
	qualificationConnect(t, a, c)

	// Leave B's public Messages channel undrained. B and C use the same
	// application so C must still receive gossip while B is dropping it.
	capacity := cap(b.Messages())
	for i := 0; i < capacity; i++ {
		if err := a.Send(ctx, b.PeerID(), "fill", nil); err != nil {
			t.Fatal(err)
		}
		qualificationWait(t, func() bool { return b.QueueStats().MessageDepth == i+1 })
	}
	resourceSample(t, "sdk-full")
	start := time.Now()
	const rounds, workers = 24, 4
	for round := 0; round < rounds; round++ {
		var sends sync.WaitGroup
		for worker := range workers {
			sends.Add(1)
			go func() {
				defer sends.Done()
				var err error
				if worker%2 == 0 {
					err = a.Send(ctx, c.PeerID(), "direct", nil)
				} else {
					err = a.Publish(ctx, "gossip", nil)
				}
				if err != nil {
					t.Error(err)
				}
			}()
		}
		sends.Wait()
		for range workers {
			m := qualificationReceive(t, c)
			if m.Topic != "direct" && m.Topic != "gossip" {
				t.Fatal(m)
			}
		}
	}
	elapsed := time.Since(start)
	qualificationWait(t, func() bool { return b.QueueStats().MessageDrops >= rounds*(workers/2) })
	stats := b.QueueStats()
	if stats.MessageDepth != capacity || !hasQualificationPeer(b, a.PeerID()) {
		t.Fatalf("slow SDK consumer affected peer session: %+v", stats)
	}
	t.Logf("sdk_depth=%d sdk_drops=%d healthy_deliveries=%d concurrent_senders=%d paced_workload=%s",
		stats.MessageDepth, stats.MessageDrops, rounds*workers, workers, elapsed)
	churnNetwork := qualificationNetwork(t)
	x, _ := qualificationEngine(t, churnNetwork, nil, nil)
	y, _ := qualificationEngine(t, churnNetwork, nil, nil)
	qualificationConnect(t, x, y)
	const churn = 8
	for range churn {
		if err := x.Disconnect(y.PeerID()); err != nil {
			t.Fatal(err)
		}
		qualificationWait(t, func() bool { return !hasQualificationPeer(y, x.PeerID()) })
		qualificationConnect(t, x, y)
	}
	cancel()
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	for _, e := range []*Engine{a, b, c, x, y} {
		if err := e.Close(); err != nil {
			t.Fatal(err)
		}
		if stats := e.QueueStats(); stats.ConnectionSlots != 0 || len(stats.PeerSendDepth) != 0 {
			t.Fatalf("resources retained: %+v", stats)
		}
	}
	resourceSample(t, "after-close")
}

func hasQualificationPeer(e *Engine, peerID string) bool {
	for _, p := range e.Peers() {
		if p.ID == peerID {
			return true
		}
	}
	return false
}
