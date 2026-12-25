package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"reflect"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
)

// TrustsCompactEvents identifies the pinned client that created this reader
// and its WithProvider derivatives. A second client at the same URL can have
// different credentials, routing or transport policy.
func (p *TrustedProvider) TrustsCompactEvents(c *ProtocolRpcClient) bool {
	return p != nil && p.client != nil && c != nil && c.pinned &&
		c.http != nil && c.http == p.client.http && c.url == p.client.url
}

// readTrustedBatch validates deployment pins on each result independently.
func (p *TrustedProvider) readTrustedBatch(ctx context.Context, requests []trustedRequest) ([]trustedResponse, error) {
	if len(requests) == 0 || len(requests) > maxBatchCalls {
		return nil, errors.New("invalid trusted batch size")
	}
	params := make([]any, len(requests))
	for i, req := range requests {
		params[i] = []any{req}
	}
	rows, err := p.client.callBatch(ctx, p.scope.ChainID, "invisi_readChainState", params)
	if err != nil {
		return nil, err
	}
	results := make([]trustedResponse, len(rows))
	for i, raw := range rows {
		if err := json.Unmarshal(raw, &results[i]); err != nil {
			return nil, err
		}
		if err := p.validateResponse(results[i]); err != nil {
			return nil, err
		}
	}
	return results, nil
}

// ValidateCompactDeployment checks one discovery observation against the
// caller's complete deployment, including immutable registry and runtime pins.
// No result from this check is reusable for submission.
func (p *TrustedProvider) ValidateCompactDeployment(ctx context.Context, expected ProtocolDeployment, block CanonicalBlock) error {
	if !reflect.DeepEqual(expected, p.deployment) || block.Number < expected.Protocol.FromBlock || block.Number > maxEventNumber {
		return errors.New("invalid compact deployment or observation")
	}
	height := hexutil.EncodeUint64(block.Number)
	core := expected.Protocol.Address
	requests := []trustedRequest{
		{Kind: "header", Block: height},
		{Kind: "code", Block: height, Address: core},
		{Kind: "call", Block: height, Address: core, Data: crypto.Keccak256([]byte("VERSION()"))[:4]},
	}
	if registry := expected.Registry; registry != nil {
		requests = append(requests,
			trustedRequest{Kind: "call", Block: height, Address: core, Data: crypto.Keccak256([]byte("addressRegistry()"))[:4]},
			trustedRequest{Kind: "code", Block: height, Address: registry.Address})
	}
	rows, err := p.readTrustedBatch(ctx, requests)
	if err != nil {
		return err
	}
	if observed, ok := canonicalHeader(rows[0].Header); !ok || *observed != block || rows[0].HeaderHash != block.Hash {
		return errors.New("compact deployment block mismatch")
	}
	if len(rows[1].Data) == 0 || crypto.Keccak256Hash(rows[1].Data) != expected.Protocol.RuntimeCodeHash ||
		len(rows[2].Data) != 32 || common.BytesToHash(rows[2].Data) != common.BigToHash(big.NewInt(1)) {
		return errors.New("compact protocol runtime or version mismatch")
	}
	if registry := expected.Registry; registry != nil {
		if len(rows[3].Data) != 32 || common.BytesToHash(rows[3].Data) != common.BytesToHash(registry.Address[:]) ||
			len(rows[4].Data) == 0 || crypto.Keccak256Hash(rows[4].Data) != registry.RuntimeCodeHash {
			return errors.New("compact registry address or runtime mismatch")
		}
	}
	return ctx.Err()
}

// readCompactBools reads ordered, fixed-height contract facts. The caller
// must fence the observation against a live header after reading all facts.
func (p *TrustedProvider) readCompactBools(ctx context.Context, requests []trustedRequest) ([]bool, error) {
	results := make([]bool, 0, len(requests))
	for start := 0; start < len(requests); start += maxBatchCalls {
		end := min(start+maxBatchCalls, len(requests))
		rows, err := p.readTrustedBatch(ctx, requests[start:end])
		if err != nil {
			return nil, err
		}
		for _, out := range rows {
			if len(out.Data) != 32 || common.BytesToHash(out.Data).Big().BitLen() > 1 {
				return nil, errors.New("invalid compact boolean response")
			}
			results = append(results, out.Data[31] == 1)
		}
	}
	return results, nil
}

// GetCompactSpent checks ordered nullifiers at an exact observation, then
// rechecks the block before returning any values. Results are not cached.
func (p *TrustedProvider) GetCompactSpent(ctx context.Context, ids []common.Hash, block CanonicalBlock) ([]bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if block.Number < p.deployment.Protocol.FromBlock || block.Number > maxEventNumber {
		return nil, errors.New("invalid compact spent block")
	}
	if len(ids) == 0 {
		return []bool{}, nil
	}
	if err := p.checkCompactSpentAnchor(ctx, block); err != nil {
		return nil, err
	}
	selector := crypto.Keccak256([]byte("isNullifierSpent(bytes32)"))[:4]
	requests := make([]trustedRequest, len(ids))
	for i, id := range ids {
		requests[i] = trustedRequest{Kind: "call", Block: hexutil.EncodeUint64(block.Number), Address: p.scope.ProtocolAddress, Data: append(selector, id[:]...)}
	}
	out, err := p.readCompactBools(ctx, requests)
	if err != nil {
		return nil, err
	}
	if err := p.checkCompactSpentAnchor(ctx, block); err != nil {
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (p *TrustedProvider) checkCompactSpentAnchor(ctx context.Context, block CanonicalBlock) error {
	header, err := p.HeaderByNumber(ctx, new(big.Int).SetUint64(block.Number))
	if err != nil {
		return err
	}
	if got, ok := canonicalHeader(header); !ok || *got != block {
		return errors.New("compact spent observation changed")
	}
	return nil
}
