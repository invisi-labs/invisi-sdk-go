package session

import (
	"context"
	"errors"
	"math/big"
	"testing"
	"time"

	protocolrpc "github.com/invisi-labs/invisi-sdk-go/rpc"

	"github.com/ethereum/go-ethereum/core/types"
)

type batchedHistoryChain struct {
	historyChain
	batches, fences int
	mode            string
}

func (p *batchedHistoryChain) HeadersByNumber(ctx context.Context, numbers []*big.Int) ([]*types.Header, error) {
	p.batches++
	if p.mode == "error" {
		return nil, errors.New("batch unavailable")
	}
	out := make([]*types.Header, len(numbers))
	for i, n := range numbers {
		out[i] = types.CopyHeader(p.headers[n.Uint64()])
	}
	if p.mode == "short" {
		out = out[:len(out)-1]
	}
	if p.mode == "broken" {
		out[1].ParentHash[0] ^= 1
	}
	if p.mode == "wrong" {
		out[1] = out[0]
	}
	return out, nil
}
func (p *batchedHistoryChain) HeaderByNumber(ctx context.Context, n *big.Int) (*types.Header, error) {
	p.fences++
	if p.mode == "reorg" && p.batches > 0 && n != nil && n.Uint64() == 10 {
		h := types.CopyHeader(p.headers[10])
		h.Extra = []byte{42}
		return h, nil
	}
	return p.historyChain.HeaderByNumber(ctx, n)
}
func TestPublicHistoryBatchHeadersKeepValidationAndFreshFence(t *testing.T) {
	for _, mode := range []string{"ok", "short", "broken", "wrong", "error", "reorg"} {
		t.Run(mode, func(t *testing.T) {
			s, _ := sharedEmptyFixture(t)
			p := &batchedHistoryChain{historyChain: s.options.Provider.(historyChain), mode: mode}
			h, err := NewPublicHistory(PublicHistoryOptions{Protocol: s.protocol, Provider: p, ProtocolRPC: s.rpc})
			if err != nil {
				t.Fatal(err)
			}
			page, err := h.Page(context.Background(), BlockRange{1, 10}, false)
			if p.batches != 1 {
				t.Fatalf("batch header capability unused: %d", p.batches)
			}
			if mode == "ok" {
				if err != nil || len(page.Headers) != 10 || p.fences != 1 {
					t.Fatalf("expected one live page-end fence, got %d: %v", p.fences, err)
				}
				return
			}
			if err == nil {
				t.Fatal("invalid batch committed")
			}
			if mode == "reorg" && !errors.Is(err, ErrPublicHistoryReorg) {
				t.Fatalf("reorg must invalidate the public generation: %v", err)
			}
			state, _ := h.Snapshot(context.Background())
			if len(state.Pages) != 0 {
				t.Fatal("invalid page retained")
			}
		})
	}
}

type coverageProfileProvider struct {
	historyChain
	calls int
	mode  string
	delay time.Duration
}

func (p *coverageProfileProvider) HeaderByNumber(ctx context.Context, number *big.Int) (*types.Header, error) {
	p.calls++
	time.Sleep(p.delay)
	return p.historyChain.HeaderByNumber(ctx, number)
}

func (p *coverageProfileProvider) CanonicalHeadersByNumber(ctx context.Context, numbers []*big.Int) ([]*types.Header, error) {
	if len(numbers) > 20 {
		return nil, errors.New("unexpected batch size")
	}
	p.calls++
	time.Sleep(p.delay)
	headers := make([]*types.Header, len(numbers))
	for i, n := range numbers {
		var err error
		headers[i], err = p.historyChain.HeaderByNumber(ctx, n)
		if err != nil {
			return nil, err
		}
		if p.mode == "reorg" && n.Uint64() == 79 {
			headers[i] = types.CopyHeader(headers[i])
			headers[i].Extra = []byte{99}
		}
	}
	if p.mode == "short" {
		return headers[1:], nil
	}
	return headers, nil
}

func historyCoverageFixture() (*PublicHistory, *coverageProfileProvider, PublicHistoryState) {
	provider := &coverageProfileProvider{historyChain: historyChain{headers: make(map[uint64]*types.Header)}}
	history := &PublicHistory{options: PublicHistoryOptions{Provider: provider, Store: NewMemoryPublicHistoryStore(PublicRetention{})}}
	var state PublicHistoryState
	for n := uint64(1); n < 80; n += 2 {
		header := &types.Header{Number: new(big.Int).SetUint64(n), Time: n}
		provider.headers[n] = header
		block := protocolrpc.CanonicalBlock{Number: n, Hash: header.Hash(), ParentHash: header.ParentHash, Timestamp: header.Time}
		state.Coverage = append(state.Coverage, CoverageRange{n, block})
	}
	return history, provider, state
}

func BenchmarkCachedCanonicalHistory(b *testing.B) {
	history, provider, state := historyCoverageFixture()
	provider.delay = 2 * time.Millisecond
	b.ResetTimer()
	for range b.N {
		if err := history.checkCanonical(b.Context(), state); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(float64(provider.calls)/float64(b.N), "requests/op")
}

func TestCachedCanonicalBatchRejectsTruncationAndRewindsOnReorg(t *testing.T) {
	history, provider, state := historyCoverageFixture()
	ctx := t.Context()
	if err := updatePublicHistory(ctx, history.options.Store, history.key, func(saved *PublicHistoryState) error {
		saved.Coverage = state.Coverage
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	provider.mode = "short"
	if err := history.checkCanonical(ctx, state); err == nil || errors.Is(err, ErrPublicHistoryReorg) {
		t.Fatalf("expected response validation failure: %v", err)
	}
	snapshot, err := history.Snapshot(ctx)
	if err != nil || snapshot.Generation != 0 || len(snapshot.Coverage) != 40 {
		t.Fatalf("coverage mutated on a malformed response: %v, %+v", err, snapshot)
	}
	provider.mode = "reorg"
	provider.calls = 0
	if err := history.checkCanonical(ctx, state); !errors.Is(err, ErrPublicHistoryReorg) {
		t.Fatalf("expected reorg: %v", err)
	}
	snapshot, err = history.Snapshot(ctx)
	if err != nil || snapshot.Generation != 1 || len(snapshot.Coverage) != 0 || provider.calls != 2 {
		t.Fatalf("reorg did not rewind batched coverage: %v, %+v, calls=%d", err, snapshot, provider.calls)
	}
}
