package session

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"sync"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/invisi-labs/invisi-sdk-go/internal/storewatch"
	"github.com/invisi-labs/invisi-sdk-go/protocol"
	"github.com/invisi-labs/invisi-sdk-go/protocol/receipts"
	protocolrpc "github.com/invisi-labs/invisi-sdk-go/rpc"
	"github.com/invisi-labs/invisi-sdk-go/rpc/chain"
	"github.com/invisi-labs/invisi-sdk-go/sdk"
)

var ErrPublicHistoryReorg = errors.New("public history reorg; account reset required")

type PublicRetention struct{ MaxBytes, MaxPages, MaxPageBytes int }

func (r PublicRetention) Defaults() PublicRetention {
	if r.MaxBytes == 0 {
		r.MaxBytes = 128 * 1024 * 1024
	}
	if r.MaxPages == 0 {
		r.MaxPages = 4096
	}
	if r.MaxPageBytes == 0 {
		r.MaxPageBytes = 8 * 1024 * 1024
	}
	return r
}

// A compact transaction contains a decoded Batch only. Receipt and Header
// are populated exclusively by the receipt-backed discovery path.
type PublicTransaction struct {
	PositionValidated bool
	Receipt           *types.Receipt
	Header            *types.Header
	Batch             receipts.Batch
}
type PublicPage struct {
	Range        BlockRange
	Block        protocolrpc.CanonicalBlock
	Headers      []protocolrpc.CanonicalBlock
	Transactions []PublicTransaction
}
type PublicPageReference struct {
	Range  BlockRange
	Digest [32]byte
	Bytes  int
	Data   json.RawMessage `json:"data,omitempty"`
}
type PublicHistoryState struct {
	KnownHead, IndexedHead *protocolrpc.CanonicalBlock
	// A distinct wire key ignores pre-upgrade FinalizedHead values inferred
	// from event coverage, which carry no evidence of native finality.
	FinalizedHead        *protocolrpc.CanonicalBlock `json:"VerifiedFinalizedHead,omitempty"`
	Revision, Generation uint64
	Coverage             []CoverageRange
	Pages                []PublicPageReference
}
type PublicHistoryStore interface {
	Read(context.Context, string) (PublicHistoryState, error)
	Update(context.Context, string, func(*PublicHistoryState) error) error
	Retention() PublicRetention
}
type PublicHistoryPayloadStore interface {
	ReadPayload(context.Context, string, PublicPageReference) (json.RawMessage, error)
}
type MemoryPublicHistoryStore struct {
	mu        sync.Mutex
	states    map[string]PublicHistoryState
	payloads  map[string]map[string]json.RawMessage
	retention PublicRetention
}

func NewMemoryPublicHistoryStore(r PublicRetention) *MemoryPublicHistoryStore {
	return &MemoryPublicHistoryStore{states: map[string]PublicHistoryState{}, payloads: map[string]map[string]json.RawMessage{}, retention: r.Defaults()}
}
func (s *MemoryPublicHistoryStore) Retention() PublicRetention { return s.retention }
func ClonePublicHistory(v PublicHistoryState) (PublicHistoryState, error) {
	b, e := json.Marshal(v)
	if e != nil {
		return PublicHistoryState{}, e
	}
	var out PublicHistoryState
	e = json.Unmarshal(b, &out)
	return out, e
}
func (s *MemoryPublicHistoryStore) Read(ctx context.Context, key string) (PublicHistoryState, error) {
	if e := ctx.Err(); e != nil {
		return PublicHistoryState{}, e
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return ClonePublicHistory(s.states[key])
}
func publicPageKey(q BlockRange) string { return fmt.Sprintf("%d:%d", q.FromBlock, q.ToBlock) }
func (s *MemoryPublicHistoryStore) ReadPayload(ctx context.Context, key string, ref PublicPageReference) (json.RawMessage, error) {
	if e := ctx.Err(); e != nil {
		return nil, e
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	raw := s.payloads[key][publicPageKey(ref.Range)]
	if sha256.Sum256(raw) != ref.Digest {
		return nil, errors.New("public page missing or corrupt")
	}
	return append(json.RawMessage(nil), raw...), nil
}
func (s *MemoryPublicHistoryStore) ObserveScopeWrites(scope string) func() bool {
	return storewatch.Observe(s, scope)
}

func (s *MemoryPublicHistoryStore) Update(ctx context.Context, key string, fn func(*PublicHistoryState) error) error {
	defer storewatch.Write(s, key)()
	s.mu.Lock()
	defer s.mu.Unlock()
	v, e := ClonePublicHistory(s.states[key])
	if e != nil {
		return e
	}
	if e = fn(&v); e != nil {
		return e
	}
	if e = ctx.Err(); e != nil {
		return e
	}
	v.Revision++
	payloads := map[string]json.RawMessage{}
	for i := range v.Pages {
		ref := &v.Pages[i]
		pkey := publicPageKey(ref.Range)
		if len(ref.Data) > 0 {
			payloads[pkey] = append(json.RawMessage(nil), ref.Data...)
		} else {
			payloads[pkey] = s.payloads[key][pkey]
		}
		ref.Data = nil
	}
	s.states[key], e = ClonePublicHistory(v)
	if e == nil {
		s.payloads[key] = payloads
	}
	return e
}

func updatePublicHistory(ctx context.Context, store PublicHistoryStore, key string, change func(*PublicHistoryState) error) error {
	defer storewatch.WriteAdapter(store, key)()
	return store.Update(ctx, key, change)
}

func PutPublicPage(ctx context.Context, s PublicHistoryStore, key string, p PublicPage, generation uint64) error {
	return putPublicPage(ctx, s, key, p, generation, false)
}

func putPublicPage(ctx context.Context, s PublicHistoryStore, key string, p PublicPage, generation uint64, compact bool) error {
	raw, e := json.Marshal(p)
	if e != nil {
		return e
	}
	r := s.Retention().Defaults()
	if !compact && len(raw) > r.MaxPageBytes {
		return errors.New("public page exceeds byte limit; use a smaller range")
	}
	return updatePublicHistory(ctx, s, key, func(v *PublicHistoryState) error {
		if v.Generation != generation {
			return errors.New("public history generation changed")
		}
		var e error
		v.Coverage, e = MergeCoverage(v.Coverage, CoverageRange{p.Range.FromBlock, p.Block})
		if e != nil {
			return e
		}
		refs := v.Pages[:0]
		for _, ref := range v.Pages {
			if ref.Range != p.Range {
				refs = append(refs, ref)
			}
		}
		// Reassembled blocks can exceed the retention budget. They still
		// reach the current scan but must be downloaded again for offline reuse.
		v.Pages = refs
		if len(raw) <= r.MaxPageBytes {
			v.Pages = append(refs, PublicPageReference{p.Range, sha256.Sum256(raw), len(raw), raw})
		}
		sort.Slice(v.Pages, func(i, j int) bool { return v.Pages[i].Range.ToBlock > v.Pages[j].Range.ToBlock })
		bytes := 0
		keep := 0
		for _, ref := range v.Pages {
			if keep == r.MaxPages || bytes+ref.Bytes > r.MaxBytes {
				break
			}
			bytes += ref.Bytes
			keep++
		}
		v.Pages = v.Pages[:keep]
		return nil
	})
}
func retainedPublicPage(v PublicHistoryState, q BlockRange) (PublicPage, bool) {
	result := PublicPage{Range: q}
	cursor := q.FromBlock
	for cursor <= q.ToBlock {
		found := false
		for _, r := range v.Pages {
			if r.Range.FromBlock > cursor || r.Range.ToBlock < cursor || r.Digest != sha256.Sum256(r.Data) {
				continue
			}
			var p PublicPage
			if json.Unmarshal(r.Data, &p) != nil {
				continue
			}
			end := r.Range.ToBlock
			if end > q.ToBlock {
				end = q.ToBlock
			}
			for n := cursor; ; n++ {
				index := n - r.Range.FromBlock
				if index >= uint64(len(p.Headers)) {
					break
				}
				result.Headers = append(result.Headers, p.Headers[index])
				result.Block = p.Headers[index]
				if n == end {
					break
				}
			}
			if result.Block.Number != end {
				continue
			}
			for _, tx := range p.Transactions {
				if tx.Receipt != nil && tx.Receipt.BlockNumber != nil && tx.Receipt.BlockNumber.Uint64() >= cursor && tx.Receipt.BlockNumber.Uint64() <= end {
					result.Transactions = append(result.Transactions, tx)
				}
			}
			if end == q.ToBlock {
				return result, true
			}
			cursor = end + 1
			found = true
			break
		}
		if !found {
			return PublicPage{}, false
		}
	}
	return PublicPage{}, false
}

type HistoryMode string

const (
	CompactHistory HistoryMode = "compact"
	ReceiptHistory HistoryMode = "receipts"
)

type PublicHistoryOptions struct {
	// Mode defaults to CompactHistory for TrustedProvider and ReceiptHistory
	// for independent providers. There is no fallback on a compact scan error.
	Mode        HistoryMode
	Store       PublicHistoryStore
	Protocol    *chain.Protocol
	Provider    sdk.Provider
	ProtocolRPC *protocolrpc.ProtocolRpcClient
}

var publicHistoryGates sync.Map

func publicGate(store PublicHistoryStore) chan struct{} {
	gate := make(chan struct{}, 1)
	actual, _ := publicHistoryGates.LoadOrStore(store, gate)
	return actual.(chan struct{})
}

type PublicHistory struct {
	preparationCapture *preparationCapture
	options            PublicHistoryOptions
	key                string
	gate               chan struct{}
}

func NewPublicHistory(o PublicHistoryOptions) (*PublicHistory, error) {
	if o.Protocol == nil || o.Provider == nil || o.ProtocolRPC == nil {
		return nil, errors.New("public history connections required")
	}
	if o.Mode == "" {
		o.Mode = ReceiptHistory
		if _, ok := o.Provider.(*protocolrpc.TrustedProvider); ok {
			o.Mode = CompactHistory
		}
	}
	if o.Mode != CompactHistory && o.Mode != ReceiptHistory {
		return nil, errors.New("invalid history mode")
	}
	o.ProtocolRPC = o.ProtocolRPC.WithProvider(o.Provider)
	if o.Store == nil {
		o.Store = NewMemoryPublicHistoryStore(PublicRetention{})
	}
	d := o.Protocol.Deployment()
	key := fmt.Sprintf("%d:%s:%s:%d", o.Protocol.Context().ChainID, d.Protocol.Address.Hex(), d.Protocol.RuntimeCodeHash.Hex(), d.Protocol.FromBlock)
	if o.Mode == CompactHistory {
		// Never satisfy receipt verification from a compact index cache.
		raw, err := json.Marshal(d)
		if err != nil {
			return nil, err
		}
		key += fmt.Sprintf(":compact-v1:%x", sha256.Sum256(raw))
	}
	return &PublicHistory{options: o, key: key, gate: publicGate(o.Store), preparationCapture: &preparationCapture{paths: map[common.Hash]protocolrpc.Membership{}}}, nil
}
func (h *PublicHistory) Store() PublicHistoryStore { return h.options.Store }
func (h *PublicHistory) Key() string               { return h.key }
func (h *PublicHistory) Snapshot(ctx context.Context) (PublicHistoryState, error) {
	return h.options.Store.Read(ctx, h.key)
}
func (h *PublicHistory) PruneBefore(ctx context.Context, block uint64) error {
	return updatePublicHistory(ctx, h.options.Store, h.key, func(v *PublicHistoryState) error {
		refs := v.Pages[:0]
		for _, r := range v.Pages {
			if r.Range.ToBlock >= block {
				refs = append(refs, r)
			}
		}
		v.Pages = refs
		return nil
	})
}
func (h *PublicHistory) checkCanonical(ctx context.Context, v PublicHistoryState) error {
	if h.options.Mode == CompactHistory {
		return h.checkCompactCanonical(ctx, v)
	}
	for offset := 0; offset < len(v.Coverage); offset += 20 {
		ranges := v.Coverage[offset:min(offset+20, len(v.Coverage))]
		numbers := make([]*big.Int, len(ranges))
		for i, r := range ranges {
			numbers[i] = new(big.Int).SetUint64(r.Block.Number)
		}
		var headers []*types.Header
		var err error
		if len(numbers) == 1 {
			var head *types.Header
			head, err = h.options.Provider.HeaderByNumber(ctx, numbers[0])
			headers = []*types.Header{head}
		} else {
			headers, err = readCanonicalHeaders(ctx, h.options.Provider, numbers)
		}
		if err != nil {
			return err
		}
		if len(headers) != len(numbers) {
			return errors.New("incomplete canonical history headers")
		}
		for i, head := range headers {
			if head == nil || head.Number == nil || head.Number.Cmp(numbers[i]) != 0 {
				return errors.New("invalid canonical history header")
			}
		}
		for i, r := range ranges {
			if headers[i].Hash() == r.Block.Hash {
				continue
			}
			return h.rewindCanonicalHistory(ctx, v.Generation)
		}
	}
	return nil
}
func (h *PublicHistory) rewindCanonicalHistory(ctx context.Context, generation uint64) error {
	err := updatePublicHistory(ctx, h.options.Store, h.key, func(s *PublicHistoryState) error {
		if s.Generation != generation {
			return errors.New("public history generation changed")
		}
		s.Generation++
		s.FinalizedHead = nil
		s.Coverage = nil
		s.Pages = nil
		return nil
	})
	if err != nil {
		return err
	}
	return ErrPublicHistoryReorg
}

func (h *PublicHistory) Page(ctx context.Context, q BlockRange, offline bool) (PublicPage, error) {
	if h.options.Mode == CompactHistory {
		return h.compactPage(ctx, q, offline)
	}
	// Downloads continue for other waiters after an individual subscriber cancels.
	done := make(chan struct{})
	var result PublicPage
	var err error
	go func() {
		defer close(done)
		h.gate <- struct{}{}
		defer func() { <-h.gate }()
		result, err = h.page(context.WithoutCancel(ctx), q, offline)
	}()
	select {
	case <-ctx.Done():
		return PublicPage{}, ctx.Err()
	case <-done:
		return result, err
	}
}
func (h *PublicHistory) page(ctx context.Context, q BlockRange, offline bool) (PublicPage, error) {
	v, e := h.Snapshot(ctx)
	if e != nil {
		return PublicPage{}, e
	}
	if !offline {
		if e = h.checkCanonical(ctx, v); e != nil {
			return PublicPage{}, e
		}
	}
	loaded := v
	if payloadStore, ok := h.options.Store.(PublicHistoryPayloadStore); ok {
		loaded.Pages = append([]PublicPageReference(nil), v.Pages...)
		for i := range loaded.Pages {
			ref := &loaded.Pages[i]
			if ref.Range.ToBlock >= q.FromBlock && ref.Range.FromBlock <= q.ToBlock {
				raw, err := payloadStore.ReadPayload(ctx, h.key, *ref)
				if err == nil {
					ref.Data = raw
				}
			}
		}
	}
	if p, ok := retainedPublicPage(loaded, q); ok {
		return p, nil
	}
	if offline {
		return PublicPage{}, errors.New("public history page not retained")
	}
	if q.FromBlock > q.ToBlock || q.ToBlock-q.FromBlock >= 256 {
		return PublicPage{}, errors.New("public page must contain 1..256 blocks")
	}
	p := PublicPage{Range: q}
	// Keep the complete original headers for receipt decoding as well as the
	// normalized parent chain. Batch-capable providers retain their own full
	// header/deployment validation; arbitrary providers use bounded reads.
	originalHeaders, e := publicPageHeaders(ctx, h.options.Provider, q)
	if e != nil {
		return p, e
	}
	if len(originalHeaders) != int(q.ToBlock-q.FromBlock+1) {
		return p, errors.New("incomplete public headers")
	}
	for i, head := range originalHeaders {
		n := q.FromBlock + uint64(i)
		if head == nil || head.Number == nil || !head.Number.IsUint64() || head.Number.Uint64() != n {
			return p, errors.New("invalid public header")
		}
		b := protocolrpc.CanonicalBlock{Number: n, Hash: head.Hash(), ParentHash: head.ParentHash, Timestamp: head.Time}
		if len(p.Headers) > 0 && b.ParentHash != p.Headers[len(p.Headers)-1].Hash {
			return p, errors.New("public header chain mismatch")
		}
		p.Headers = append(p.Headers, b)
		p.Block = b
	}
	var memberships []protocolrpc.Membership
	e = h.options.ProtocolRPC.VerifyHistoryBatch(ctx, h.options.Protocol.Context(), p.Headers, func(rpc *protocolrpc.ProtocolRpcClient) error {
		query := protocolrpc.ProtocolUpdateRange{FromBlock: q.FromBlock, ToBlock: q.ToBlock}
		ns, cs, e := rpc.GetHistoryUpdates(ctx, h.options.Protocol.Context(), query)
		if e != nil {
			return e
		}
		if ns.Block != p.Block || cs.Block != p.Block {
			return errors.New("public discovery anchor mismatch")
		}
		hashes := map[common.Hash]bool{}
		for _, n := range ns.Notes {
			hashes[n.TransactionHash] = true
		}
		for _, c := range cs.Transitions {
			hashes[c.TransactionHash] = true
		}
		decoder, e := receipts.NewDecoder(protocol.TransactionContext{ChainID: new(big.Int).SetUint64(h.options.Protocol.Context().ChainID), ProtocolAddress: h.options.Protocol.Context().ProtocolAddress})
		if e != nil {
			return e
		}
		pageBytes := 0
		var positions []protocolrpc.MembershipInput
		for hash := range hashes {
			r, e := h.options.Provider.TransactionReceipt(ctx, hash)
			if e != nil {
				return e
			}
			if r == nil || r.Status != types.ReceiptStatusSuccessful || r.TxHash != hash || r.BlockNumber == nil || !r.BlockNumber.IsUint64() || r.BlockNumber.Uint64() < q.FromBlock || r.BlockNumber.Uint64() > q.ToBlock {
				return errors.New("invalid public receipt")
			}
			b := p.Headers[r.BlockNumber.Uint64()-q.FromBlock]
			if r.BlockHash != b.Hash {
				return errors.New("public receipt not canonical")
			}
			head := originalHeaders[r.BlockNumber.Uint64()-q.FromBlock]
			logs := []types.Log{}
			for _, l := range r.Logs {
				if l == nil {
					return errors.New("nil public log")
				}
				if l.Address != h.options.Protocol.Context().ProtocolAddress {
					continue
				}
				if l.Removed || l.TxHash != hash || l.BlockHash != b.Hash || l.BlockNumber != b.Number {
					return errors.New("invalid public log binding")
				}
				logs = append(logs, *l)
			}
			batch, e := decoder.Decode(receipts.Block{Number: b.Number, Hash: b.Hash, ParentHash: b.ParentHash, Timestamp: b.Timestamp}, logs)
			if e != nil {
				return e
			}
			for _, o := range batch.Outputs {
				positions = append(positions, protocolrpc.MembershipInput{TreeID: o.TreeID, LeafIndex: o.LeafIndex, Commitment: o.Commitment})
			}
			for _, o := range batch.CreditStates {
				positions = append(positions, protocolrpc.MembershipInput{TreeID: o.TreeID, LeafIndex: o.LeafIndex, Commitment: o.Commitment})
			}
			tx := PublicTransaction{PositionValidated: true, Receipt: r, Header: head, Batch: batch}
			encoded, err := json.Marshal(tx)
			if err != nil {
				return err
			}
			pageBytes += len(encoded)
			if pageBytes > h.options.Store.Retention().Defaults().MaxPageBytes {
				return errors.New("public page exceeds byte limit; use a smaller range")
			}
			p.Transactions = append(p.Transactions, PublicTransaction{PositionValidated: true, Receipt: r, Header: head, Batch: batch})
		}
		for start := 0; start < len(positions); start += protocolrpc.MaxMembershipBatch {
			end := min(start+protocolrpc.MaxMembershipBatch, len(positions))
			batch, err := rpc.GetMemberships(ctx, h.options.Protocol.Context(), positions[start:end], p.Block)
			if err != nil {
				return err
			}
			memberships = append(memberships, batch...)
		}
		sort.Slice(p.Transactions, func(i, j int) bool {
			a, b := p.Transactions[i].Receipt, p.Transactions[j].Receipt
			if a.BlockNumber.Cmp(b.BlockNumber) != 0 {
				return a.BlockNumber.Cmp(b.BlockNumber) < 0
			}
			return a.TransactionIndex < b.TransactionIndex
		})
		return nil
	})
	if e != nil {
		var mismatch *protocolrpc.HistoryBlockMismatch
		if errors.As(e, &mismatch) && mismatch.Expected == p.Block {
			return p, h.rewindCanonicalHistory(ctx, v.Generation)
		}
		return p, e
	}
	if e = PutPublicPage(ctx, h.options.Store, h.key, p, v.Generation); e != nil {
		return p, e
	}
	for _, membership := range memberships {
		h.preparationCapture.record(membership)
	}
	return p, nil
}
