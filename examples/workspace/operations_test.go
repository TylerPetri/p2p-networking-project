package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TylerPetri/p2p-networking-project/engine"
)

func operationPair(t *testing.T, configure func(*engine.OperationConfig)) (context.Context, *engine.Engine, *engine.Engine, *transferService, *engine.Operations) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	t.Cleanup(cancel)
	sender, err := engine.GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	receiver, err := engine.GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	network := strings.Repeat("a", 64)
	cfg := settings{Network: network, Members: map[string]string{sender.PeerID(): sender.SigningID()},
		TransferMembers: map[string]bool{sender.PeerID(): true}, BulkBind: "127.0.0.1:0",
		TransferDir: filepath.Join(t.TempDir(), "state")}
	svc, err := startTransfers(ctx, cfg, receiver)
	if err != nil {
		t.Fatal(err)
	}
	b, err := engine.New(engine.Config{NetworkID: network, Application: application, Identity: receiver})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { shutdownWorkspace(b, svc) })
	bConfig, err := workspaceOperations(cfg, svc)
	if err != nil {
		t.Fatal(err)
	}
	configure(&bConfig)
	if _, err := b.EnableOperations(bConfig); err != nil {
		t.Fatal(err)
	}
	a, err := engine.New(engine.Config{NetworkID: network, Application: application, Identity: sender})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	ops, err := a.EnableOperations(engine.OperationConfig{MaxPending: 2, QueueDepth: 4})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := a.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := a.Connect(ctx, b.Address()); err != nil {
		t.Fatal(err)
	}
	return ctx, a, b, svc, ops
}

func transferTestID(i uint32) engine.OperationID {
	var id engine.OperationID
	copy(id[:], transferOperationIDPrefix)
	binary.BigEndian.PutUint32(id[4:], i)
	return id
}

func transferTestPayload(t *testing.T, kind string, m manifest) []byte {
	t.Helper()
	data, err := json.Marshal(transferRequest{kind, m})
	if err != nil {
		t.Fatal(err)
	}
	return append([]byte(transferPrefix), data...)
}

func TestWorkspaceShutdownHoldsLockUntilCoordinationExits(t *testing.T) {
	entered, canceled, release, stopped := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	ctx, _, receiver, svc, ops := operationPair(t, func(cfg *engine.OperationConfig) {
		handle := cfg.Handler
		cfg.Handler = func(ctx context.Context, op engine.Operation) ([]byte, error) {
			close(entered)
			<-ctx.Done()
			close(canceled)
			<-release
			return handle(ctx, op)
		}
	})
	defer unblock()
	payload := transferTestPayload(t, "offer", manifest{})
	go func() {
		_, _ = ops.Do(ctx, receiver.PeerID(), receiver.SigningID(), transferTestID(1),
			payload, engine.OperationRetry{Attempts: 1, AttemptTimeout: 2 * time.Second})
	}()
	await := func(ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-ctx.Done():
			t.Fatal("shutdown barrier timed out")
		}
	}
	await(entered)
	go func() {
		shutdownWorkspace(receiver, svc)
		close(stopped)
	}()
	await(canceled)
	if _, err := svc.startJob(ops, command{Action: "transfer-start"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("new work admitted during shutdown: %v", err)
	}
	await(svc.serverDone)
	if second, err := openTransferStore(svc.store.root); err == nil {
		_ = second.lock.Close()
		t.Fatal("second opener acquired directory while coordination handler was in flight")
	}
	unblock()
	await(stopped)
	reopened, err := openTransferStore(svc.store.root)
	if err != nil {
		t.Fatal(err)
	}
	_ = reopened.lock.Close()
	t.Log("coordination_handler_entered=true shutdown_canceled_handler=true bulk_server_exited=true second_open_before_handler_exit=denied second_open_after_handler_exit=accepted")
}

func TestWorkspaceTransferRetentionIsIndependent(t *testing.T) {
	var revoked atomic.Bool
	var executions atomic.Int32
	var policy map[string]bool
	ctx, _, peer, svc, ops := operationPair(t, func(cfg *engine.OperationConfig) {
		handle := cfg.Handler
		cfg.Handler = func(ctx context.Context, op engine.Operation) ([]byte, error) {
			if isTransferOperation(op.Key.ID) {
				executions.Add(1)
				if revoked.Load() {
					delete(policy, op.PeerID)
				}
			}
			return handle(ctx, op)
		}
	})
	policy = svc.settings.TransferMembers
	call := func(id engine.OperationID, data []byte) ([]byte, error) {
		t.Helper()
		return ops.Do(ctx, peer.PeerID(), peer.SigningID(), id, data,
			engine.OperationRetry{Attempts: 3, AttemptTimeout: 2 * time.Second})
	}
	m := manifest{Version: 1, ID: strings.Repeat("b", 32), Digest: digest(nil), Expires: time.Now().Add(time.Hour).Unix()}
	offer := transferTestPayload(t, "offer", m)
	resume := transferTestPayload(t, "resume", m)
	first, err := call(transferTestID(1), offer)
	var grant transferReply
	if err != nil || json.Unmarshal(first, &grant) != nil || grant.Token == "" || grant.Error != "" {
		t.Fatalf("offer: %s %v", first, err)
	}
	second, err := call(transferTestID(2), resume)
	if err != nil || !bytes.Equal(first, second) {
		t.Fatalf("resume did not return original grant: %s %v", second, err)
	}
	revoked.Store(true)
	for i := uint32(3); i <= transferResultLimit; i++ {
		denial, err := call(transferTestID(i), resume)
		var response transferReply
		if err != nil || json.Unmarshal(denial, &response) != nil || response.Error != "transfer permission denied" {
			t.Fatalf("denial %d: %s %v", i, denial, err)
		}
		if i%8 == 0 {
			replay, err := call(transferTestID(i), resume)
			if err != nil || !bytes.Equal(denial, replay) {
				t.Fatalf("denial replay %d: %s %v", i, replay, err)
			}
		}
	}
	if replay, err := call(transferTestID(1), offer); err != nil || !bytes.Equal(first, replay) {
		t.Fatalf("retained grant replay after saturation: %s %v", replay, err)
	}
	expectRefusal := func(id engine.OperationID) error {
		_, err := ops.Do(ctx, peer.PeerID(), peer.SigningID(), id, resume,
			engine.OperationRetry{Attempts: 1, AttemptTimeout: 500 * time.Millisecond})
		return err
	}
	if err := expectRefusal(transferTestID(1)); !errors.Is(err, engine.ErrOperationUncertain) {
		t.Fatalf("conflicting payload received an ACK: %v", err)
	}
	if err := expectRefusal(transferTestID(transferResultLimit + 1)); !errors.Is(err, engine.ErrOperationUncertain) {
		t.Fatalf("new request at transfer limit received an ACK: %v", err)
	}
	if executions.Load() != transferResultLimit {
		t.Fatalf("handler ran for cached or refused request: %d", executions.Load())
	}
	ordinary, err := call(engine.OperationID{1}, []byte("still available"))
	if err != nil || string(ordinary) != "ack: still available" {
		t.Fatalf("ordinary acknowledgment exhausted: %s %v", ordinary, err)
	}
	t.Logf("distinct_transfer_calls=%d acknowledged_grants=2 acknowledged_denials=%d replayed_denials=%d replayed_grants=1 payload_conflicts_refused=1 at_limit_refused=1 ordinary_acks=1",
		transferResultLimit+1, transferResultLimit-2, transferResultLimit/8)
}
