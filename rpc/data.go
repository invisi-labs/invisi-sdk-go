package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

const MaxUpdateBlocks uint64 = 10000

func (c *ProtocolRpcClient) block(ctx context.Context, number uint64) (CanonicalBlock, error) {
	if batch := c.historyBatch; batch != nil {
		if b, ok := batch.blocks[number]; ok {
			return b, nil
		}
		if b, ok := batch.headers[number]; ok {
			batch.blocks[number] = b
			return b, nil
		}
		b, err := c.liveBlock(ctx, number)
		if err == nil {
			batch.blocks[number] = b
		}
		return b, err
	}
	return c.liveBlock(ctx, number)
}

func (c *ProtocolRpcClient) liveBlock(ctx context.Context, number uint64) (CanonicalBlock, error) {
	if c.provider == nil {
		return CanonicalBlock{}, errors.New("Chain RPC provider required")
	}
	h, e := c.provider.HeaderByNumber(ctx, new(big.Int).SetUint64(number))
	if e != nil {
		return CanonicalBlock{}, e
	}
	if h == nil || h.Number == nil || !h.Number.IsUint64() || h.Number.Uint64() != number {
		return CanonicalBlock{}, errors.New("incorrect canonical block")
	}
	return CanonicalBlock{Number: number, Hash: h.Hash(), ParentHash: h.ParentHash, Timestamp: h.Time}, nil
}
func (c *ProtocolRpcClient) canonical(ctx context.Context, remote CanonicalBlock) (CanonicalBlock, error) {
	b, e := c.block(ctx, remote.Number)
	if e != nil {
		return b, e
	}
	if b.Hash != remote.Hash || b.ParentHash != remote.ParentHash || b.Timestamp != remote.Timestamp {
		return b, errors.New("RPC canonical block mismatch")
	}
	return b, nil
}
func (c *ProtocolRpcClient) GetStatus(ctx context.Context, context DeploymentContext) (ProtocolDataStatus, error) {
	status, err := c.readStatus(ctx, context, true)
	if err == nil && status.Finality != nil {
		status.Finality = authenticateFinality(ctx, c.provider, status.Finality)
	}
	return status, err
}

func (c *ProtocolRpcClient) GetIndexedHead(ctx context.Context, scope DeploymentContext) (*CanonicalBlock, error) {
	status, err := c.readStatus(ctx, scope, true)
	return status.IndexedHead, err
}
func (c *ProtocolRpcClient) readStatus(ctx context.Context, context DeploymentContext, checkCanonical bool) (ProtocolDataStatus, error) {
	d, e := c.context(context)
	if e != nil {
		return ProtocolDataStatus{}, e
	}
	if checkCanonical && c.historyBatch != nil && c.historyBatch.status != nil {
		return *c.historyBatch.status, nil
	}
	if err := c.checkChain(ctx, context); err != nil {
		return ProtocolDataStatus{}, err
	}

	var response struct {
		APIVersion, ProtocolVersion string
		Deployment                  ProtocolDeployment
		IndexedHead                 *CanonicalBlock
		Finality                    json.RawMessage
	}
	if e = c.call(ctx, context.ChainID, "invisi_getStatus", []any{}, &response); e != nil {
		return ProtocolDataStatus{}, e
	}
	a, _ := json.Marshal(d)
	b, _ := json.Marshal(response.Deployment)
	if response.APIVersion != "v1" || response.ProtocolVersion != "1" || string(a) != string(b) {
		return ProtocolDataStatus{}, errors.New("invalid indexed status")
	}
	if response.IndexedHead != nil && (response.IndexedHead.Number < d.Protocol.FromBlock || response.IndexedHead.Number > 1<<53-1 || response.IndexedHead.Timestamp > 1<<53-1) {
		return ProtocolDataStatus{}, errors.New("invalid indexed head bounds")
	}
	if checkCanonical && response.IndexedHead != nil {
		canonical, e := c.canonical(ctx, *response.IndexedHead)
		if e != nil {
			return ProtocolDataStatus{}, e
		}
		if canonical.Number < d.Protocol.FromBlock {
			return ProtocolDataStatus{}, errors.New("indexed head predates deployment")
		}
		response.IndexedHead = &canonical
	}
	var finality *ChainFinality
	if response.Finality != nil {
		finality, e = parseFinality(response.Finality)
		if e != nil {
			return ProtocolDataStatus{}, e
		}
	}
	status := ProtocolDataStatus{IndexedHead: response.IndexedHead, Finality: finality}
	if checkCanonical && c.historyBatch != nil {
		c.historyBatch.status = &status
	}
	return status, nil
}
func (c *ProtocolRpcClient) knownRoot(ctx context.Context, scope DeploymentContext, tree uint64, root common.Hash, block CanonicalBlock) (bool, error) {
	if batch := c.historyBatch; batch != nil {
		key := historyRoot{tree, root, block}
		if known, ok := batch.roots[key]; ok {
			return known, nil
		}
		known, err := c.liveKnownRoot(ctx, scope, tree, root, block)
		if err == nil {
			batch.roots[key] = known
		}
		return known, err
	}
	return c.liveKnownRoot(ctx, scope, tree, root, block)
}

func (c *ProtocolRpcClient) liveKnownRoot(ctx context.Context, context DeploymentContext, tree uint64, root common.Hash, block CanonicalBlock) (bool, error) {
	data := append([]byte{}, crypto.Keccak256([]byte("rootHistory(uint256,bytes32)"))[:4]...)
	data = append(data, common.LeftPadBytes(new(big.Int).SetUint64(tree).Bytes(), 32)...)
	data = append(data, root[:]...)
	out, e := c.provider.CallContract(ctx, ethereum.CallMsg{To: &context.ProtocolAddress, Data: data}, new(big.Int).SetUint64(block.Number))
	if e != nil {
		return false, e
	}
	if len(out) != 32 || new(big.Int).SetBytes(out).Cmp(big.NewInt(1)) > 0 {
		return false, errors.New("invalid rootHistory response")
	}
	return out[31] == 1, nil
}

// GetMembership verifies one path with the same fences as a membership batch.
func (c *ProtocolRpcClient) GetMembership(ctx context.Context, scope DeploymentContext, input MembershipInput, block CanonicalBlock) (Membership, error) {
	values, err := c.GetMemberships(ctx, scope, []MembershipInput{input}, block)
	if err != nil {
		return Membership{}, err
	}
	return values[0], nil
}
