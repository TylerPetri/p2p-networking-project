package engine

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func qualificationEngine(t *testing.T, netID string, identity *Identity, cfg *OperationConfig) (*Engine, *Operations) {
	t.Helper()
	e, err := New(Config{NetworkID: netID, Application: "qualification", Identity: identity})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Close() })
	var operations *Operations
	if cfg != nil {
		operations, err = e.EnableOperations(*cfg)
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := e.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	return e, operations
}

func qualificationNetwork(t *testing.T) string {
	t.Helper()
	id, err := NewNetworkID()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func qualificationID(t *testing.T) OperationID {
	t.Helper()
	id, err := NewOperationID()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func qualificationConnect(t *testing.T, a, b *Engine) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := a.Connect(ctx, b.Address()); err != nil {
		t.Fatal(err)
	}
}

func qualificationReceive(t *testing.T, e *Engine) Message {
	t.Helper()
	select {
	case msg := <-e.Messages():
		return msg
	case <-time.After(3 * time.Second):
		t.Fatal("receive timeout")
		return Message{}
	}
}

func qualificationWait(t *testing.T, ready func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !ready() {
		if time.Now().After(deadline) {
			t.Fatal("condition timeout")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestOperationLostResponseAndStaleCorrelation(t *testing.T) {
	ctx := context.Background()
	netID := qualificationNetwork(t)
	a, operations := qualificationEngine(t, netID, nil, &OperationConfig{MaxPending: 1, QueueDepth: 1})
	b, _ := qualificationEngine(t, netID, nil, nil)
	qualificationConnect(t, a, b)
	id := qualificationID(t)
	store, err := NewMemoryOperationStore(1)
	if err != nil {
		t.Fatal(err)
	}
	var effects int
	var oldToken OperationID
	// The fixture consumes requests from a real peer and chooses when to send
	// responses. No TCP segments are dropped.
	commit := func(m Message) OperationID {
		t.Helper()
		if len(m.Data) != operationHeader+1 || OperationID(m.Data[1:17]) != id || m.Data[operationHeader] != 'x' {
			t.Fatalf("invalid request: %+v", m)
		}
		_, err := store.Execute(ctx, OperationKey{NetworkID: netID, Application: "qualification", SigningID: a.SigningID(), ID: id},
			[32]byte{1}, func(context.Context) ([]byte, error) {
				effects++
				return []byte("committed"), nil
			})
		if err != nil {
			t.Fatal(err)
		}
		return OperationID(m.Data[17:operationHeader])
	}
	first := make(chan error, 1)
	go func() {
		_, err := operations.Do(ctx, b.PeerID(), b.SigningID(), id, []byte("x"), OperationRetry{1, 100 * time.Millisecond})
		first <- err
	}()
	oldToken = commit(qualificationReceive(t, b))
	if err := <-first; !errors.Is(err, ErrOperationUncertain) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}

	// Sever the actual TCP session and replace it before retrying the same ID.
	if err := b.Disconnect(a.PeerID()); err != nil {
		t.Fatal(err)
	}
	qualificationWait(t, func() bool { return len(a.Peers()) == 0 })
	qualificationConnect(t, a, b)
	result := make(chan error, 1)
	go func() {
		reply, err := operations.Do(ctx, b.PeerID(), b.SigningID(), id, []byte("x"), OperationRetry{1, 2 * time.Second})
		if err == nil && string(reply) != "committed" {
			err = errors.New("stale response accepted")
		}
		result <- err
	}()
	token := commit(qualificationReceive(t, b))
	if token == oldToken || effects != 1 {
		t.Fatalf("token reused or duplicate effect: %d", effects)
	}
	if err := b.Send(ctx, a.PeerID(), operationsTopic, operationFrame(ackFrame, id, oldToken, []byte("stale"))); err != nil {
		t.Fatal(err)
	}
	if err := b.Send(ctx, a.PeerID(), "barrier", nil); err != nil {
		t.Fatal(err)
	}
	if m := qualificationReceive(t, a); m.Topic != "barrier" {
		t.Fatal(m)
	}
	select {
	case err := <-result:
		t.Fatalf("late ack resolved the replacement attempt: %v", err)
	default:
	}
	if err := b.Send(ctx, a.PeerID(), operationsTopic, operationFrame(ackFrame, id, token, []byte("committed"))); err != nil {
		t.Fatal(err)
	}
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	t.Logf("accepted=%d requests=2 withheld_ack=1 stale_ack=1 successful_ack=1", effects)
}

func TestOperationReceiverCancellationAndRetry(t *testing.T) {
	netID := qualificationNetwork(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	a, operations := qualificationEngine(t, netID, nil, &OperationConfig{MaxPending: 1, QueueDepth: 1})
	store, err := NewMemoryOperationStore(1)
	if err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	var calls atomic.Int32
	b, _ := qualificationEngine(t, netID, nil, &OperationConfig{MaxPending: 1, QueueDepth: 1, Store: store,
		Handler: func(ctx context.Context, op Operation) ([]byte, error) {
			if calls.Add(1) == 1 {
				close(entered)
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return op.Payload, nil
		}})
	qualificationConnect(t, a, b)
	id := qualificationID(t)
	done := make(chan error, 1)
	attemptCtx, stopAttempt := context.WithCancel(ctx)
	defer stopAttempt()
	go func() {
		_, err := operations.Do(attemptCtx, b.PeerID(), b.SigningID(), id, nil, OperationRetry{2, time.Second})
		done <- err
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	// Fill the single waiting request slot, then send another request.
	for i := 0; i < 2; i++ {
		if err := a.Send(ctx, b.PeerID(), operationsTopic, operationFrame(requestFrame, qualificationID(t), qualificationID(t), nil)); err != nil {
			t.Fatal(err)
		}
	}
	qualificationWait(t, func() bool { return b.QueueStats().OperationRequestDrops == 1 })
	stopAttempt()
	if err := <-done; !errors.Is(err, ErrOperationUncertain) || !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 || b.QueueStats().ConnectionSlots != 0 {
		t.Fatalf("shutdown ran queued operations or retained sockets: calls=%d %+v", calls.Load(), b.QueueStats())
	}
}

func TestOperationBoundedAutomaticRetry(t *testing.T) {
	netID := qualificationNetwork(t)
	a, operations := qualificationEngine(t, netID, nil, &OperationConfig{MaxPending: 1, QueueDepth: 1})
	b, _ := qualificationEngine(t, netID, nil, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	qualificationConnect(t, a, b)
	id := qualificationID(t)
	done := make(chan error, 1)
	go func() {
		result, err := operations.Do(ctx, b.PeerID(), b.SigningID(), id, nil, OperationRetry{2, 300 * time.Millisecond})
		if err == nil && string(result) != "ok" {
			err = errors.New("incorrect result")
		}
		done <- err
	}()
	first := qualificationReceive(t, b)
	second := qualificationReceive(t, b)
	token := OperationID(second.Data[17:operationHeader])
	if OperationID(first.Data[1:17]) != id || OperationID(second.Data[1:17]) != id ||
		token == OperationID(first.Data[17:operationHeader]) {
		t.Fatal("retry did not preserve operation identity with a fresh token")
	}
	if err := b.Send(ctx, a.PeerID(), operationsTopic, operationFrame(ackFrame, id, token, []byte("ok"))); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestOperationPeerTerminationDuringAttempt(t *testing.T) {
	netID := qualificationNetwork(t)
	a, operations := qualificationEngine(t, netID, nil, &OperationConfig{MaxPending: 1, QueueDepth: 1})
	b, _ := qualificationEngine(t, netID, nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	qualificationConnect(t, a, b)
	id := qualificationID(t)
	done := make(chan error, 1)
	go func() {
		_, err := operations.Do(ctx, b.PeerID(), b.SigningID(), id, nil, OperationRetry{2, time.Second})
		done <- err
	}()
	_ = qualificationReceive(t, b)
	if _, err := operations.Do(ctx, b.PeerID(), b.SigningID(), qualificationID(t), nil, OperationRetry{1, time.Second}); !errors.Is(err, ErrResourceLimit) {
		t.Fatal("pending operation budget not enforced", err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	qualificationWait(t, func() bool { return len(a.Peers()) == 0 })
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, ErrOperationUncertain) || !errors.Is(err, ErrClosed) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("shutdown did not release operation waiter")
	}
}

func TestOperationMemoryStoreCapacityAndConflict(t *testing.T) {
	store, err := NewMemoryOperationStore(1)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	key := OperationKey{ID: qualificationID(t)}
	calls := 0
	handler := func(context.Context) ([]byte, error) {
		calls++
		return []byte("result"), nil
	}
	digest := [32]byte{1}
	reply, err := store.Execute(ctx, key, digest, handler)
	if err != nil {
		t.Fatal(err)
	}
	reply[0] = 0
	if _, err := store.Execute(ctx, OperationKey{ID: qualificationID(t)}, digest, handler); !errors.Is(err, ErrResourceLimit) {
		t.Fatal(err)
	}
	if _, err := store.Execute(ctx, key, [32]byte{2}, handler); !errors.Is(err, ErrOperationConflict) {
		t.Fatal(err)
	}
	reply, err = store.Execute(ctx, key, digest, handler)
	if err != nil || string(reply) != "result" || calls != 1 {
		t.Fatal(string(reply), calls, err)
	}
}
