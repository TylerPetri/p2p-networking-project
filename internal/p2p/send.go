package p2p

import (
	"fmt"
	proto "github.com/TylerPetri/p2p-networking-project/internal/wire"
)

type SendPolicy int

const (
	SendDrop       SendPolicy = iota // drop this message if buffer full
	SendDisconnect                   // drop peer if buffer full
)

func (n *Node) sendAsyncWithPolicy(p *peer, env proto.Envelope, policy SendPolicy) {
	_ = n.enqueue(p, env, policy)
}
func (n *Node) enqueue(p *peer, env proto.Envelope, policy SendPolicy) error {
	if env.Type == proto.MsgGossip && len(env.Signature) == 0 {
		var err error
		env, err = n.signGossip(env)
		if err != nil {
			return err
		}
	}
	if !validEnvelopeSize(env) {
		return ErrResourceLimit
	}
	select {
	case <-p.ctx.Done():
		// peer is closing
		return ErrPeerClosed
	default:
	}

	select {
	case p.sendCh <- env:
		return nil
	default:
		n.queueStats.sendOverflows.Add(1)
		if policy == SendDisconnect {
			// No goroutine per dropped message: a slow peer cannot amplify workers.
			if n.removePeer(p.id, p) {
				n.queueStats.overflowDisconnects.Add(1)
				n.Logf("dropping peer %s: send buffer full", p.id)
			}
		}
		return ErrResourceLimit
	}
}

func (n *Node) sendAsync(p *peer, env proto.Envelope) {
	n.sendAsyncWithPolicy(p, env, SendDisconnect)
}

func (n *Node) sendPeerList(p *peer) error {
	pl := proto.PeerList{Peers: n.snapshotPeersInfo()}
	env := proto.Envelope{
		Type:    proto.MsgPeerList,
		FromID:  n.id.ID,
		Payload: proto.MustMarshal(pl),
	}
	n.sendAsync(p, env)
	return nil
}

// SendToPeer sends an envelope to a peer by network ID.
// It returns an error if the peer is not known.
func (n *Node) SendToPeer(id string, env proto.Envelope) error {
	n.mu.RLock()
	p, ok := n.peers[id]
	n.mu.RUnlock()
	if !ok {
		return fmt.Errorf("%w: %q", ErrPeerClosed, id)
	}

	if env.Type == proto.MsgGossip && len(env.Signature) == 0 {
		var err error
		env, err = n.signGossip(env)
		if err != nil {
			return err
		}
	}
	if !validEnvelopeSize(env) {
		return ErrResourceLimit
	}
	return n.enqueue(p, env, SendDisconnect)
}
