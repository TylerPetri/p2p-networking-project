package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/TylerPetri/p2p-networking-project/engine"
)

func testTransfer(t *testing.T) (*transferService, engine.StreamPeer, engine.Operation, manifest, []byte) {
	t.Helper()
	receiver, err := engine.GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	sender, err := engine.GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	peer := engine.StreamPeer{PeerID: sender.PeerID(), SigningID: sender.SigningID()}
	store, err := openTransferStore(filepath.Join(t.TempDir(), "private"))
	if err != nil {
		t.Fatal(err)
	}
	service := &transferService{store: store, ctx: context.Background(), settings: settings{
		TransferMembers: map[string]bool{peer.PeerID: true}, Members: map[string]string{peer.PeerID: peer.SigningID},
	}, scope: engine.StreamConfig{Identity: receiver, NetworkID: strings.Repeat("a", 64), Application: application}}
	t.Cleanup(func() { _ = service.store.lock.Close() })
	content := bytes.Repeat([]byte("data"), chunkBytes/4+1)
	m := manifest{
		Version: 1, ID: strings.Repeat("b", 32), Size: int64(len(content)),
		Chunks: []string{digest(content[:chunkBytes]), digest(content[chunkBytes:])},
		Digest: digest(content), Expires: time.Now().Add(time.Hour).Unix(),
	}
	op := engine.Operation{PeerID: peer.PeerID, Key: engine.OperationKey{
		NetworkID: service.scope.NetworkID, Application: application, SigningID: peer.SigningID,
	}}
	return service, peer, op, m, content
}

func beginFixture(t *testing.T, tfer *transferService, sender engine.StreamPeer, m manifest, grant transferReply) (net.Conn, <-chan error) {
	t.Helper()
	server, client := net.Pipe()
	t.Cleanup(func() { _ = client.Close(); _ = server.Close() })
	_ = client.SetDeadline(time.Now().Add(4 * time.Second))
	_ = server.SetDeadline(time.Now().Add(4 * time.Second))
	done := make(chan error, 1)
	go func() {
		defer server.Close()
		done <- tfer.receive(context.Background(), sender, server)
	}()
	if err := writePacket(client, streamRequest{m.ID, m.key(), grant.Token}); err != nil {
		t.Fatal(err)
	}
	return client, done
}

func expectProgress(t *testing.T, client io.Reader, next int, complete bool) {
	t.Helper()
	var reply transferReply
	if err := readPacket(client, &reply); err != nil || reply.Next != next || reply.Complete != complete || reply.Error != "" {
		t.Fatalf("progress %+v: %v", reply, err)
	}
}

func sendTestChunk(t *testing.T, client io.Writer, index int, data []byte) {
	t.Helper()
	frame := append(binary.BigEndian.AppendUint32(nil, uint32(index)), data...)
	if _, err := client.Write(frame); err != nil {
		t.Fatal(err)
	}
}

func TestTransferRecoveryMidChunkAndLostCompletion(t *testing.T) {
	svc, peer, op, m, file := testTransfer(t)
	grant, err := svc.grant(op, transferRequest{"offer", m})
	if err != nil {
		t.Fatal(err)
	}
	repeat, err := svc.grant(op, transferRequest{"offer", m})
	if err != nil || grant != repeat {
		t.Fatal("offer was not idempotent", repeat, err)
	}
	client, done := beginFixture(t, svc, peer, m, grant)
	expectProgress(t, client, 0, false)
	sendTestChunk(t, client, 0, file[:chunkBytes])
	expectProgress(t, client, 1, false)
	sendTestChunk(t, client, 1, file[chunkBytes:chunkBytes+1])
	_ = client.Close()
	if err := <-done; !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal(err)
	}
	reopen := func() {
		t.Helper()
		root := svc.store.root
		if err := svc.store.lock.Close(); err != nil {
			t.Fatal(err)
		}
		svc.store, err = openTransferStore(root)
		if err != nil {
			t.Fatal(err)
		}
	}
	// Model a crash after a write reached disk but before the progress record.
	if err := os.WriteFile(svc.store.path(m.ID, ".part"), file, 0600); err != nil {
		t.Fatal(err)
	}
	reopen()
	grant, err = svc.grant(op, transferRequest{"resume", m})
	if err != nil || grant.Next != 1 {
		t.Fatal(grant, err)
	}
	client, done = beginFixture(t, svc, peer, m, grant)
	expectProgress(t, client, 1, false)
	sendTestChunk(t, client, 1, file[chunkBytes:])
	// Wait for commit without reading the final response, then lose that response.
	deadline := time.Now().Add(time.Second)
	for {
		record, err := loadRecord[receiverRecord](svc.store.path(m.ID, ".incoming"))
		if err == nil && record.Complete {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("completion record did not become durable")
		}
		time.Sleep(time.Millisecond)
	}
	_ = client.Close()
	if err := <-done; err == nil {
		t.Fatal("completion response unexpectedly arrived")
	}
	reopen()
	grant, err = svc.grant(op, transferRequest{"resume", m})
	if err != nil || !grant.Complete {
		t.Fatal(grant, err)
	}
	data, err := os.ReadFile(svc.store.path(m.ID, ".file"))
	if err != nil || digest(data) != m.Digest {
		t.Fatal("final digest mismatch", err)
	}
	t.Log("durable_chunks_before_resume=1 partial_chunk_committed=false lost_completion_reconciled=true final_digest_verified=true")
}

func TestTransferRejectsInvalidChunksAndConflictingOffer(t *testing.T) {
	svc, peer, op, m, file := testTransfer(t)
	grant, err := svc.grant(op, transferRequest{"offer", m})
	if err != nil {
		t.Fatal(err)
	}
	changed := m
	changed.Digest = strings.Repeat("c", 64)
	if _, err := svc.grant(op, transferRequest{"offer", changed}); err == nil {
		t.Fatal("accepted conflicting offer")
	}
	if _, err := svc.grant(op, transferRequest{"resume", changed}); err == nil {
		t.Fatal("accepted mismatching manifest on resume")
	}
	for _, scenario := range []string{"reordered", "corrupt", "duplicate"} {
		t.Run(scenario, func(t *testing.T) {
			client, done := beginFixture(t, svc, peer, m, grant)
			expectProgress(t, client, 0, false)
			switch scenario {
			case "reordered":
				sendTestChunk(t, client, 1, nil)
			case "corrupt":
				sendTestChunk(t, client, 0, make([]byte, chunkBytes))
			case "duplicate":
				sendTestChunk(t, client, 0, file[:chunkBytes])
				expectProgress(t, client, 1, false)
				sendTestChunk(t, client, 0, nil)
			}
			if err := <-done; err == nil {
				t.Fatal("invalid chunk accepted")
			}
		})
	}
	svc.settings.TransferMembers[peer.PeerID] = false
	if _, err := svc.grant(op, transferRequest{"resume", m}); err == nil {
		t.Fatal("revoked member could resume")
	}
	if _, err := svc.claim(streamRequest{m.ID, m.key(), grant.Token}, peer); err == nil {
		t.Fatal("revoked member could reuse grant")
	}
}

func TestTransferQuotaAndPublicationRecovery(t *testing.T) {
	svc, _, op, m, file := testTransfer(t)
	large := m
	large.Size = fileLimit
	large.Chunks = make([]string, fileLimit/chunkBytes)
	for i := range large.Chunks {
		large.Chunks[i] = m.Chunks[0]
	}
	for i := 1; i <= diskLimit/fileLimit+1; i++ {
		large.ID = strings.Repeat(string(rune('0'+i)), 32)
		_, err := svc.grant(op, transferRequest{"offer", large})
		if i <= diskLimit/fileLimit && err != nil || i > diskLimit/fileLimit && err == nil {
			t.Fatalf("quota check %d: %v", i, err)
		}
	}
	// Build the recoverable state after publication but before the completion
	// record. The final path and staging path must still refer to one inode.
	s := svc.store
	record := receiverRecord{Manifest: m, Next: len(m.Chunks), Publishing: true}
	part, final := s.path(m.ID, ".part"), s.path(m.ID, ".file")
	if err := os.WriteFile(part, file, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(final, []byte("local destination"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.reconcile(&record); err == nil {
		t.Fatal("destination conflict was overwritten")
	}
	if err := os.Remove(final); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(part, final); err != nil {
		t.Fatal(err)
	}
	if err := s.reconcile(&record); err != nil || !record.Complete {
		t.Fatal(record.Complete, err)
	}
}
