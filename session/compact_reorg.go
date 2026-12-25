package session

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	protocolrpc "github.com/invisi-labs/invisi-sdk-go/rpc"
)

var errCompactFinalityConflict = errors.New("verified compact finalized checkpoint conflicts with chain")

type blockIdentity struct {
	height uint64
	hash   common.Hash
}

// A timeout, an unavailable header or a lagging endpoint is not reorg
// evidence. Only a well-formed canonical header at the same height can
// disprove a stored hash.
func compactConflict(ctx context.Context, provider publicHeaderProvider, stable *protocolrpc.CanonicalBlock, points ...*protocolrpc.CanonicalBlock) (bool, error) {
	blocks := make([]*protocolrpc.CanonicalBlock, 0, len(points)+1)
	seen := make(map[blockIdentity]bool)
	for _, b := range append([]*protocolrpc.CanonicalBlock{stable}, points...) {
		if b == nil || seen[blockIdentity{b.Number, b.Hash}] {
			continue
		}
		seen[blockIdentity{b.Number, b.Hash}] = true
		blocks = append(blocks, b)
	}
	conflict := false
	for len(blocks) > 0 {
		batch := blocks[:min(20, len(blocks))]
		blocks = blocks[len(batch):]
		numbers := make([]*big.Int, len(batch))
		for i, b := range batch {
			numbers[i] = new(big.Int).SetUint64(b.Number)
		}
		var headers []*types.Header
		var err error
		if len(numbers) == 1 {
			var head *types.Header
			head, err = provider.HeaderByNumber(ctx, numbers[0])
			headers = []*types.Header{head}
		} else if len(numbers) == 2 {
			// A clipped page and the higher indexed target are distinct.
			// Keep the common two-header path usable with single-call RPCs.
			headers, err = readPublicHeaders(ctx, provider, numbers)
		} else {
			headers, err = readCanonicalHeaders(ctx, provider, numbers)
		}
		if err != nil {
			return false, err
		}
		if len(headers) != len(numbers) {
			return false, errors.New("incomplete compact checkpoint headers")
		}
		for i, head := range headers {
			if head == nil || head.Number == nil || head.Number.Cmp(numbers[i]) != 0 {
				return false, errors.New("invalid compact checkpoint header")
			}
			if head.Hash() != batch[i].Hash {
				if stable != nil && batch[i].Number <= stable.Number {
					return false, errCompactFinalityConflict
				}
				conflict = true
			}
		}
	}
	return conflict, nil
}

// Keep every previously covered interval below the old checkpoint. A range
// spanning the fork can be clipped because the checkpoint has its own hash.
// Never turn an older hole into coverage.
func stableCoverage(ranges []CoverageRange, stable *protocolrpc.CanonicalBlock) []CoverageRange {
	if stable == nil {
		return nil
	}
	kept := make([]CoverageRange, 0, len(ranges))
	for _, r := range ranges {
		if r.FromBlock > stable.Number {
			continue
		}
		if r.Block.Number > stable.Number {
			r.Block = *stable
		}
		kept = append(kept, r)
	}
	return kept
}

func (h *PublicHistory) checkCompactCanonical(ctx context.Context, v PublicHistoryState) error {
	points := []*protocolrpc.CanonicalBlock{v.IndexedHead}
	for i := range v.Coverage {
		points = append(points, &v.Coverage[i].Block)
	}
	conflict, err := compactConflict(ctx, h.options.Provider, v.FinalizedHead, points...)
	if err != nil || !conflict {
		return err
	}
	err = updatePublicHistory(ctx, h.options.Store, h.key, func(current *PublicHistoryState) error {
		if current.Revision != v.Revision {
			return errors.New("compact history changed during reorg")
		}
		current.Generation++
		current.KnownHead = nil
		current.IndexedHead = nil
		current.Coverage = stableCoverage(current.Coverage, v.FinalizedHead)
		current.Pages = slices.DeleteFunc(current.Pages, func(p PublicPageReference) bool {
			return v.FinalizedHead == nil || p.Range.ToBlock > v.FinalizedHead.Number
		})
		return nil
	})
	if err != nil {
		return err
	}
	return ErrPublicHistoryReorg
}

func (h *PublicHistory) observeCompactHeads(ctx context.Context, chain, indexed, stable *protocolrpc.CanonicalBlock) error {
	// Check the previous branch before installing a newer finalized head.
	// It may already be beyond the fork when an offline wallet comes back.
	select {
	case h.gate <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-h.gate }()
	v, err := h.Snapshot(ctx)
	if err != nil {
		return err
	}
	if err = h.checkCompactCanonical(ctx, v); err != nil {
		if !errors.Is(err, ErrPublicHistoryReorg) {
			return err
		}
		v, err = h.Snapshot(ctx)
		if err != nil {
			return err
		}
	}
	// The native reader may have switched branches between the status
	// query and validation of our old endpoints. Do not install stale
	// finality over coverage from a different observation.
	if stable != nil && (v.FinalizedHead == nil || v.FinalizedHead.Number < stable.Number) {
		// A previous chain tip can be above every indexed page. It carries
		// no coverage and will be superseded by this observation.
		v.KnownHead = nil
		points := append(compactPublicPoints(v), stable, indexed, chain)
		if !compactLinksAgree(points...) {
			return ErrPublicHistoryReorg
		}
		changed, err := compactConflict(ctx, h.options.Provider, nil, points...)
		if err != nil {
			return err
		}
		if changed {
			return ErrPublicHistoryReorg
		}
	}
	return updatePublicHistory(ctx, h.options.Store, h.key, func(current *PublicHistoryState) error {
		if current.Revision != v.Revision {
			return errors.New("compact history changed during observation")
		}
		if current.KnownHead == nil || chain.Number >= current.KnownHead.Number {
			current.KnownHead = chain
		}
		// A temporarily lagging index must not shorten progress to "complete".
		if current.IndexedHead == nil || indexed.Number >= current.IndexedHead.Number {
			current.IndexedHead = indexed
		}
		if stable != nil && (current.FinalizedHead == nil || stable.Number > current.FinalizedHead.Number) {
			current.FinalizedHead = stable
		}
		return nil
	})
}

func higherCompactHead(previous, current *protocolrpc.CanonicalBlock) *protocolrpc.CanonicalBlock {
	if previous != nil && (current == nil || previous.Number > current.Number) {
		return previous
	}
	return current
}

func compactPublicPoints(public PublicHistoryState) []*protocolrpc.CanonicalBlock {
	points := []*protocolrpc.CanonicalBlock{public.KnownHead, public.IndexedHead, public.FinalizedHead}
	for i := range public.Coverage {
		points = append(points, &public.Coverage[i].Block)
	}
	return points
}

// Compare the hash at each known height, including the parent committed to
// by a neighboring header. A sparse gap supplies no evidence either way.
func compactLinksAgree(points ...*protocolrpc.CanonicalBlock) bool {
	hashes := make(map[uint64]common.Hash, len(points))
	check := func(n uint64, hash common.Hash) bool {
		if prior, ok := hashes[n]; ok && prior != hash {
			return false
		}
		hashes[n] = hash
		return true
	}
	for _, b := range points {
		if b == nil {
			continue
		}
		if !check(b.Number, b.Hash) || b.Number > 0 && b.ParentHash != (common.Hash{}) && !check(b.Number-1, b.ParentHash) {
			return false
		}
	}
	return true
}

// Save every old boundary that may disappear in MergeCoverage. No amount of
// offline progress discharges a comparison already awaiting a native read.
func keepUnverifiedEndpoints(scan *PrivateScanState, points []*protocolrpc.CanonicalBlock, public PublicHistoryState, page protocolrpc.CanonicalBlock) {
	known := make(map[uint64]common.Hash)
	for _, b := range append(compactPublicPoints(public), &page) {
		if b != nil {
			known[b.Number] = b.Hash
			if b.Number > 0 && b.ParentHash != (common.Hash{}) {
				known[b.Number-1] = b.ParentHash
			}
		}
	}
	for _, b := range points {
		if b != nil && !retainedAt(scan.VerifiedFinalizedHead, b) && known[b.Number] != b.Hash && !slices.Contains(scan.PendingBranch, *b) {
			scan.PendingBranch = append(scan.PendingBranch, *b)
		}
	}
}

func compactScanPoints(v PrivateScanState) []*protocolrpc.CanonicalBlock {
	points := []*protocolrpc.CanonicalBlock{v.VerifiedFinalizedHead, v.IndexedHead}
	for i := range v.Coverage {
		points = append(points, &v.Coverage[i].Block)
	}
	return points
}

func compactWalletPoints(v WalletState) []*protocolrpc.CanonicalBlock {
	points := append(compactScanPoints(v.Scan), v.ObservedThrough, v.CheckedThrough, v.DiscoveryThrough)
	for i := range v.Scan.PendingBranch {
		points = append(points, &v.Scan.PendingBranch[i])
	}
	return points
}

func retainedAt(stable, b *protocolrpc.CanonicalBlock) bool {
	return stable != nil && b != nil && (b.Number < stable.Number || b.Number == stable.Number && b.Hash == stable.Hash)
}

// An operation may resolve above discovery, then leave the active inventory.
// Its result is still reversible until this wallet verifies finality there.
func (s *WalletSession) compactBranchPoints(ctx context.Context, v *WalletState) ([]*protocolrpc.CanonicalBlock, error) {
	if v.ReversibleResults == nil && v.hasArchivedJournals() {
		// Old stores can have results already in cold storage. Only this
		// initial recovery needs to page through the historical journals.
		results := []protocolrpc.CanonicalBlock{}
		err := s.visitArchivedJournals(ctx, *v, func(record WalletRecord) error {
			var result struct {
				ResolvedAt *protocolrpc.CanonicalBlock
			}
			if err := json.Unmarshal(record.Value, &result); err != nil {
				return err
			}
			if b := result.ResolvedAt; b != nil && !retainedAt(v.Scan.VerifiedFinalizedHead, b) {
				results = append(results, *b)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		v.ReversibleResults = results
	}
	points := compactWalletPoints(*v)
	for i := range v.ReversibleResults {
		points = append(points, &v.ReversibleResults[i])
	}
	return appendJournalPoints(points, *v, v.Scan.VerifiedFinalizedHead), nil
}

// Whole-wallet adapters need no archive index. During a reset the staged
// snapshot also contains all archived operations.
func appendJournalPoints(points []*protocolrpc.CanonicalBlock, v WalletState, stable *protocolrpc.CanonicalBlock) []*protocolrpc.CanonicalBlock {
	for _, op := range v.Operations {
		if op.ResolvedAt != nil && !retainedAt(stable, op.ResolvedAt) {
			points = append(points, op.ResolvedAt)
		}
	}
	for _, op := range v.PostpaidCredit.Operations {
		if op.ResolvedAt != nil && !retainedAt(stable, op.ResolvedAt) {
			points = append(points, op.ResolvedAt)
		}
	}
	return points
}

// Reset replaces coverage on the first verified page. Before that write,
// check the old branch independently of the cache's generation counter and
// include archived operations whose result may no longer be canonical.
func (s *WalletSession) prepareCompactReset(ctx context.Context, before WalletState, next *WalletState, public PublicHistoryState, offline bool) error {
	if err := s.stageCompactJournals(ctx, next); err != nil {
		return err
	}
	stable := before.Scan.VerifiedFinalizedHead
	points := appendJournalPoints(compactWalletPoints(before), *next, stable)
	var conflict bool
	if offline {
		hashes := make(map[uint64]common.Hash)
		for _, b := range compactPublicPoints(public) {
			if b != nil {
				hashes[b.Number] = b.Hash
			}
		}
		for _, point := range points {
			if point == nil {
				continue
			}
			if hash, ok := hashes[point.Number]; ok && hash != point.Hash {
				if stable != nil && point.Number <= stable.Number {
					return errCompactFinalityConflict
				}
				conflict = true
			}
		}
		if !conflict {
			// A later matching tip cannot stand in for an older unresolved
			// boundary on a disjoint branch. Keep all unresolved anchors.
			next.Scan.PendingBranch = slices.Clone(before.Scan.PendingBranch)
			for _, point := range points {
				if point != nil && !retainedAt(stable, point) && hashes[point.Number] != point.Hash && !slices.Contains(next.Scan.PendingBranch, *point) {
					next.Scan.PendingBranch = append(next.Scan.PendingBranch, *point)
				}
			}
		}
	} else {
		var err error
		conflict, err = compactConflict(ctx, s.options.Provider, stable, points...)
		if err != nil {
			return err
		}
		if !conflict && !compactLinksAgree(append(points, compactPublicPoints(public)...)...) {
			return ErrPublicHistoryReorg
		}
	}
	next.Scan.RewindRevision = next.Revision + 1
	next.Scan.CreditReplayRevision = before.Scan.CreditReplayRevision + 1
	next.Scan.VerifiedFinalizedHead = stable
	if !conflict && before.Scan.Compact && (!offline || compactLinksAgree(append(compactPublicPoints(public), before.Scan.IndexedHead)...)) {
		next.Scan.IndexedHead = before.Scan.IndexedHead
	}
	fenceCompactJournals(next, stable, conflict || before.Invalidated && !before.Scan.Compact)
	return nil
}

// The cache can be shared or lost. Each account therefore verifies its own
// previously saved checkpoint before adopting a newer public one.
func (s *WalletSession) reconcileCompactBranch(ctx context.Context, before WalletState, public PublicHistoryState, head protocolrpc.CanonicalBlock) (WalletState, error) {
	stable := before.Scan.VerifiedFinalizedHead
	migrating := before.ReversibleResults == nil && before.hasArchivedJournals()
	points, err := s.compactBranchPoints(ctx, &before)
	if err != nil {
		return before, err
	}
	conflict, err := compactConflict(ctx, s.options.Provider, stable, points...)
	if err != nil {
		return before, err
	}
	if !conflict && !compactLinksAgree(append(points, compactPublicPoints(public)...)...) {
		return before, ErrPublicHistoryReorg
	}
	if !conflict && !migrating && !before.Scan.Compact && before.Scan.Generation == public.Generation {
		return before, nil
	}
	if !conflict && (!before.Invalidated || before.Scan.Compact) {
		// The new cache may have lost its generation history. A checked
		// wallet endpoint is stronger evidence than a counter mismatch.
		finalized := higherCompactHead(stable, public.FinalizedHead)

		if !migrating && !before.Invalidated && before.Scan.Generation == public.Generation && len(before.Scan.PendingBranch) == 0 &&
			(finalized == nil || stable != nil && finalized.Number == stable.Number) {
			return before, nil
		}
		if before.Scan.Generation != public.Generation {
			revision := before.Revision
			before, err = s.fullHistorySnapshot(ctx)
			if err == nil && before.Revision != revision {
				return before, errors.New("wallet changed during compact branch check")
			}
			if err != nil {
				return before, err
			}
		}
		if before.Scan.Generation != public.Generation || before.Invalidated || len(before.Scan.PendingBranch) > 0 {
			before.Scan.Inventory = nil
		}
		before.Scan.Generation = public.Generation
		before.Scan.VerifiedFinalizedHead = finalized
		before.Scan.IndexedHead = higherCompactHead(before.Scan.IndexedHead, public.IndexedHead)
		before.Scan.PendingBranch = nil
		before.Invalidated = false
		if err = s.commitPrivateBatch(ctx, public.Generation, before.Revision, before); err != nil {
			return before, err
		}
		return s.options.Store.ReadSnapshot(ctx, s.scope)
	}
	// A generation may advance when another wallet observes a fork first.
	// Rebuild only this account's reversible suffix, including archived assets
	// spent there. Preserve the signed operation identities for reconciliation.
	next, err := s.fullHistorySnapshot(ctx)
	if err != nil {
		return before, err
	}
	if next.Revision != before.Revision {
		return before, errors.New("wallet changed during compact reorg")
	}
	if err = rewindCompactWallet(&next, stable, public, s.protocol.Deployment().Protocol.FromBlock); err != nil {
		return before, err
	}
	// Spent/revoked can have changed on the discarded branch. Never publish
	// stale "unspent" flags, including when the normal scan skips refresh.
	if err = s.checkKnownState(ctx, &next, head); err != nil {
		return before, err
	}
	if err = restorePaymentReservations(&next); err != nil {
		return before, err
	}
	if err = s.commitPrivateBatch(ctx, public.Generation, before.Revision, next); err != nil {
		return before, err
	}
	return s.options.Store.ReadSnapshot(ctx, s.scope)
}

func rewindCompactWallet(v *WalletState, stable *protocolrpc.CanonicalBlock, public PublicHistoryState, start uint64) error {
	retained := func(b *protocolrpc.CanonicalBlock) bool {
		return retainedAt(stable, b)
	}
	v.PreparationSnapshot = nil
	v.CheckedThrough = nil
	v.Scan.Inventory = nil
	rewindSpends(v, stable)
	v.Invalidated = false
	v.Scan.Coverage = stableCoverage(v.Scan.Coverage, stable)
	v.Scan.Generation = public.Generation
	v.Scan.Compact = true
	v.Scan.ResetRevision = v.Revision + 1
	v.Scan.RewindRevision = v.Revision + 1
	v.Scan.VerifiedFinalizedHead = higherCompactHead(stable, public.FinalizedHead)
	v.Scan.PendingBranch = nil
	v.Scan.IndexedHead = public.IndexedHead
	v.Scan.ChainHead = public.KnownHead
	v.ObservedThrough = highestCoverage(v.Scan.Coverage)
	v.DiscoveryThrough = nil
	if len(v.Scan.Coverage) > 0 && v.Scan.Coverage[0].FromBlock == start {
		v.DiscoveryThrough = &v.Scan.Coverage[0].Block
	}
	if stable == nil {
		v.Scan.RecoveryBoundary = 0
	} else {
		v.Scan.RecoveryBoundary = min(v.Scan.RecoveryBoundary, stable.Number+1)
	}
	for k, n := range v.Notes {
		if !retained(n.Block) {
			delete(v.Notes, k)
		}
	}
	for k, c := range v.PostpaidCredit.Grants {
		if !retained(c.SourceBlock) {
			// Old snapshots have no immutable Credit origin. Rescan rather
			// than keep an unproven commitment or miss a surviving one.
			if c.SourceBlock == nil {
				v.Scan.Coverage = nil
				v.ObservedThrough = nil
				v.DiscoveryThrough = nil
			}
			delete(v.PostpaidCredit.Grants, k)
			continue
		}
		if !retained(c.GrantStatusBlock) {
			_ = c.SetGrantStatus(0, nil)
		}
		v.PostpaidCredit.Grants[k] = c
	}
	for key, u := range v.Scan.Unresolved {
		source := u.Transaction.block()
		if !retained(&source) {
			delete(v.Scan.Unresolved, key)
			continue
		}
		if !retained(&u.Anchor) {
			u.Anchor = *stable
			v.Scan.Unresolved[key] = u
		}
	}
	fenceCompactJournals(v, stable, true)
	// Keep older replay debt. Newly discovered transitions in the replacement
	// branch extend this same obligation in chronological order.
	v.Scan.CreditReplayRevision++
	if v.ObservedThrough == nil || v.Scan.CreditReplayFrom > v.ObservedThrough.Number {
		v.Scan.CreditReplayFrom = 0
		v.Scan.CreditReplayTarget = 0
		v.Scan.CreditReplayCursor = 0
	} else if v.Scan.CreditReplayTarget > v.ObservedThrough.Number {
		v.Scan.CreditReplayTarget = v.ObservedThrough.Number
		v.Scan.CreditReplayCursor = 0
	}
	return nil
}

// A broadcaster may have received a request even when the acknowledgement
// never reached the wallet. Revoke live handles and durably forbid a resend,
// including after reconciliation changes the status back to "uncertain".
func fenceCompactJournals(v *WalletState, stable *protocolrpc.CanonicalBlock, fork bool) {
	affected := func(status string, resolution *protocolrpc.CanonicalBlock) bool {
		if fork {
			return !retainedAt(stable, resolution)
		}
		// A legacy terminal result with no authenticated block cannot
		// establish safe release even during a same-branch reset.
		return resolution == nil && (status == "confirmed" || status == "failed" || status == "reverted" || status == "expired")
	}
	for key, op := range v.Operations {
		if op.TransactionHash != (common.Hash{}) {
			op.Externalized = true
		}
		if op.Externalized && affected(op.Status, op.ResolvedAt) {
			op.Status = "reorged"
			op.WorkerID = ""
			op.ResolvedAt = nil
			op.ReconcileOnly = true
			v.Operations[key] = op
		}
	}
	for key, op := range v.PostpaidCredit.Operations {
		if op.TransactionHash != (common.Hash{}) || op.BroadcasterRequest != nil || op.BroadcasterRequestID != "" || len(op.Calldata) != 0 && op.Status == "ready" {
			op.Externalized = true
		}
		if op.Externalized && affected(op.Status, op.ResolvedAt) {
			op.Status = "reorged"
			op.WorkerID = ""
			op.ResolvedAt = nil
			op.ReconcileOnly = true
			v.PostpaidCredit.Operations[key] = op
		}
	}
}

// A cache replaced at another height need not have any endpoints in common
// with the wallet. Never replay an unknown acknowledgement on generation
// equality alone. This check is read-only and does not advance discovery.
func (s *WalletSession) checkSubmissionBranch(ctx context.Context, v WalletState, prepared *protocolrpc.CanonicalBlock) error {
	points, err := s.compactBranchPoints(ctx, &v)
	if err != nil {
		return err
	}
	if prepared != nil && prepared.Hash != (common.Hash{}) {
		points = append(points, prepared)
	}
	// The native reader can still be on the previous branch while a fresh
	// cache has already seen a contradictory child of the original anchor.
	if s.publicHistory != nil {
		public, err := s.publicHistory.Snapshot(ctx)
		if err != nil {
			return err
		}
		if !s.publicHistory.acceptsScan(v.Scan, public) || !compactLinksAgree(append(points, compactPublicPoints(public)...)...) {
			return ErrPublicHistoryReorg
		}
	}
	conflict, err := compactConflict(ctx, s.options.Provider, v.Scan.VerifiedFinalizedHead, points...)
	if err != nil {
		return err
	}
	if conflict {
		return ErrPublicHistoryReorg
	}
	return nil
}
