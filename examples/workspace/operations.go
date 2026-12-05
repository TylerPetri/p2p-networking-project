package main

import (
	"bytes"
	"context"
	"errors"

	"github.com/TylerPetri/p2p-networking-project/engine"
)

const (
	transferOperationIDPrefix = "wft1"
	transferResultLimit       = 128
)

type workspaceOperationStore struct {
	ordinary, transfer *engine.MemoryOperationStore
}

func isTransferOperation(id engine.OperationID) bool {
	return string(id[:len(transferOperationIDPrefix)]) == transferOperationIDPrefix
}

func (s workspaceOperationStore) Execute(ctx context.Context, key engine.OperationKey, digest [32]byte, apply func(context.Context) ([]byte, error)) ([]byte, error) {
	if isTransferOperation(key.ID) {
		return s.transfer.Execute(ctx, key, digest, apply)
	}
	return s.ordinary.Execute(ctx, key, digest, apply)
}

func workspaceOperations(cfg settings, transfers *transferService) (engine.OperationConfig, error) {
	ordinary, err := engine.NewMemoryOperationStore(64)
	if err != nil {
		return engine.OperationConfig{}, err
	}
	transfer, err := engine.NewMemoryOperationStore(transferResultLimit)
	if err != nil {
		return engine.OperationConfig{}, err
	}
	return engine.OperationConfig{MaxPending: 2, QueueDepth: 4,
		Store: workspaceOperationStore{ordinary, transfer},
		Handler: func(_ context.Context, op engine.Operation) ([]byte, error) {
			transferPayload := bytes.HasPrefix(op.Payload, []byte(transferPrefix))
			if transferPayload != isTransferOperation(op.Key.ID) {
				return nil, errors.New("workspace operation ID does not match payload namespace")
			}
			if transferPayload {
				return transfers.coordinate(op), nil
			}
			if cfg.Members[op.PeerID] != op.Key.SigningID || len(op.Payload) > 1024 {
				return nil, errors.New("workspace operation denied")
			}
			return append([]byte("ack: "), op.Payload...), nil
		},
	}, nil
}
