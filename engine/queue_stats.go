package engine

// QueueStats is a point-in-time diagnostic snapshot. Depths can change between
// samples. Counters are cumulative for this instance and do not confirm delivery.
type QueueStats struct {
	CoreMessageDepth, CoreEventDepth, ConnectionSlots          int
	MessageDepth, EventDepth                                   int
	CoreMessageDrops, CoreEventDrops, MessageDrops, EventDrops uint64
	SendOverflows, OverflowDisconnects                         uint64
	PeerSendDepth                                              map[string]int
	OperationRequestDepth                                      int
	OperationRequestDrops                                      uint64
}

func (e *Engine) QueueStats() QueueStats {
	stats := e.node.QueueStats()
	out := QueueStats{
		CoreMessageDepth: stats.IncomingDepth, CoreEventDepth: stats.EventDepth,
		ConnectionSlots: stats.ConnectionSlots, MessageDepth: len(e.messages), EventDepth: len(e.events),
		CoreMessageDrops: stats.IncomingDrops, CoreEventDrops: stats.EventDrops,
		MessageDrops: e.messageDrops.Load(), EventDrops: e.eventDrops.Load(),
		SendOverflows: stats.SendOverflows, OverflowDisconnects: stats.OverflowDisconnects,
		PeerSendDepth: stats.PeerSendDepth,
	}
	e.mu.Lock()
	ops := e.ops
	e.mu.Unlock()
	if ops != nil {
		out.OperationRequestDepth = len(ops.requests)
		out.OperationRequestDrops = ops.requestDrops.Load()
	}
	return out
}
