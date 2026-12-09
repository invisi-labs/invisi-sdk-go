package rpc

import (
	"context"
	"errors"
	"slices"

	"github.com/ethereum/go-ethereum/common"
)

// GetHistoryUpdates reads both discovery streams with one independently checked
// deployment and indexed head. The observation is local to this call;
// both streams retain their numeric canonical anchor checks. No consumption,
// revocation, membership or future operation reads are cached by this method.
func (c *ProtocolRpcClient) GetHistoryUpdates(ctx context.Context, scope DeploymentContext, r ProtocolUpdateRange) (ProtocolNoteUpdates, ProtocolCreditUpdates, error) {
	status, err := c.readStatus(ctx, scope, true)
	if err != nil {
		return ProtocolNoteUpdates{}, ProtocolCreditUpdates{}, err
	}
	notes, err := c.getNoteUpdatesWithStatus(ctx, scope, r, &status)
	if err != nil {
		return ProtocolNoteUpdates{}, ProtocolCreditUpdates{}, err
	}
	credits, err := c.getCreditTransitionsWithStatus(ctx, scope, r, &status)
	if err != nil {
		return ProtocolNoteUpdates{}, ProtocolCreditUpdates{}, err
	}
	if notes.Block != credits.Block {
		return ProtocolNoteUpdates{}, ProtocolCreditUpdates{}, errors.New("history discovery anchors differ")
	}
	return notes, credits, nil
}

type historyRoot struct {
	tree  uint64
	root  common.Hash
	block CanonicalBlock
}

type historyBatch struct {
	headers      map[uint64]CanonicalBlock
	indexedRoots map[uint64][]rootAnchor
	blocks       map[uint64]CanonicalBlock
	roots        map[historyRoot]bool
	status       *ProtocolDataStatus
}

func (c *ProtocolRpcClient) checkChain(ctx context.Context, scope DeploymentContext) error {
	if c.provider == nil {
		return errors.New("Chain RPC provider required")
	}
	chain, err := c.provider.ChainID(ctx)
	if err != nil {
		return err
	}
	if chain == nil || !chain.IsUint64() || chain.Uint64() != scope.ChainID {
		return errors.New("provider chain mismatch")
	}
	return nil
}

type HistoryBlockMismatch struct {
	Expected CanonicalBlock
}

func (e *HistoryBlockMismatch) Error() string {
	return "canonical history changed during synchronization"
}

// VerifyHistoryBatch shares observations across sequential history reads and fences them
// against the live provider before returning, reading the page end last. The callback must not persist its results.
func (c *ProtocolRpcClient) VerifyHistoryBatch(ctx context.Context, scope DeploymentContext, headers []CanonicalBlock, read func(*ProtocolRpcClient) error) error {
	if len(headers) > 256 {
		return errors.New("history batch exceeds 256 blocks")
	}
	if _, err := c.context(scope); err != nil {
		return err
	}
	var end *CanonicalBlock
	if len(headers) > 0 {
		block := headers[len(headers)-1]
		end = &block
	}
	client := c.WithProvider(c.provider)
	batch := &historyBatch{
		headers:      make(map[uint64]CanonicalBlock, len(headers)),
		blocks:       make(map[uint64]CanonicalBlock),
		roots:        make(map[historyRoot]bool),
		indexedRoots: make(map[uint64][]rootAnchor),
	}
	for _, header := range headers {
		if existing, ok := batch.headers[header.Number]; ok && existing != header {
			return errors.New("conflicting history headers")
		}
		batch.headers[header.Number] = header
	}
	client.historyBatch = batch
	defer func() { client.historyBatch = nil }()
	if err := read(client); err != nil {
		return err
	}
	if err := c.checkChain(ctx, scope); err != nil {
		return err
	}
	numbers := make([]uint64, 0, len(batch.blocks))
	for number := range batch.blocks {
		if end == nil || number != end.Number {
			numbers = append(numbers, number)
		}
	}
	slices.Sort(numbers)
	for _, number := range numbers {
		if err := c.fenceHistoryBlock(ctx, batch.blocks[number]); err != nil {
			return err
		}
	}
	if end != nil {
		if err := c.fenceHistoryBlock(ctx, *end); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (c *ProtocolRpcClient) fenceHistoryBlock(ctx context.Context, expected CanonicalBlock) error {
	block, err := c.liveBlock(ctx, expected.Number)
	if err != nil {
		return err
	}
	if block != expected {
		return &HistoryBlockMismatch{Expected: expected}
	}
	return nil
}
