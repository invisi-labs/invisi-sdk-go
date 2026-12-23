package session

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"math/big"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/invisi-labs/invisi-sdk-go/protocol"
	"github.com/invisi-labs/invisi-sdk-go/protocol/receipts"
	protocolrpc "github.com/invisi-labs/invisi-sdk-go/rpc"
)

// ErrOnlineMembershipRequired prevents offline discovery from accepting an
// owned compact output without checking its Merkle path.
var ErrOnlineMembershipRequired = errors.New("compact output requires online membership verification")

// ErrCompactHistoryPending indicates that an exact PublicHistory.Page read
// could not be satisfied yet. Streaming scans commit only the covered subset.
var ErrCompactHistoryPending = errors.New("compact history range not fully indexed")

func (h *PublicHistory) acceptsScan(scan PrivateScanState, public PublicHistoryState) bool {
	if scan.Generation != public.Generation {
		return false
	}
	if !scan.Compact {
		return true
	}
	if h.options.Mode != CompactHistory {
		return false
	}
	// Generations are local to a cache. A replacement may contradict the
	// wallet at the same height or through the parent of a neighboring block.
	return compactLinksAgree(append(compactPublicPoints(public), compactScanPoints(scan)...)...)
}

func (h *PublicHistory) fetchSpan(localSize uint64) uint64 {
	if h.options.Mode == CompactHistory {
		return protocolrpc.MaxEventBlocks
	}
	return localSize
}

func highestCoverage(ranges []CoverageRange) *protocolrpc.CanonicalBlock {
	var highest *protocolrpc.CanonicalBlock
	for i := range ranges {
		if highest == nil || ranges[i].Block.Number > highest.Number {
			highest = &ranges[i].Block
		}
	}
	return highest
}

// Page retains its exact-range contract. Wallet sync streams compact pages
// directly so sparse ranges need no dense header list or per-height reads.
func (h *PublicHistory) compactPage(ctx context.Context, q BlockRange, offline bool) (PublicPage, error) {
	result := PublicPage{Range: q}
	err := h.walkPages(ctx, q, offline, "forward", 256, func(p PublicPage) error {
		result.Block = p.Block
		result.Transactions = append(result.Transactions, p.Transactions...)
		return nil
	})
	if err != nil {
		return PublicPage{}, err
	}
	if result.Block.Hash == (common.Hash{}) || result.Block.Number != q.ToBlock {
		return PublicPage{}, ErrCompactHistoryPending
	}
	return result, nil
}

func (h *PublicHistory) walkPages(ctx context.Context, q BlockRange, offline bool, direction string, size uint64, visit func(PublicPage) error) error {
	if h.options.Mode != CompactHistory {
		page, err := h.Page(ctx, q, offline)
		if err != nil {
			return err
		}
		return visit(page)
	}
	if q.FromBlock > q.ToBlock || q.ToBlock-q.FromBlock >= protocolrpc.MaxEventBlocks || q.ToBlock > 1<<53-1 || size == 0 || size > 256 {
		return errors.New("invalid compact history range or local page size")
	}
	select {
	case h.gate <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-h.gate }()
	snapshot, err := h.Snapshot(ctx)
	if err != nil {
		return err
	}
	if !offline {
		chain, err := h.options.Provider.ChainID(ctx)
		if err != nil {
			return err
		}
		if chain == nil || !chain.IsUint64() || chain.Uint64() != h.options.Protocol.Context().ChainID {
			return errors.New("compact history provider chain mismatch")
		}
		if err = h.checkCanonical(ctx, snapshot); err != nil {
			return err
		}
	}
	// A wallet callback may read public history itself. Release the download
	// gate for local processing. Generation and revision fences guard commits.
	yield := func(page PublicPage) error {
		<-h.gate
		defer func() { h.gate <- struct{}{} }()
		if err := ctx.Err(); err != nil {
			return err
		}
		return visit(page)
	}
	// A download can evict an older retained page. Other wallets can also
	// prune or rewind the cache while the download gate is released for a callback.
	reload := func() error {
		current, err := h.Snapshot(ctx)
		if err != nil {
			return err
		}
		if current.Generation != snapshot.Generation {
			return ErrPublicHistoryReorg
		}
		snapshot = current
		return nil
	}
	forward := direction == "forward"
	for first := true; q.FromBlock <= q.ToBlock; first = false {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !first {
			if err := reload(); err != nil {
				return err
			}
		}
		var cached *PublicPageReference
		missing := q
		for i := range snapshot.Pages {
			ref := &snapshot.Pages[i]
			r := ref.Range
			if r.ToBlock > q.ToBlock || r.ToBlock < q.FromBlock {
				continue
			}
			if (forward && r.FromBlock <= q.FromBlock) || (!forward && r.ToBlock == q.ToBlock) {
				cached = ref
				break
			}
			if forward {
				missing.ToBlock = min(missing.ToBlock, r.FromBlock-1)
			} else {
				missing.FromBlock = max(missing.FromBlock, r.ToBlock+1)
			}
		}
		if cached != nil {
			p, err := h.cachedCompactPage(ctx, *cached, max(q.FromBlock, cached.Range.FromBlock))
			if err != nil {
				// A separate handle can evict a payload between reading its
				// reference and reading the data. Replan only a proven eviction.
				if !offline {
					if e := reload(); e != nil {
						return e
					}
					if !slices.ContainsFunc(snapshot.Pages, func(ref PublicPageReference) bool {
						return ref.Range == cached.Range
					}) {
						continue
					}
				}
				return err
			}
			if err = h.visitCachedCompact(ctx, p, offline, forward, size, yield); err != nil {
				return err
			}
			if forward {
				q.FromBlock = p.Range.ToBlock + 1
			} else if p.Range.FromBlock == q.FromBlock {
				return nil
			} else {
				q.ToBlock = p.Range.FromBlock - 1
			}
			continue
		}
		if offline {
			return errors.New("compact history page not retained")
		}
		request := protocolrpc.EventsRequest{FromBlock: missing.FromBlock, ToBlock: missing.ToBlock, Direction: direction}
		var through uint64
		covered := false
		err = h.options.ProtocolRPC.ScanEvents(ctx, h.options.Protocol.Context(), request, func(batch protocolrpc.EventsBatch) error {
			covered = true
			through = max(through, batch.Covered.Through)
			return h.consumeCompactBatch(ctx, batch, forward, size, snapshot.Generation, yield)
		})
		if err != nil {
			return err
		}
		// A forward reader (including chronological Credit replay) cannot
		// skip a gap. Backward recovery can still visit older retained pages
		// and gaps below a clipped or entirely unavailable newer segment.
		if forward && (!covered || through < missing.ToBlock) {
			return nil
		}
		if forward {
			q.FromBlock = missing.ToBlock + 1
		} else if missing.FromBlock == q.FromBlock {
			return nil
		} else {
			q.ToBlock = missing.FromBlock - 1
		}
	}
	return nil
}

func (h *PublicHistory) cachedCompactPage(ctx context.Context, ref PublicPageReference, from uint64) (PublicPage, error) {
	raw := ref.Data
	if store, ok := h.options.Store.(PublicHistoryPayloadStore); ok {
		var err error
		raw, err = store.ReadPayload(ctx, h.key, ref)
		if err != nil {
			return PublicPage{}, err
		}
	}
	var p PublicPage
	if sha256.Sum256(raw) != ref.Digest || json.Unmarshal(raw, &p) != nil || p.Range != ref.Range ||
		p.Block.Number != p.Range.ToBlock || p.Block.Hash == (common.Hash{}) {
		return PublicPage{}, errors.New("invalid retained compact history")
	}
	txs := p.Transactions[:0]
	for _, tx := range p.Transactions {
		if tx.PositionValidated || tx.Receipt != nil || tx.Header != nil || len(tx.Batch.Logs) == 0 ||
			tx.Batch.Block.Number < p.Range.FromBlock || tx.Batch.Block.Number > p.Range.ToBlock {
			return PublicPage{}, errors.New("invalid retained compact transaction")
		}
		if tx.Batch.Block.Number >= from {
			txs = append(txs, tx)
		}
	}
	p.Range.FromBlock = from
	p.Transactions = txs
	return p, nil
}

// Group complete heights, not transactions. A retained page may have been
// downloaded by another account with a larger local work limit.
func compactGroups(txs []PublicTransaction, size uint64) [][]PublicTransaction {
	groups := [][]PublicTransaction{}
	var count uint64
	start := 0
	for i, tx := range txs {
		if i > 0 && tx.Batch.Block.Number == txs[i-1].Batch.Block.Number {
			continue
		}
		if count == size {
			groups = append(groups, txs[start:i])
			start = i
			count = 0
		}
		count++
	}
	return append(groups, txs[start:])
}

func (h *PublicHistory) visitCachedCompact(ctx context.Context, p PublicPage, offline, forward bool, size uint64, visit func(PublicPage) error) error {
	// An offline reader has no source for additional canonical endpoints.
	// Keep the verified interval atomic and bound detection inside the visit.
	if offline {
		return visit(p)
	}
	groups := compactGroups(p.Transactions, size)
	for i := range groups {
		j := i
		if !forward {
			j = len(groups) - 1 - i
		}
		from := p.Range.FromBlock
		if j > 0 {
			prev := groups[j-1]
			from = prev[len(prev)-1].Batch.Block.Number + 1
		}
		anchor := p.Block
		txs := groups[j]
		if j < len(groups)-1 {
			last := txs[len(txs)-1].block()
			var err error
			anchor, err = h.compactAnchor(ctx, last.Number, last.Hash)
			if err != nil {
				return err
			}
			if anchor != last {
				return errors.New("cached compact block differs from canonical anchor")
			}
		}
		if err := visit(PublicPage{Range: BlockRange{from, anchor.Number}, Block: anchor, Transactions: txs}); err != nil {
			return err
		}
	}
	return nil
}

// Verify each coverage endpoint against the configured provider. Split local
// work by changed heights, never by the (potentially enormous) empty gaps.
func (h *PublicHistory) consumeCompactBatch(ctx context.Context, batch protocolrpc.EventsBatch, forward bool, size, generation uint64, visit func(PublicPage) error) error {
	scope := h.options.Protocol.Context()
	decoder, err := receipts.NewDecoder(protocol.TransactionContext{ChainID: new(big.Int).SetUint64(scope.ChainID), ProtocolAddress: scope.ProtocolAddress})
	if err != nil {
		return err
	}
	blocks := batch.Blocks
	if !forward {
		slices.Reverse(blocks)
	}
	chunks := max(1, (len(blocks)+int(size)-1)/int(size))
	// Check the server's anchor before committing even the first local chunk.
	end, err := h.compactAnchor(ctx, batch.Covered.Through, batch.Covered.EndHash)
	if err != nil {
		return err
	}
	for i := range chunks {
		j := i
		if !forward {
			j = chunks - i - 1
		}
		start := j * int(size)
		stop := min(start+int(size), len(blocks))
		from := batch.Covered.From
		if start > 0 {
			from = blocks[start-1].Height + 1
		}
		anchor := end
		if stop < len(blocks) {
			last := blocks[stop-1]
			anchor, err = h.compactAnchor(ctx, last.Height, last.Hash)
			if err != nil {
				return err
			}
		}
		p := PublicPage{Range: BlockRange{from, anchor.Number}, Block: anchor}
		for _, b := range blocks[start:stop] {
			if b.Height == anchor.Number && (b.Hash != anchor.Hash || b.ParentHash != anchor.ParentHash || b.Timestamp != anchor.Timestamp) {
				return errors.New("compact block differs from canonical anchor")
			}
			for _, tx := range b.Transactions {
				if err := ctx.Err(); err != nil {
					return err
				}
				var logs []types.Log
				for _, l := range tx.Logs {
					if l.Address == scope.ProtocolAddress {
						logs = append(logs, l)
					}
				}
				if len(logs) == 0 {
					continue
				}
				decoded, err := decoder.Decode(receipts.Block{Number: b.Height, Hash: b.Hash, ParentHash: b.ParentHash, Timestamp: b.Timestamp}, logs)
				if err != nil {
					return err
				}
				p.Transactions = append(p.Transactions, PublicTransaction{Batch: decoded})
			}
		}
		if err = putPublicPage(ctx, h.options.Store, h.key, p, generation, true); err != nil {
			return err
		}
		if err = visit(p); err != nil {
			return err
		}
	}
	return nil
}

func (s *WalletSession) verifyCompactSource(ctx context.Context, block protocolrpc.CanonicalBlock) error {
	header, err := s.options.Provider.HeaderByNumber(ctx, new(big.Int).SetUint64(block.Number))
	if err != nil {
		return err
	}
	if header == nil || header.Number == nil || !header.Number.IsUint64() || header.Number.Uint64() != block.Number ||
		header.Hash() != block.Hash || header.Time != block.Timestamp || header.ParentHash != block.ParentHash {
		return errors.New("compact delivery source block mismatch")
	}
	return nil
}

func (h *PublicHistory) compactAnchor(ctx context.Context, height uint64, hash common.Hash) (protocolrpc.CanonicalBlock, error) {
	header, err := h.options.Provider.HeaderByNumber(ctx, new(big.Int).SetUint64(height))
	if err != nil {
		return protocolrpc.CanonicalBlock{}, err
	}
	if header == nil || header.Number == nil || !header.Number.IsUint64() || header.Number.Uint64() != height || header.Hash() != hash {
		return protocolrpc.CanonicalBlock{}, errors.New("compact coverage anchor mismatch")
	}
	return protocolrpc.CanonicalBlock{Number: height, Hash: hash, Timestamp: header.Time, ParentHash: header.ParentHash}, nil
}

// Read archived authority into the detached reset snapshot. Restoring the
// journal in a separate store write would mutate the account on a failed
// first page. The normal wallet update reactivates records by their key.
func (s *WalletSession) stageCompactJournals(ctx context.Context, next *WalletState) error {
	return s.visitArchivedJournals(ctx, *next, func(record WalletRecord) error {
		return ApplyWalletRecord(next, record)
	})
}

// Stream cold journals at one revision. Routine polls only need their result
// checkpoints and must not rehydrate old proofs or rewrite archived records.
func (s *WalletSession) visitArchivedJournals(ctx context.Context, v WalletState, visit func(WalletRecord) error) error {
	store, ok := s.recordStore()
	if !ok || v.Records.Version == 0 {
		return nil
	}
	for _, kind := range []string{"operations", "credit-operations"} {
		active := len(v.Operations)
		if kind == "credit-operations" {
			active = len(v.PostpaidCredit.Operations)
		}
		if v.Records.Counts[kind] == uint64(active) {
			continue
		}
		q := RecordQuery{Kind: kind, Limit: 256}
		for {
			page, err := store.ReadRecords(ctx, s.scope, q)
			if err != nil {
				return err
			}
			if page.Revision != v.Revision {
				return errors.New("wallet changed during compact journal read")
			}
			for _, record := range page.Items {
				if !record.Archived {
					continue
				}
				if record.Kind != kind {
					return errors.New("invalid archived operation kind")
				}
				if err = visit(record); err != nil {
					return err
				}
			}
			if page.NextCursor == "" {
				break
			}
			q.Cursor = page.NextCursor
		}
	}
	return nil
}
