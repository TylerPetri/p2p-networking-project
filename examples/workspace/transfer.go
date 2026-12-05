package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/TylerPetri/p2p-networking-project/engine"
)

const (
	transferPrefix = "workspace-transfer-v1\n"
	streamProtocol = "workspace-file-v1"
	bulkTimeout    = 60 * time.Second
)

type transferRequest struct {
	Kind     string
	Manifest manifest
}

type streamRequest struct{ ID, ManifestDigest, Token string }

type transferReply struct {
	Next         int
	Complete     bool
	Token, Error string
}

type transferService struct {
	store      *transferStore
	scope      engine.StreamConfig
	settings   settings
	ctx        context.Context
	cancel     context.CancelFunc
	listener   *net.TCPListener
	serverDone chan struct{}
	mu         sync.Mutex
	job        *sendJob
}

type sendJob struct {
	id     string
	cancel context.CancelFunc
	done   chan struct{}
	err    error
}

func startTransfers(ctx context.Context, cfg settings, identity *engine.Identity) (*transferService, error) {
	if cfg.TransferDir == "" && cfg.BulkBind == "" {
		return nil, nil
	}
	if cfg.TransferDir == "" || len(cfg.TransferMembers) == 0 {
		return nil, errors.New("transfer requires a private directory and explicit transfer members")
	}
	store, err := openTransferStore(cfg.TransferDir)
	if err != nil {
		return nil, err
	}
	life, cancel := context.WithCancel(ctx)
	t := &transferService{
		store: store, scope: engine.StreamConfig{Identity: identity, NetworkID: cfg.Network,
			Application: application, Protocol: streamProtocol, Timeout: bulkTimeout},
		settings: cfg, ctx: life, cancel: cancel,
	}
	if cfg.BulkBind == "" {
		return t, nil
	}
	addr, err := net.ResolveTCPAddr("tcp", cfg.BulkBind)
	if err != nil {
		t.cancel()
		_ = store.lock.Close()
		return nil, err
	}
	t.listener, err = net.ListenTCP("tcp", addr)
	if err != nil {
		t.cancel()
		_ = store.lock.Close()
		return nil, err
	}
	t.serverDone = make(chan struct{})
	go func() {
		defer close(t.serverDone)
		_ = engine.ServeStreams(life, t.listener, t.scope, 2, t.approved, t.serve)
	}()
	return t, nil
}

// shutdownWorkspace keeps the directory lock until both control and bulk
// handlers, including the sender job, have stopped touching durable state.
func shutdownWorkspace(node *engine.Engine, t *transferService) {
	if t != nil {
		t.cancel()
	}
	_ = node.Close()
	if t == nil {
		return
	}
	if t.serverDone != nil {
		<-t.serverDone
	}
	t.mu.Lock()
	job := t.job
	t.mu.Unlock()
	if job != nil {
		<-job.done
	}
	_ = t.store.lock.Close()
}

func (t *transferService) approved(peer engine.StreamPeer) bool {
	return t.settings.TransferMembers[peer.PeerID] && t.settings.Members[peer.PeerID] == peer.SigningID
}

func transferError(err error) string {
	var path *os.PathError
	var link *os.LinkError
	if errors.As(err, &path) || errors.As(err, &link) {
		return "receiver filesystem operation failed"
	}
	return err.Error()
}

func (t *transferService) coordinate(op engine.Operation) []byte {
	var req transferRequest
	var response transferReply
	if t == nil || t.listener == nil {
		response.Error = "receiver bulk transfer is disabled"
	} else if json.Unmarshal(bytes.TrimPrefix(op.Payload, []byte(transferPrefix)), &req) != nil {
		response.Error = "invalid transfer request"
	} else {
		var err error
		response, err = t.grant(op, req)
		if err != nil {
			response.Error = transferError(err)
		}
	}
	data, _ := json.Marshal(response)
	return data
}

func (t *transferService) grant(op engine.Operation, req transferRequest) (transferReply, error) {
	var out transferReply
	sender := engine.StreamPeer{PeerID: op.PeerID, SigningID: op.Key.SigningID}
	if !t.approved(sender) || op.Key.NetworkID != t.scope.NetworkID || op.Key.Application != application {
		return out, errors.New("transfer permission denied")
	}
	if req.Kind != "offer" && req.Kind != "resume" {
		return out, errors.New("unsupported transfer request")
	}
	m := req.Manifest
	if err := m.validate(time.Now()); err != nil {
		return out, err
	}
	s := t.store
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := t.ctx.Err(); err != nil {
		return out, err
	}
	path := s.path(m.ID, ".incoming")
	record, err := loadRecord[receiverRecord](path)
	if errors.Is(err, os.ErrNotExist) && req.Kind == "offer" {
		if err := s.reserve(".incoming", m.Size); err != nil {
			return out, err
		}
		var token [32]byte
		if _, err := rand.Read(token[:]); err != nil {
			return out, err
		}
		record = receiverRecord{
			Manifest: m, ManifestDigest: m.key(), Token: hex.EncodeToString(token[:]),
			Sender: sender.PeerID, SenderSigner: sender.SigningID,
			Receiver: t.scope.Identity.PeerID(), ReceiverSigner: t.scope.Identity.SigningID(),
			Network: t.scope.NetworkID, Application: application,
		}
		if err := s.save(path, record); err != nil {
			return out, err
		}
	} else if errors.Is(err, os.ErrNotExist) {
		return out, errMissingOffer
	} else if err != nil {
		return out, err
	}
	if !t.bound(record, sender) || record.ManifestDigest != m.key() {
		return out, errors.New("conflicting transfer ID or manifest")
	}
	if s.busy[m.ID] {
		return out, errors.New("transfer already active")
	}
	if err := s.reconcile(&record); err != nil {
		return out, err
	}
	return transferReply{Next: record.Next, Complete: record.Complete, Token: record.Token}, nil
}

func (t *transferService) bound(r receiverRecord, sender engine.StreamPeer) bool {
	return t.approved(sender) && r.Sender == sender.PeerID && r.SenderSigner == sender.SigningID &&
		r.Receiver == t.scope.Identity.PeerID() && r.ReceiverSigner == t.scope.Identity.SigningID() &&
		r.Network == t.scope.NetworkID && r.Application == application
}

func readPacket(stream io.Reader, out any) error {
	var header [2]byte
	if _, err := io.ReadFull(stream, header[:]); err != nil {
		return err
	}
	size := binary.BigEndian.Uint16(header[:])
	if size == 0 || size > 2048 {
		return errors.New("invalid bulk control frame size")
	}
	data := make([]byte, size)
	if _, err := io.ReadFull(stream, data); err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}

func writePacket(stream io.Writer, data any) error {
	payload, err := json.Marshal(data)
	if err != nil {
		return err
	}
	if len(payload) > 2048 {
		return errors.New("bulk control frame too large")
	}
	frame := binary.BigEndian.AppendUint16(nil, uint16(len(payload)))
	_, err = stream.Write(append(frame, payload...))
	return err
}

func (t *transferService) claim(req streamRequest, peer engine.StreamPeer) (receiverRecord, error) {
	if !hexSize(req.ID, 16) {
		return receiverRecord{}, errors.New("invalid transfer ID")
	}
	s := t.store
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := t.ctx.Err(); err != nil {
		return receiverRecord{}, err
	}
	r, err := loadRecord[receiverRecord](s.path(req.ID, ".incoming"))
	if err != nil || !t.bound(r, peer) || !hexSize(req.Token, 32) || req.Token != r.Token ||
		req.ManifestDigest != r.ManifestDigest || r.Manifest.ID != req.ID || r.Manifest.validate(time.Now()) != nil {
		return receiverRecord{}, errors.New("invalid or expired transfer grant")
	}
	if s.busy[req.ID] {
		return receiverRecord{}, errors.New("transfer already active")
	}
	if err := s.reconcile(&r); err != nil {
		return receiverRecord{}, err
	}
	s.busy[req.ID] = true
	return r, nil
}

func (t *transferService) serve(ctx context.Context, peer engine.StreamPeer, stream io.ReadWriteCloser) {
	if err := t.receive(ctx, peer, stream); err != nil {
		_ = writePacket(stream, transferReply{Error: transferError(err)})
	}
}

func (t *transferService) receive(ctx context.Context, peer engine.StreamPeer, stream io.ReadWriteCloser) error {
	var req streamRequest
	if err := readPacket(stream, &req); err != nil {
		return err
	}
	r, err := t.claim(req, peer)
	if err != nil {
		return err
	}
	s := t.store
	defer func() {
		s.mu.Lock()
		delete(s.busy, req.ID)
		s.mu.Unlock()
	}()
	if r.Complete {
		return writePacket(stream, transferReply{Next: r.Next, Complete: true})
	}
	f, err := os.OpenFile(s.path(req.ID, ".part"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	for r.Next < len(r.Manifest.Chunks) {
		if err := writePacket(stream, transferReply{Next: r.Next}); err != nil {
			return err
		}
		var header [4]byte
		if _, err := io.ReadFull(stream, header[:]); err != nil {
			return err
		}
		if binary.BigEndian.Uint32(header[:]) != uint32(r.Next) {
			return errors.New("duplicate or reordered chunk")
		}
		chunk := make([]byte, r.Manifest.length(r.Next))
		if _, err := io.ReadFull(stream, chunk); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if r.Manifest.Expires <= time.Now().Unix() {
			return errors.New("transfer grant expired")
		}
		if err := s.appendChunk(&r, f, r.Next, chunk); err != nil {
			return err
		}
	}
	if err := s.publish(&r, f); err != nil {
		return err
	}
	return writePacket(stream, transferReply{Next: r.Next, Complete: true})
}

func (t *transferService) startJob(ops *engine.Operations, req command) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := t.ctx.Err(); err != nil {
		return "", err
	}
	if t.job != nil {
		select {
		case <-t.job.done:
		default:
			return "", errors.New("outbound transfer already active")
		}
	}
	id := req.ID
	if req.Action == "transfer-start" && id == "" {
		random, err := engine.NewOperationID()
		if err != nil {
			return "", err
		}
		id = hex.EncodeToString(random[:])
	}
	if !hexSize(id, 16) || id == strings.Repeat("0", 32) {
		return "", errors.New("invalid transfer ID")
	}
	ctx, cancel := context.WithTimeout(t.ctx, bulkTimeout+8*time.Second)
	job := &sendJob{id: id, cancel: cancel, done: make(chan struct{})}
	t.job = job
	go func() {
		defer close(job.done)
		defer cancel()
		job.err = t.send(ctx, ops, req, id)
	}()
	return id, nil
}

func (t *transferService) intent(req command, id string) (senderRecord, error) {
	path := t.store.path(id, ".outgoing")
	intent, err := loadRecord[senderRecord](path)
	if err == nil || !errors.Is(err, os.ErrNotExist) || req.Action == "transfer-resume" {
		if err == nil && req.Action == "transfer-start" {
			return senderRecord{}, errors.New("transfer ID exists; use transfer-resume")
		}
		return intent, err
	}
	target := engine.StreamPeer{PeerID: req.Peer, SigningID: t.settings.Members[req.Peer]}
	if !t.approved(target) || t.settings.BulkPeers[req.Peer] == "" {
		return senderRecord{}, errors.New("peer lacks transfer permission or a configured bulk endpoint")
	}
	source, err := filepath.Abs(req.Path)
	if err != nil {
		return senderRecord{}, err
	}
	m, err := inspectFile(source, id, time.Now().Add(transferLifetime).Unix())
	if err != nil {
		return senderRecord{}, err
	}
	t.store.mu.Lock()
	defer t.store.mu.Unlock()
	if err := t.store.reserve(".outgoing", 0); err != nil {
		return senderRecord{}, err
	}
	intent = senderRecord{m, source, target.PeerID, target.SigningID,
		t.scope.Identity.PeerID(), t.scope.Identity.SigningID(), t.scope.NetworkID, application}
	return intent, t.store.save(path, intent)
}

func (t *transferService) send(ctx context.Context, ops *engine.Operations, req command, id string) error {
	intent, err := t.intent(req, id)
	if err != nil {
		return err
	}
	target := engine.StreamPeer{PeerID: intent.Receiver, SigningID: intent.ReceiverSigner}
	if !t.approved(target) || intent.Sender != t.scope.Identity.PeerID() || intent.SenderSigner != t.scope.Identity.SigningID() ||
		intent.Network != t.scope.NetworkID || intent.Application != application || intent.Manifest.ID != id {
		return errors.New("stored transfer identity or permission mismatch")
	}
	m, err := inspectFile(intent.Path, id, intent.Manifest.Expires)
	if err != nil {
		return err
	}
	if m.key() != intent.Manifest.key() {
		return errors.New("source no longer matches persisted manifest")
	}
	kind := "offer"
	if req.Action == "transfer-resume" {
		kind = "resume"
	}
	response, err := requestGrant(ctx, ops, target, kind, m)
	if errors.Is(err, errMissingOffer) && kind == "resume" {
		response, err = requestGrant(ctx, ops, target, "offer", m)
	}
	if err != nil || response.Complete {
		return err
	}
	stream, err := engine.DialStream(ctx, t.settings.BulkPeers[target.PeerID], t.scope, target)
	if err != nil {
		return err
	}
	defer stream.Close()
	if err := writePacket(stream, streamRequest{id, m.key(), response.Token}); err != nil {
		return err
	}
	return sendChunks(stream, intent.Path, m)
}

var errMissingOffer = errors.New("receiver has no offer")

func requestGrant(ctx context.Context, ops *engine.Operations, peer engine.StreamPeer, kind string, m manifest) (transferReply, error) {
	operationID, err := engine.NewOperationID()
	if err != nil {
		return transferReply{}, err
	}
	copy(operationID[:], transferOperationIDPrefix)
	data, err := json.Marshal(transferRequest{kind, m})
	if err != nil {
		return transferReply{}, err
	}
	reply, err := ops.Do(ctx, peer.PeerID, peer.SigningID, operationID, append([]byte(transferPrefix), data...),
		engine.OperationRetry{Attempts: 2, AttemptTimeout: 2 * time.Second})
	var out transferReply
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(reply, &out); err != nil {
		return out, err
	}
	if out.Error == errMissingOffer.Error() {
		return out, errMissingOffer
	}
	if out.Error != "" {
		return out, errors.New(out.Error)
	}
	if !hexSize(out.Token, 32) || out.Next < 0 || out.Next > len(m.Chunks) || (out.Complete && out.Next != len(m.Chunks)) {
		return out, errors.New("invalid receiver grant response")
	}
	return out, nil
}

func sendChunks(stream io.ReadWriter, path string, m manifest) error {
	f, _, err := openSource(path)
	if err != nil {
		return err
	}
	defer f.Close()
	expected := -1
	for {
		var response transferReply
		if err := readPacket(stream, &response); err != nil {
			return err
		}
		if response.Error != "" {
			return errors.New(response.Error)
		}
		index := response.Next
		if index < 0 || index > len(m.Chunks) || (expected != -1 && index != expected) {
			return errors.New("invalid receiver chunk progression")
		}
		if response.Complete && index == len(m.Chunks) {
			return nil
		}
		if index == len(m.Chunks) {
			return errors.New("missing completion response")
		}
		payload := make([]byte, 4+m.length(index))
		binary.BigEndian.PutUint32(payload, uint32(index))
		if _, err := f.ReadAt(payload[4:], m.prefix(index)); err != nil {
			return err
		}
		if digest(payload[4:]) != m.Chunks[index] {
			return fmt.Errorf("source changed while reading chunk %d", index)
		}
		if _, err := stream.Write(payload); err != nil {
			return err
		}
		expected = index + 1
	}
}

func (t *transferService) command(ops *engine.Operations, req command) (map[string]any, error) {
	out := make(map[string]any)
	if t == nil {
		return out, errors.New("file transfer is disabled")
	}
	switch req.Action {
	case "transfer-start", "transfer-resume":
		id, err := t.startJob(ops, req)
		out["id"] = id
		return out, err
	case "transfer-received":
		if !hexSize(req.ID, 16) {
			return out, errors.New("invalid transfer ID")
		}
		record, err := loadRecord[receiverRecord](t.store.path(req.ID, ".incoming"))
		if err != nil {
			return out, err
		}
		out["next"], out["complete"] = record.Next, record.Complete
		if record.Complete {
			out["file"] = t.store.path(req.ID, ".file")
			out["digest"] = record.Manifest.Digest
		}
		return out, nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.job == nil || (req.ID != "" && req.ID != t.job.id) {
		return out, errors.New("no matching outbound transfer")
	}
	out["id"] = t.job.id
	select {
	case <-t.job.done:
		out["running"] = false
		out["complete"] = t.job.err == nil
		return out, t.job.err
	default:
		out["running"] = true
		if req.Action == "transfer-cancel" {
			t.job.cancel()
		}
		return out, nil
	}
}
