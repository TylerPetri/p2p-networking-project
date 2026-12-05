package engine

import (
	"context"
	"slices"
)

type operationResult struct {
	digest [32]byte
	reply  []byte
}

// MemoryOperationStore retains successful operations until discarded. When full,
// it refuses new keys while continuing to answer duplicates of completed keys.
// Share it across engine instances to retain history within the same process.
type MemoryOperationStore struct {
	gate     chan struct{}
	capacity int
	results  map[OperationKey]operationResult
}

func NewMemoryOperationStore(capacity int) (*MemoryOperationStore, error) {
	if capacity < 1 || capacity > 4096 {
		return nil, ErrInvalidOperation
	}
	return &MemoryOperationStore{make(chan struct{}, 1), capacity, make(map[OperationKey]operationResult)}, nil
}

func (s *MemoryOperationStore) Execute(ctx context.Context, key OperationKey, digest [32]byte, apply func(context.Context) ([]byte, error)) ([]byte, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case s.gate <- struct{}{}:
	}
	defer func() { <-s.gate }()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if result, ok := s.results[key]; ok {
		if result.digest != digest {
			return nil, ErrOperationConflict
		}
		return slices.Clone(result.reply), nil
	}
	if len(s.results) >= s.capacity {
		return nil, ErrResourceLimit
	}
	reply, err := apply(ctx)
	if err != nil {
		return nil, err
	}
	if len(reply) > MaxOperationPayload {
		return nil, ErrInvalidOperation
	}
	s.results[key] = operationResult{digest, slices.Clone(reply)}
	return reply, nil
}
