package engine

// PeerPaths returns a snapshot of the local stream path for each connected peer.
// "http-connect" identifies an outbound configured route. "tcp" identifies a
// direct socket on this node and cannot describe upstream intermediaries.
func (e *Engine) PeerPaths() map[string]string {
	peers := e.node.SnapshotPeers()
	paths := make(map[string]string, len(peers))
	for _, peer := range peers {
		paths[peer.NetworkID] = peer.Path
	}
	return paths
}
