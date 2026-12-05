package p2p

import "sync/atomic"

type queueCounters struct {
	incomingDrops       atomic.Uint64
	eventDrops          atomic.Uint64
	sendOverflows       atomic.Uint64
	overflowDisconnects atomic.Uint64
}

type QueueStats struct {
	IncomingDepth, EventDepth, ConnectionSlots                    int
	IncomingDrops, EventDrops, SendOverflows, OverflowDisconnects uint64
	PeerSendDepth                                                 map[string]int
}

func (n *Node) QueueStats() QueueStats {
	stats := QueueStats{
		IncomingDepth: len(n.incoming), EventDepth: len(n.events), ConnectionSlots: len(n.slots),
		IncomingDrops: n.queueStats.incomingDrops.Load(), EventDrops: n.queueStats.eventDrops.Load(),
		SendOverflows: n.queueStats.sendOverflows.Load(), OverflowDisconnects: n.queueStats.overflowDisconnects.Load(),
	}
	n.mu.RLock()
	stats.PeerSendDepth = make(map[string]int, len(n.peers))
	for id, peer := range n.peers {
		stats.PeerSendDepth[id] = len(peer.sendCh)
	}
	n.mu.RUnlock()
	return stats
}
