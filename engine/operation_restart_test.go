package engine

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// The synthetic effect and its completion record are the same file. This
// fixture models one atomic logical transaction across orderly process exit.
type fileOperationFixture string

type fileEffect struct {
	Digest [32]byte
	Reply  []byte
}

func (s fileOperationFixture) Execute(ctx context.Context, key OperationKey, digest [32]byte, handler func(context.Context) ([]byte, error)) ([]byte, error) {
	path := filepath.Join(string(s), key.NetworkID+"-"+key.Application+"-"+key.SigningID+fmt.Sprintf("-%x", key.ID))
	data, err := os.ReadFile(path)
	if err == nil {
		var effect fileEffect
		if err := json.Unmarshal(data, &effect); err != nil {
			return nil, err
		}
		if effect.Digest != digest {
			return nil, ErrOperationConflict
		}
		return effect.Reply, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	reply, err := handler(ctx)
	if err != nil {
		return nil, err
	}
	if len(reply) > MaxOperationPayload {
		return nil, ErrInvalidOperation
	}
	data, err = json.Marshal(fileEffect{digest, reply})
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(path+".pending", data, 0600); err != nil {
		return nil, err
	}
	if err := os.Rename(path+".pending", path); err != nil {
		return nil, err
	}
	return reply, nil
}

func TestOperationProcessFixture(t *testing.T) {
	dir := os.Getenv("P2P_OPERATION_FIXTURE_DIR")
	if dir == "" {
		t.Skip("subprocess fixture")
	}
	identity, err := LoadOrCreateIdentity(filepath.Join(dir, "identity.json"))
	if err != nil {
		t.Fatal(err)
	}
	n, _ := qualificationEngine(t, os.Getenv("P2P_OPERATION_FIXTURE_NETWORK"), identity, &OperationConfig{
		MaxPending: 1, QueueDepth: 1, Store: fileOperationFixture(dir),
		Handler: func(_ context.Context, _ Operation) ([]byte, error) {
			return []byte(os.Getenv("P2P_OPERATION_FIXTURE_GENERATION")), nil
		},
	})
	fmt.Printf("%s %s %s\n", n.Address(), n.PeerID(), n.SigningID())
	_, _ = io.Copy(io.Discard, os.Stdin)
}

func TestOperationProcessRestart(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	dir := t.TempDir()
	netID := qualificationNetwork(t)
	a, operations := qualificationEngine(t, netID, nil, &OperationConfig{MaxPending: 1, QueueDepth: 1})
	start := func(generation string) (addr, peer, signer string, stop func()) {
		t.Helper()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestOperationProcessFixture$")
		cmd.Env = append(os.Environ(), "P2P_OPERATION_FIXTURE_DIR="+dir,
			"P2P_OPERATION_FIXTURE_NETWORK="+netID, "P2P_OPERATION_FIXTURE_GENERATION="+generation)
		stdin, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		stop = func() {
			_ = stdin.Close()
			_, _ = io.Copy(io.Discard, stdout)
			if err := cmd.Wait(); err != nil {
				t.Errorf("fixture exit: %v: %s", err, stderr.String())
			}
		}
		t.Cleanup(func() {
			if cmd.ProcessState == nil {
				stop()
			}
		})
		line, err := bufio.NewReader(stdout).ReadString('\n')
		if err != nil {
			t.Fatalf("fixture readiness: %v", err)
		}
		if _, err := fmt.Sscan(line, &addr, &peer, &signer); err != nil {
			t.Fatal(err)
		}
		if err := a.Connect(ctx, addr); err != nil {
			t.Fatal(err)
		}
		return addr, peer, signer, stop
	}
	_, peer, signer, stop := start("first-process")
	id := qualificationID(t)
	payload := []byte("durable-effect")
	call := func(data []byte, timeout time.Duration) ([]byte, error) {
		return operations.Do(ctx, peer, signer, id, data, OperationRetry{1, timeout})
	}
	if result, err := call(payload, time.Second); err != nil || string(result) != "first-process" {
		t.Fatal(string(result), err)
	}
	stop()
	qualificationWait(t, func() bool { return len(a.Peers()) == 0 })
	_, restartedPeer, restartedSigner, stop := start("second-process")
	if restartedPeer != peer || restartedSigner != signer {
		t.Fatal("identity changed after restart")
	}
	if result, err := call(payload, time.Second); err != nil || string(result) != "first-process" {
		t.Fatal("duplicate executed after restart", string(result), err)
	}
	if _, err := call([]byte("changed"), 100*time.Millisecond); !errors.Is(err, ErrOperationUncertain) {
		t.Fatal("conflicting payload accepted", err)
	}
	stop()
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 2 {
		t.Fatalf("expected identity and one committed effect: %v %v", files, err)
	}
	t.Log("sequential_receiver_processes=2 committed_effect_files=1 original_response_replayed=true conflicting_payload_acknowledged=false")
}
