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
	"github.com/invisi-labs/invisi-sdk-go/protocol"
)

// PreviewFeeFrame pins the deployment, token and wallet checkpoints to one
// read-only estimate. Callers must check the returned block again after
// preparing the estimate. The frame is never a submission authorization.
func (p *TrustedProvider) PreviewFeeFrame(ctx context.Context, expected ProtocolDeployment, token common.Address, observed, checked *CanonicalBlock) (CanonicalBlock, error) {
	if !reflect.DeepEqual(expected, p.deployment) || token == (common.Address{}) {
		return CanonicalBlock{}, errors.New("invalid fee preview deployment or token")
	}
	head, err := p.HeaderByNumber(ctx, nil)
	if err != nil {
		return CanonicalBlock{}, err
	}
	block, ok := canonicalHeader(head)
	if !ok || block.Number < expected.Protocol.FromBlock || block.Number > maxEventNumber {
		return CanonicalBlock{}, errors.New("invalid fee preview block")
	}
	number := hexutil.EncodeUint64(block.Number)
	core := expected.Protocol.Address
	reqs := []trustedRequest{
		{Kind: "code", Address: core, Block: number},
		{Kind: "code", Address: token, Block: number},
		{Kind: "call", Address: core, Block: number, Data: crypto.Keccak256([]byte("VERSION()"))[:4]},
	}
	if expected.Registry != nil {
		reqs = append(reqs, trustedRequest{Kind: "call", Address: core, Block: number, Data: crypto.Keccak256([]byte("addressRegistry()"))[:4]})
	}
	anchors := map[uint64]CanonicalBlock{block.Number: *block}
	for _, point := range []*CanonicalBlock{observed, checked} {
		if point == nil {
			continue
		}
		if prior, ok := anchors[point.Number]; ok {
			if prior != *point {
				return CanonicalBlock{}, errors.New("conflicting preview checkpoints")
			}
			continue
		}
		if point.Number > block.Number {
			return CanonicalBlock{}, errors.New("fee preview behind wallet")
		}
		anchors[point.Number] = *point
		reqs = append(reqs, trustedRequest{Kind: "header", Block: hexutil.EncodeUint64(point.Number)})
	}
	params := make([]any, len(reqs))
	for i, r := range reqs {
		params[i] = []any{r}
	}
	raw, err := p.client.callBatch(ctx, p.scope.ChainID, "invisi_readChainState", params)
	if err != nil {
		return CanonicalBlock{}, err
	}
	for i, row := range raw {
		var out trustedResponse
		if err = json.Unmarshal(row, &out); err != nil {
			return CanonicalBlock{}, err
		}
		if err = p.validateResponse(out); err != nil {
			return CanonicalBlock{}, err
		}
		var valid bool
		switch {
		case reqs[i].Kind == "header":
			point, ok := canonicalHeader(out.Header)
			valid = ok && hexutil.EncodeUint64(point.Number) == reqs[i].Block && point.Hash == out.HeaderHash && anchors[point.Number] == *point
		case i == 0:
			valid = len(out.Data) > 0 && crypto.Keccak256Hash(out.Data) == expected.Protocol.RuntimeCodeHash
		case i == 1:
			valid = len(out.Data) > 0
		case i == 2:
			valid = len(out.Data) == 32 && common.BytesToHash(out.Data) == common.BigToHash(big.NewInt(1))
		case expected.Registry != nil:
			valid = len(out.Data) == 32 && common.BytesToHash(out.Data) == common.BytesToHash(expected.Registry.Address[:])
		}
		if !valid {
			return CanonicalBlock{}, errors.New("fee preview deployment or checkpoint mismatch")
		}
	}
	return *block, nil
}

// PreviewNoteFacts checks selected inputs for the given fee frame. A false
// result means a root expired. Spent inputs and malformed responses fail.
func (p *TrustedProvider) PreviewNoteFacts(ctx context.Context, block CanonicalBlock, roots map[uint64]common.Hash, ids []common.Hash) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if block.Number < p.deployment.Protocol.FromBlock || block.Number > maxEventNumber || len(ids) == 0 || len(ids) > MaxMembershipBatch || len(roots) > len(ids) {
		return false, errors.New("invalid preview facts")
	}
	abi, err := protocol.ProtocolABI()
	if err != nil {
		return false, err
	}
	var requests []trustedRequest
	add := func(name string, args ...any) error {
		data, err := abi.Pack(name, args...)
		if err != nil {
			return err
		}
		requests = append(requests, trustedRequest{Kind: "call", Block: hexutil.EncodeUint64(block.Number), Address: p.scope.ProtocolAddress, Data: data})
		return nil
	}
	for tree, root := range roots {
		if tree == 0 || tree > maxEventNumber {
			return false, errors.New("invalid preview tree")
		}
		if err = add("rootHistory", new(big.Int).SetUint64(tree), root); err != nil {
			return false, err
		}
	}
	for _, id := range ids {
		if err = add("isNullifierSpent", id); err != nil {
			return false, err
		}
	}
	rows, err := p.readCompactBools(ctx, requests)
	if err != nil {
		return false, err
	}
	for _, spent := range rows[len(roots):] {
		if spent {
			return false, errors.New("selected input spent during fee preview")
		}
	}
	for _, known := range rows[:len(roots)] {
		if !known {
			return false, nil
		}
	}
	return true, nil
}
