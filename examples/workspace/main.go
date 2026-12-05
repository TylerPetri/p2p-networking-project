// workspace is a standalone reference consumer of the public SDK.
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/TylerPetri/p2p-networking-project/engine"
)

const application = "workspace-example"

type settings struct {
	Network, Bind, SourceIP string
	Members                 map[string]string
	DiscoveryCIDRs          []string
	InvitationCIDRs         []string
	ProxyRoutes             map[string]string
	TransferDir, BulkBind   string
	BulkPeers               map[string]string
	TransferMembers         map[string]bool
}

type command struct {
	Action, Peer, Text, Invite, Issuer, ID, Path string
}

func main() {
	configPath := flag.String("config", "", "path to operator-controlled membership and connectivity JSON")
	identityPath := flag.String("identity", "", "path to private persistent identity")
	identityOnly := flag.Bool("print-identity", false, "create/load identity and print its public identifiers")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, *configPath, *identityPath, *identityOnly, os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, configPath, identityPath string, identityOnly bool, stdin io.Reader, stdout io.Writer) error {
	if identityPath == "" {
		return errors.New("identity path is required")
	}
	identity, err := engine.LoadOrCreateIdentity(identityPath)
	if err != nil {
		return err
	}
	out := json.NewEncoder(stdout)
	if identityOnly {
		return out.Encode(map[string]string{"peer": identity.PeerID(), "signer": identity.SigningID()})
	}
	file, err := os.Open(configPath)
	if err != nil {
		return err
	}
	defer file.Close()
	var cfg settings
	decoder := json.NewDecoder(io.LimitReader(file, 64*1024))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&cfg); err != nil {
		return err
	}
	if decoder.Decode(new(any)) != io.EOF || len(cfg.Members) == 0 {
		return errors.New("expected one configuration with at least one approved peer")
	}
	node, err := engine.New(engine.Config{
		NetworkID: cfg.Network, Application: application, Bind: cfg.Bind, Identity: identity,
		Admission: engine.Restricted, ApprovedPeers: cfg.Members, DiscoveryCIDRs: cfg.DiscoveryCIDRs, ExplicitDiscoveryLimits: true,
		ConnectProxyRoutes: cfg.ProxyRoutes, DirectSourceIP: cfg.SourceIP, MaxConnections: 8,
	})
	if err != nil {
		return err
	}
	defer node.Close()
	transfers, err := startTransfers(ctx, cfg, identity)
	if err != nil {
		return err
	}
	if transfers != nil {
		defer transfers.close()
	}
	store, err := engine.NewMemoryOperationStore(64)
	if err != nil {
		return err
	}
	ops, err := node.EnableOperations(engine.OperationConfig{MaxPending: 2, QueueDepth: 4, Store: store,
		Handler: func(_ context.Context, op engine.Operation) ([]byte, error) {
			if bytes.HasPrefix(op.Payload, []byte(transferPrefix)) {
				return transfers.coordinate(op), nil
			}
			if cfg.Members[op.PeerID] != op.Key.SigningID || len(op.Payload) > 1024 {
				return nil, errors.New("workspace operation denied")
			}
			return append([]byte("ack: "), op.Payload...), nil
		}})
	if err != nil {
		return err
	}
	if err := node.Start(ctx); err != nil {
		return err
	}
	ready := map[string]string{"event": "ready", "address": node.Address(), "peer": node.PeerID(), "signer": node.SigningID()}
	if transfers != nil && transfers.listener != nil {
		ready["bulk"] = transfers.listener.Addr().String()
	}
	if err := out.Encode(ready); err != nil {
		return err
	}
	commands := make(chan command)
	inputErr := make(chan error, 1)
	go func() {
		defer close(commands)
		scanner := bufio.NewScanner(stdin)
		scanner.Buffer(make([]byte, 4096), 8192)
		for scanner.Scan() {
			var req command
			if err := json.Unmarshal(scanner.Bytes(), &req); err != nil {
				inputErr <- err
				return
			}
			select {
			case commands <- req:
			case <-ctx.Done():
				return
			}
		}
		inputErr <- scanner.Err()
	}()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-node.Done():
			return nil
		case m, ok := <-node.Messages():
			if !ok {
				return nil
			}
			if m.Topic == "message" && cfg.Members[m.ClaimedPeerID] == hex.EncodeToString(m.SigningKey) {
				if err := out.Encode(map[string]string{"event": "message", "peer": m.ClaimedPeerID, "text": string(m.Data)}); err != nil {
					return err
				}
			}
		case req, ok := <-commands:
			if !ok {
				return <-inputErr
			}
			if req.Action == "quit" {
				return nil
			}
			commandCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
			result, err := execute(commandCtx, node, ops, identity, cfg, req, transfers)
			cancel()
			if err != nil {
				result["error"] = err.Error()
				if errors.Is(err, engine.ErrOperationUncertain) {
					result["uncertain"] = true
				}
			}
			result["event"] = req.Action
			if err := out.Encode(result); err != nil {
				return err
			}
		}
	}
}

func execute(ctx context.Context, node *engine.Engine, ops *engine.Operations, identity *engine.Identity, cfg settings, req command, transfers *transferService) (map[string]any, error) {
	out := make(map[string]any)
	switch req.Action {
	case "transfer-start", "transfer-resume", "transfer-status", "transfer-cancel", "transfer-received":
		return transfers.command(ops, req)
	case "status":
		out["peers"], out["paths"], out["queues"] = node.Peers(), node.PeerPaths(), node.QueueStats()
	case "invite":
		invitation, err := node.Invitation(nil, time.Now().Add(10*time.Minute))
		if err != nil {
			return out, err
		}
		link, err := engine.SignInvitation(invitation, application, identity)
		out["link"] = link
		return out, err
	case "join":
		issuer, err := hex.DecodeString(req.Issuer)
		if err != nil || len(issuer) != ed25519.PublicKeySize {
			return out, errors.New("expected independently verified issuer public key")
		}
		result, err := node.JoinSigned(ctx, req.Invite, ed25519.PublicKey(issuer), engine.JoinOptions{AllowedCIDRs: cfg.InvitationCIDRs})
		out["connected"], out["failed"] = len(result.Connected), len(result.Failures)
		return out, err
	case "send", "operation":
		signer := cfg.Members[req.Peer]
		if signer == "" || len(req.Text) > 1024 {
			return out, errors.New("unknown member or oversized payload")
		}
		if req.Action == "send" {
			return out, node.Send(ctx, req.Peer, "message", []byte(req.Text))
		}
		var id engine.OperationID
		decoded, err := hex.DecodeString(req.ID)
		if err != nil || len(decoded) != len(id) {
			return out, errors.New("operation requires a caller-provided 16-byte hex ID")
		}
		copy(id[:], decoded)
		reply, err := ops.Do(ctx, req.Peer, signer, id, []byte(req.Text),
			engine.OperationRetry{Attempts: 2, AttemptTimeout: 2 * time.Second})
		out["reply"] = string(reply)
		return out, err
	default:
		return out, errors.New("unknown action")
	}
	return out, nil
}
