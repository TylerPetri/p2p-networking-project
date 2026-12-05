package engine

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

const (
	operationsTopic     = "engine.operations.v1"
	MaxOperationPayload = 16 * 1024
	operationHeader     = 1 + 16 + 16
	requestFrame        = 1
	ackFrame            = 2
)

var (
	// ErrOperationUncertain means at least one attempt was enqueued without a
	// correlated success response. The receiver may already have applied it.
	ErrOperationUncertain = errors.New("engine: operation outcome uncertain")
	ErrOperationConflict  = errors.New("engine: operation ID reused with different payload")
	ErrInvalidOperation   = errors.New("engine: invalid operation configuration or input")
)

// OperationID is allocated once for a logical operation. Persist it with the
// payload before the first attempt when the caller must recover after restart.
type OperationID [16]byte

func NewOperationID() (OperationID, error) {
	var id OperationID
	_, err := rand.Read(id[:])
	return id, err
}

// OperationKey scopes a stable ID to an overlay, an application and a signer.
type OperationKey struct {
	NetworkID, Application, SigningID string
	ID                                OperationID
}

// Operation contains a verified sender identity and the application payload.
// The handler is responsible for application authorization.
type Operation struct {
	Key     OperationKey
	PeerID  string
	Payload []byte
}

// OperationStore serializes execution for a key, rejects payload changes, and
// returns the previously committed response for a repeated key and digest.
// An error suppresses the success response. Implementations must enforce the
// response size limit before committing. For durable effects, Execute must commit
// the application's effects and the deduplication record in one transaction.
type OperationStore interface {
	Execute(context.Context, OperationKey, [32]byte, func(context.Context) ([]byte, error)) ([]byte, error)
}

type OperationHandler func(context.Context, Operation) ([]byte, error)

type OperationConfig struct {
	// A nil handler permits sending and acknowledgment processing only.
	Handler OperationHandler
	// A receiver must provide a store explicitly.
	Store OperationStore
	// MaxPending bounds concurrent outbound Do calls. QueueDepth bounds
	// inbound requests waiting for the single handler worker.
	MaxPending, QueueDepth int
}

type OperationRetry struct {
	Attempts       int
	AttemptTimeout time.Duration
}

type operationAck struct {
	peerID, signingID string
	token             OperationID
	reply             chan []byte
}

type Operations struct {
	engine       *Engine
	ctx          context.Context
	cancel       context.CancelFunc
	handler      OperationHandler
	store        OperationStore
	requests     chan Message
	requestDrops atomic.Uint64
	maxPending   int
	mu           sync.Mutex
	pending      map[OperationID]*operationAck
}

// EnableOperations reserves the versioned direct-message topic on an engine
// before Start. Ordinary messages and best-effort gossip retain their semantics.
func (e *Engine) EnableOperations(cfg OperationConfig) (*Operations, error) {
	if cfg.MaxPending < 1 || cfg.MaxPending > 256 || cfg.QueueDepth < 1 || cfg.QueueDepth > 256 ||
		(cfg.Handler != nil && cfg.Store == nil) {
		return nil, ErrInvalidOperation
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.state == 2 {
		return nil, ErrClosed
	}
	if e.state != 0 || e.ops != nil {
		return nil, ErrAlreadyStarted
	}
	ctx, cancel := context.WithCancel(context.Background())
	o := &Operations{
		engine: e, ctx: ctx, cancel: cancel, handler: cfg.Handler, store: cfg.Store,
		requests: make(chan Message, cfg.QueueDepth), maxPending: cfg.MaxPending,
		pending: make(map[OperationID]*operationAck),
	}
	e.ops = o
	return o, nil
}

// Do sends an operation to the explicitly paired identity. Retries use the same
// operation ID and payload with fresh correlation tokens. A caller may repeat a
// previously uncertain operation with the same ID after rejoining. Cancellation
// stops attempts locally and does not roll back receiver effects.
func (o *Operations) Do(ctx context.Context, peerID, signingID string, id OperationID, payload []byte, retry OperationRetry) ([]byte, error) {
	if ctx == nil || !operationIdentity(peerID) || !operationIdentity(signingID) || id == (OperationID{}) ||
		len(payload) > MaxOperationPayload || retry.Attempts < 1 || retry.Attempts > 10 ||
		retry.AttemptTimeout <= 0 || retry.AttemptTimeout > time.Minute {
		return nil, ErrInvalidOperation
	}
	if err := o.engine.running(); err != nil {
		return nil, err
	}

	o.mu.Lock()
	if len(o.pending) >= o.maxPending || o.pending[id] != nil {
		o.mu.Unlock()
		return nil, ErrResourceLimit
	}
	ack := &operationAck{peerID: peerID, signingID: signingID}
	o.pending[id] = ack
	o.mu.Unlock()
	defer func() {
		o.mu.Lock()
		delete(o.pending, id)
		o.mu.Unlock()
	}()

	sent := false
	var lastErr error
	for range retry.Attempts {
		if lastErr = ctx.Err(); lastErr != nil {
			break
		}
		if o.ctx.Err() != nil {
			lastErr = ErrClosed
			break
		}
		token, err := NewOperationID()
		if err != nil {
			lastErr = err
			break
		}
		reply := make(chan []byte, 1)
		o.mu.Lock()
		ack.token, ack.reply = token, reply
		o.mu.Unlock()

		lastErr = o.send(ctx, peerID, signingID, operationFrame(requestFrame, id, token, payload))
		sent = sent || lastErr == nil
		// An unavailable peer gets the same paced retry window as a lost reply.
		timer := time.NewTimer(retry.AttemptTimeout)
		select {
		case data := <-reply:
			timer.Stop()
			return data, nil
		case <-ctx.Done():
			lastErr = ctx.Err()
		case <-o.ctx.Done():
			lastErr = ErrClosed
		case <-timer.C:
			if lastErr == nil {
				lastErr = context.DeadlineExceeded
			}
		}
		timer.Stop()
	}
	if sent {
		lastErr = errors.Join(ErrOperationUncertain, lastErr)
	}
	return nil, lastErr
}

func (o *Operations) send(ctx context.Context, peerID, signer string, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if o.ctx.Err() != nil {
		return ErrClosed
	}
	gossip, err := o.engine.gossip(operationsTopic, data)
	if err != nil {
		return err
	}
	return o.engine.node.SendPinnedGossip(peerID, signer, gossip)
}

func (o *Operations) receive(m Message) {
	if len(m.Data) < operationHeader || len(m.Data) > operationHeader+MaxOperationPayload {
		return
	}
	id := OperationID(m.Data[1:17])
	token := OperationID(m.Data[17:operationHeader])
	if id == (OperationID{}) || token == (OperationID{}) {
		return
	}
	switch m.Data[0] {
	case requestFrame:
		if o.handler == nil || o.engine.node.UserIDForPeer(m.ClaimedPeerID) != hex.EncodeToString(m.SigningKey) {
			return
		}
		select {
		case o.requests <- m:
		default:
			o.requestDrops.Add(1)
		}
	case ackFrame:
		o.mu.Lock()
		defer o.mu.Unlock()
		ack := o.pending[id]
		if ack == nil || ack.token != token || ack.peerID != m.ClaimedPeerID || ack.signingID != hex.EncodeToString(m.SigningKey) {
			return
		}
		select {
		case ack.reply <- m.Data[operationHeader:]:
		default:
		}
	}
}

func (o *Operations) run() {
	for o.ctx.Err() == nil {
		select {
		case <-o.ctx.Done():
			return
		case m := <-o.requests:
			if o.ctx.Err() != nil {
				return
			}
			o.handleRequest(m)
		}
	}
}

func (o *Operations) handleRequest(m Message) {
	id := OperationID(m.Data[1:17])
	token := OperationID(m.Data[17:operationHeader])
	key := OperationKey{o.engine.networkID, o.engine.application, hex.EncodeToString(m.SigningKey), id}
	payload := m.Data[operationHeader:]
	response, err := o.store.Execute(o.ctx, key, sha256.Sum256(payload), func(ctx context.Context) ([]byte, error) {
		return o.handler(ctx, Operation{key, m.ClaimedPeerID, payload})
	})
	if err == nil && len(response) <= MaxOperationPayload {
		_ = o.send(o.ctx, m.ClaimedPeerID, key.SigningID, operationFrame(ackFrame, id, token, response))
	}
}

func operationFrame(kind byte, id, token OperationID, data []byte) []byte {
	frame := make([]byte, operationHeader+len(data))
	frame[0] = kind
	copy(frame[1:17], id[:])
	copy(frame[17:operationHeader], token[:])
	copy(frame[operationHeader:], data)
	return frame
}

func operationIdentity(id string) bool {
	if len(id) != 64 {
		return false
	}
	key, err := hex.DecodeString(id)
	return err == nil && len(key) == 32 && hex.EncodeToString(key) == id
}
