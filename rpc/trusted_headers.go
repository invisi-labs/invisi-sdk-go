package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/core/types"
)

// HeadersByNumber reads consecutive immutable numeric headers through indexed
// historical ranges, with live batched reads for explicitly unavailable history.
// Every response has the same deployment, full-header hash and number checks as
// HeaderByNumber. No result is cached; callers must still fence page commits
// with a fresh canonical anchor. Mutable tags are deliberately not supported.
func (p *TrustedProvider) HeadersByNumber(ctx context.Context, numbers []*big.Int) ([]*types.Header, error) {
	for _, n := range numbers {
		if n == nil || !n.IsUint64() {
			return nil, errors.New("batch headers require numeric blocks")
		}
	}
	if len(numbers) > 0 {
		consecutive := true
		for i := 1; i < len(numbers); i++ {
			if numbers[i].Uint64() != numbers[i-1].Uint64()+1 {
				consecutive = false
				break
			}
		}
		if consecutive {
			headers, err := p.historicalHeaders(ctx, numbers)
			if err == nil {
				return headers, nil
			}
			var remote *ProtocolRpcError
			if !errors.As(err, &remote) || (remote.Code != -32601 && remote.Code != -32004) {
				return nil, err
			}
		}
	}
	return p.CanonicalHeadersByNumber(ctx, numbers)
}

func (p *TrustedProvider) CanonicalHeadersByNumber(ctx context.Context, numbers []*big.Int) ([]*types.Header, error) {
	params := make([]any, len(numbers))
	for i, n := range numbers {
		if n == nil || !n.IsUint64() {
			return nil, errors.New("batch headers require numeric blocks")
		}
		block, err := trustedBlock(n)
		if err != nil {
			return nil, err
		}
		params[i] = []any{trustedRequest{Kind: "header", Block: block}}
	}
	headers := make([]*types.Header, 0, len(numbers))
	for start := 0; start < len(params); start += maxBatchCalls {
		end := min(start+maxBatchCalls, len(params))
		rows, err := p.client.callBatch(ctx, p.scope.ChainID, "invisi_readChainState", params[start:end])
		if err != nil {
			var remote *ProtocolRpcError
			var httpError *HTTPError
			if !(errors.As(err, &remote) && (remote.Code == -32601 || remote.Code == -32602 || remote.Code == -32004)) &&
				!(errors.As(err, &httpError) && (httpError.StatusCode == 400 || httpError.StatusCode == 405 || httpError.StatusCode == 413 || httpError.StatusCode == 501)) {
				return nil, err
			}
			singles := make([]*types.Header, len(numbers))
			for i, n := range numbers {
				h, e := p.HeaderByNumber(ctx, n)
				if e != nil {
					return nil, e
				}
				singles[i] = h
			}
			return singles, nil
		}
		for i, raw := range rows {
			var out trustedResponse
			if err = json.Unmarshal(raw, &out); err != nil {
				return nil, err
			}
			if err = p.validateResponse(out); err != nil {
				return nil, err
			}
			h := out.Header
			if h == nil {
				return nil, ethereum.NotFound
			}
			if h.Number == nil || !h.Number.IsUint64() || h.Number.Cmp(numbers[start+i]) != 0 || h.Hash() != out.HeaderHash {
				return nil, errors.New("invalid trusted batch header")
			}
			headers = append(headers, h)
		}
	}
	return headers, nil
}
