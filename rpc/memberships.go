package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"sort"
	"sync"

	"github.com/ethereum/go-ethereum/common"
	"github.com/invisi-labs/invisi-sdk-go/primitives"
)

// MaxMembershipBatch bounds per-leaf work without extending the RPC wire API.
const MaxMembershipBatch = 256

// GetMemberships authenticates an ordered batch against one canonical block.
// Inputs from the same tree share one root covering their highest leaf. All
// evidence is private to this call; no mutable status survives into another call.
func (c *ProtocolRpcClient) GetMemberships(ctx context.Context, scope DeploymentContext, inputs []MembershipInput, block CanonicalBlock) ([]Membership, error) {
	return c.getMemberships(ctx, scope, inputs, block, nil)
}

// GetEventMemberships verifies compact paths at the observation block. The
// index must cover at least minIndexed (the covered page end for discovery).
// Only roots within both the index and the provider's observation are eligible.
// A newer root can cover older leaves without advancing discovery coverage.
func (c *ProtocolRpcClient) GetEventMemberships(ctx context.Context, scope DeploymentContext, inputs []MembershipInput, block CanonicalBlock, minIndexed uint64) ([]Membership, error) {
	return c.getMemberships(ctx, scope, inputs, block, &minIndexed)
}

func (c *ProtocolRpcClient) getMemberships(ctx context.Context, scope DeploymentContext, inputs []MembershipInput, block CanonicalBlock, minIndexed *uint64) ([]Membership, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(inputs) > MaxMembershipBatch {
		return nil, errors.New("membership batch exceeds 256 inputs")
	}
	if len(inputs) == 0 {
		return []Membership{}, nil
	}
	d, err := c.context(scope)
	if err != nil {
		return nil, err
	}
	type treeGroup struct {
		tree     uint64
		highest  uint32
		root     *common.Hash
		selected rootAnchor
	}
	groups := []*treeGroup{}
	byTree := map[uint64]*treeGroup{}
	for _, input := range inputs {
		if input.TreeID == 0 || input.TreeID > 1<<53-1 || input.LeafIndex >= 1<<primitives.TreeDepth {
			return nil, errors.New("invalid membership position")
		}
		if _, err := primitives.HexToElement(input.Commitment.Hex()); err != nil {
			return nil, err
		}
		g := byTree[input.TreeID]
		if g == nil {
			g = &treeGroup{tree: input.TreeID}
			byTree[input.TreeID] = g
			groups = append(groups, g)
		}
		if input.LeafIndex > g.highest {
			g.highest = input.LeafIndex
		}
		if input.Root != nil {
			if g.root != nil && *g.root != *input.Root {
				return nil, errors.New("conflicting roots for one membership tree")
			}
			root := *input.Root
			g.root = &root
		}
	}
	trusted, _ := c.provider.(*TrustedProvider)
	compact := minIndexed != nil && trusted.TrustsCompactEvents(c)
	rootLimit := block
	if minIndexed != nil {
		target, err := c.GetEventsTarget(ctx, scope, block.Number)
		if err != nil {
			return nil, err
		}
		if target == nil || target.Number < *minIndexed || (target.Number == block.Number && *target != block) {
			return nil, errors.New("compact membership block unavailable")
		}
		rootLimit = *target
	} else if _, err = c.GetIndexedHead(ctx, scope); err != nil {
		return nil, err
	}
	// GetEventsTarget already authenticated rootLimit. Reuse that exact
	// observation only within this call and re-read all anchors after proofs.
	if !compact || rootLimit != block {
		if _, err = c.canonical(ctx, block); err != nil {
			return nil, err
		}
	}
	for _, g := range groups {
		roots, err := c.membershipRoots(ctx, scope, g.tree)
		if err != nil {
			return nil, err
		}
		found := false
		for _, root := range roots {
			if root.TreeID != g.tree || root.LeafCount > 1<<primitives.TreeDepth {
				return nil, errors.New("invalid root metadata")
			}
			if root.Block.Number > rootLimit.Number || root.Block.Number < d.Protocol.FromBlock || root.LeafCount <= g.highest || (g.root != nil && root.Root != *g.root) {
				continue
			}
			if _, err = primitives.HexToElement(root.Root.Hex()); err != nil {
				return nil, err
			}
			if !compact || (root.Block != rootLimit && root.Block != block) {
				if _, err = c.canonical(ctx, root.Block); err != nil {
					return nil, err
				}
			}
			known, e := c.knownRoot(ctx, scope, g.tree, root.Root, block)
			if e != nil {
				return nil, e
			}
			if known {
				g.selected = root
				found = true
				break
			}
		}
		if !found {
			return nil, errors.New("no chain-known indexed membership root")
		}
	}

	roots := make(map[uint64]rootAnchor, len(groups))
	for _, g := range groups {
		roots[g.tree] = g.selected
	}
	var results []Membership
	if compact && len(inputs) > 1 {
		results, err = c.compactPaths(ctx, scope, inputs, roots, block)
	} else {
		results, err = c.individualPaths(ctx, scope, inputs, roots, block)
	}
	if err != nil {
		return nil, err
	}
	// A batch shares root evidence across paths. Recheck every distinct numeric
	// root anchor before publishing that shared evidence, not just the target.
	anchors := map[uint64]CanonicalBlock{block.Number: block}
	anchors[rootLimit.Number] = rootLimit
	for _, group := range groups {
		anchor := group.selected.Block
		if prior, exists := anchors[anchor.Number]; exists && prior != anchor {
			return nil, errors.New("conflicting membership canonical anchors")
		}
		anchors[anchor.Number] = anchor
	}
	numbers := make([]uint64, 0, len(anchors))
	for number := range anchors {
		if number != block.Number {
			numbers = append(numbers, number)
		}
	}
	sort.Slice(numbers, func(i, j int) bool { return numbers[i] < numbers[j] })

	numbers = append(numbers, block.Number)
	if compact && len(numbers) > 1 {
		heights := make([]*big.Int, len(numbers))
		for i, n := range numbers {
			heights[i] = new(big.Int).SetUint64(n)
		}
		headers, err := trusted.CanonicalHeadersByNumber(ctx, heights)
		if err != nil {
			return nil, err
		}
		for i, h := range headers {
			want := anchors[numbers[i]]
			if h.Hash() != want.Hash || h.ParentHash != want.ParentHash || h.Time != want.Timestamp {
				return nil, errors.New("compact membership anchor changed")
			}
		}
	} else {
		for _, number := range numbers {
			if _, err = c.canonical(ctx, anchors[number]); err != nil {
				return nil, err
			}
		}
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	return results, nil
}

func (c *ProtocolRpcClient) membershipRoots(ctx context.Context, scope DeploymentContext, tree uint64) ([]rootAnchor, error) {
	if batch := c.historyBatch; batch != nil {
		if roots, ok := batch.indexedRoots[tree]; ok {
			return roots, nil
		}
	}
	var roots []rootAnchor
	if err := c.call(ctx, scope.ChainID, "invisi_getRoots", []any{tree}, &roots); err != nil {
		return nil, err
	}
	sort.Slice(roots, func(i, j int) bool {
		if roots[i].Block.Number == roots[j].Block.Number {
			return roots[i].LeafCount > roots[j].LeafCount
		}
		return roots[i].Block.Number > roots[j].Block.Number
	})
	if batch := c.historyBatch; batch != nil {
		batch.indexedRoots[tree] = roots
	}
	return roots, nil
}

func (c *ProtocolRpcClient) individualPaths(ctx context.Context, scope DeploymentContext, inputs []MembershipInput, roots map[uint64]rootAnchor, block CanonicalBlock) ([]Membership, error) {
	results := make([]Membership, len(inputs))
	failures := make([]error, len(inputs))
	var mu sync.Mutex
	next := 0
	var workers sync.WaitGroup
	for range min(4, len(inputs)) {
		workers.Go(func() {
			for {
				mu.Lock()
				i := next
				next++
				mu.Unlock()
				if i >= len(inputs) {
					return
				}
				if e := ctx.Err(); e != nil {
					failures[i] = e
					continue
				}
				input := inputs[i]
				results[i], failures[i] = c.membershipPath(ctx, scope, input, roots[input.TreeID], block)
			}
		})
	}
	workers.Wait()
	for _, e := range failures {
		if e != nil {
			return nil, e
		}
	}
	return results, nil
}

func (c *ProtocolRpcClient) compactPaths(ctx context.Context, scope DeploymentContext, inputs []MembershipInput, roots map[uint64]rootAnchor, block CanonicalBlock) ([]Membership, error) {
	results := make([]Membership, len(inputs))
	for start := 0; start < len(inputs); start += maxBatchCalls {
		end := min(start+maxBatchCalls, len(inputs))
		params := make([]any, end-start)
		for i, input := range inputs[start:end] {
			params[i] = []any{input.TreeID, input.LeafIndex, roots[input.TreeID].Root}
		}
		rows, err := c.callBatch(ctx, scope.ChainID, "invisi_getMembership", params)
		if err != nil {
			return nil, err
		}
		for i, raw := range rows {
			var response membershipResponse
			if err := json.Unmarshal(raw, &response); err != nil {
				return nil, err
			}
			in := inputs[start+i]
			results[start+i], err = verifyMembership(response, in, roots[in.TreeID], block)
			if err != nil {
				return nil, err
			}
		}
	}
	return results, nil
}

type membershipResponse struct {
	Anchor     rootAnchor    `json:"anchor"`
	LeafIndex  *uint32       `json:"leafIndex"`
	Commitment common.Hash   `json:"commitment"`
	Path       []common.Hash `json:"siblings"`
}

func (c *ProtocolRpcClient) membershipPath(ctx context.Context, scope DeploymentContext, input MembershipInput, selected rootAnchor, block CanonicalBlock) (Membership, error) {
	var response membershipResponse
	if err := c.call(ctx, scope.ChainID, "invisi_getMembership", []any{input.TreeID, input.LeafIndex, selected.Root}, &response); err != nil {
		return Membership{}, err
	}
	return verifyMembership(response, input, selected, block)
}

func verifyMembership(response membershipResponse, input MembershipInput, selected rootAnchor, block CanonicalBlock) (Membership, error) {
	if response.Anchor != selected || response.LeafIndex == nil || *response.LeafIndex != input.LeafIndex || response.Commitment != input.Commitment || len(response.Path) != primitives.TreeDepth {
		return Membership{}, errors.New("RPC membership binding mismatch")
	}
	current, err := primitives.HexToElement(input.Commitment.Hex())
	if err != nil {
		return Membership{}, err
	}
	for level, sibling := range response.Path {
		s, err := primitives.HexToElement(sibling.Hex())
		if err != nil {
			return Membership{}, err
		}
		if input.LeafIndex>>level&1 == 0 {
			current, err = primitives.Poseidon2Hash(current, s)
		} else {
			current, err = primitives.Poseidon2Hash(s, current)
		}
		if err != nil {
			return Membership{}, err
		}
	}
	if common.Hash(current.Bytes()) != selected.Root {
		return Membership{}, errors.New("invalid Merkle path")
	}
	return Membership{input.TreeID, input.LeafIndex, input.Commitment, selected.Root, append([]common.Hash(nil), response.Path...), block}, nil
}
