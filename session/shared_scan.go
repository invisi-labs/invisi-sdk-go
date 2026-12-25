package session

import (
	"context"
	"errors"
	"github.com/ethereum/go-ethereum/common"
	"github.com/invisi-labs/invisi-sdk-go/credit"
	"github.com/invisi-labs/invisi-sdk-go/internal/storewatch"
	"github.com/invisi-labs/invisi-sdk-go/primitives"
	protocolrpc "github.com/invisi-labs/invisi-sdk-go/rpc"
	"github.com/invisi-labs/invisi-sdk-go/rpc/chain"
	"github.com/invisi-labs/invisi-sdk-go/sdk"
	creditsession "github.com/invisi-labs/invisi-sdk-go/session/credit"
	"github.com/invisi-labs/invisi-sdk-go/wallet"
	"math/big"
	"sync"
)

type PrivateScanState struct {
	Spends    *SpendIndex       `json:",omitempty"`
	Inventory *CompactInventory `json:",omitempty"`
	// This wallet may lag another wallet sharing the public history cache.
	// Never apply another account's newer checkpoint to our unverified branch.
	VerifiedFinalizedHead *protocolrpc.CanonicalBlock `json:",omitempty"`
	RewindRevision        uint64                      `json:",omitempty"`
	// Offline discovery can merge intervals without proving they share a branch.
	PendingBranch []protocolrpc.CanonicalBlock `json:",omitempty"`

	// Compact prevents a later receipt-backed session from silently
	// inheriting public-index discovery under the same account key.
	Compact                                                      bool   `json:",omitempty"`
	ResetRevision                                                uint64 `json:",omitempty"`
	Generation                                                   uint64
	Coverage                                                     []CoverageRange
	RecoveryBoundary                                             uint64
	ChainHead, IndexedHead                                       *protocolrpc.CanonicalBlock
	CreditReplayTarget, CreditReplayCursor, CreditReplayRevision uint64
	// CreditReplayFrom is the oldest newly discovered owned state or relevant transition.
	// Zero preserves the conservative deployment-wide obligation of older snapshots.
	CreditReplayFrom uint64
	Unresolved       map[string]UnresolvedDelivery
}

// A successful receipt audit may replace compact discovery, but the wallet
// still owns its old finality checkpoint and the original submission branch.
func (scan PrivateScanState) hasCompactHistory() bool {
	return scan.Compact || scan.RewindRevision != 0 || scan.VerifiedFinalizedHead != nil || len(scan.PendingBranch) != 0
}

type UnresolvedDelivery struct {
	Method      wallet.Method
	Params      wallet.DecryptParams
	Transaction PublicTransaction
	Anchor      protocolrpc.CanonicalBlock
}

var sharedHistories = struct {
	sync.Mutex
	values map[*sdk.Invisi]map[*chain.Protocol]*PublicHistory
}{values: map[*sdk.Invisi]map[*chain.Protocol]*PublicHistory{}}

func sharedPublicHistory(i *sdk.Invisi, p *chain.Protocol) (*PublicHistory, error) {
	sharedHistories.Lock()
	defer sharedHistories.Unlock()
	if h := sharedHistories.values[i][p]; h != nil {
		return h, nil
	}
	o := i.GetInfrastructure()
	h, e := NewPublicHistory(PublicHistoryOptions{Protocol: p, Provider: o.Provider, ProtocolRPC: o.ProtocolRPC})
	if e != nil {
		return nil, e
	}
	if sharedHistories.values[i] == nil {
		sharedHistories.values[i] = map[*chain.Protocol]*PublicHistory{}
	}
	sharedHistories.values[i][p] = h
	return h, nil
}

type HistoryProgress struct {
	Phase, Direction string
	Range            BlockRange
	Target           protocolrpc.CanonicalBlock
}
type ScanOptions struct {
	// InventoryOnly enables incremental compact checks without preloading
	// offline signing material. It does not relax payment preparation.
	InventoryOnly                    bool
	FromBlock, ToBlock               *uint64
	PageSize                         uint64
	Offline, Reset, SkipStateRefresh bool
	OnProgress                       func(HistoryProgress)
}

func (s *WalletSession) historyHead(ctx context.Context) (*protocolrpc.CanonicalBlock, error) {
	h, e := s.options.Provider.HeaderByNumber(ctx, nil)
	if e != nil {
		return nil, e
	}
	if h == nil || h.Number == nil || !h.Number.IsUint64() {
		return nil, errors.New("invalid chain head")
	}
	return &protocolrpc.CanonicalBlock{Number: h.Number.Uint64(), Hash: h.Hash(), ParentHash: h.ParentHash, Timestamp: h.Time}, nil
}

func (s *WalletSession) historyTarget(ctx context.Context, o ScanOptions) (scanLimit, *protocolrpc.CanonicalBlock, error) {
	compact := s.publicHistory.options.Mode == CompactHistory
	var head *protocolrpc.CanonicalBlock
	var e error
	var indexedHead *protocolrpc.CanonicalBlock
	if compact {
		head, e = s.historyHead(ctx)
		if e != nil {
			return scanLimit{}, nil, e
		}
		if o.ToBlock != nil && *o.ToBlock > 1<<53-1 {
			return scanLimit{}, nil, errors.New("invalid compact history target")
		}
		indexed, finalized, err := s.rpc.GetEventsHeads(ctx, s.protocol.Context(), head.Number)
		if err != nil {
			return scanLimit{}, nil, err
		}
		if indexed == nil {
			return scanLimit{}, nil, errors.New("Protocol RPC has not indexed deployment")
		}
		if head.Number == indexed.Number && *head != *indexed {
			return scanLimit{}, nil, errors.New("chain observation conflicts with history target")
		}
		if err = s.publicHistory.observeCompactHeads(ctx, head, indexed, finalized); err != nil {
			return scanLimit{}, nil, err
		}
		// Caller-imposed historical bounds never replace the global target.
		target := *indexed
		if o.ToBlock != nil && *o.ToBlock < indexed.Number {
			h, err := s.options.Provider.HeaderByNumber(ctx, new(big.Int).SetUint64(*o.ToBlock))
			if err != nil {
				return scanLimit{}, nil, err
			}
			if h == nil || h.Number == nil || !h.Number.IsUint64() || h.Number.Uint64() != *o.ToBlock {
				return scanLimit{}, nil, errors.New("invalid compact target")
			}
			target = protocolrpc.CanonicalBlock{Number: *o.ToBlock, Hash: h.Hash(), ParentHash: h.ParentHash, Timestamp: h.Time}
		}
		return scanLimit{CanonicalBlock: target}, head, nil
	}
	indexedHead, e = s.rpc.GetIndexedHead(ctx, s.protocol.Context())
	if e != nil {
		return scanLimit{}, nil, e
	}
	if indexedHead == nil {
		return scanLimit{}, nil, errors.New("Protocol RPC has not indexed deployment")
	}
	target := *indexedHead
	if o.ToBlock != nil {
		if *o.ToBlock > target.Number {
			return scanLimit{}, nil, errors.New("requested range exceeds indexed head")
		}
		h, e := s.options.Provider.HeaderByNumber(ctx, new(big.Int).SetUint64(*o.ToBlock))
		if e != nil {
			return scanLimit{}, nil, e
		}
		if h == nil || h.Number == nil || !h.Number.IsUint64() || h.Number.Uint64() != *o.ToBlock {
			return scanLimit{}, nil, errors.New("invalid indexed target")
		}
		target = protocolrpc.CanonicalBlock{Number: h.Number.Uint64(), Hash: h.Hash(), ParentHash: h.ParentHash, Timestamp: h.Time}
	}
	_, trusted := s.options.Provider.(*protocolrpc.TrustedProvider)
	if o.ToBlock == nil || !trusted {
		if e = s.canonical(ctx, target); e != nil {
			return scanLimit{}, nil, e
		}
	}
	head, e = s.historyHead(ctx)
	if e != nil {
		return scanLimit{}, nil, e
	}
	if head.Number < target.Number {
		return scanLimit{}, nil, errors.New("chain observation conflicts with history target")
	}
	e = updatePublicHistory(ctx, s.publicHistory.options.Store, s.publicHistory.key, func(v *PublicHistoryState) error {
		if v.KnownHead == nil || v.KnownHead.Number <= head.Number {
			b := *head
			v.KnownHead = &b
		}
		if v.IndexedHead == nil || v.IndexedHead.Number <= target.Number {
			b := target
			v.IndexedHead = &b
		}
		return nil
	})
	if e != nil {
		return scanLimit{}, nil, e
	}
	return scanLimit{CanonicalBlock: target}, head, nil
}
func scanSize(o ScanOptions) (uint64, error) {
	n := o.PageSize
	if n == 0 {
		n = 100
	}
	if n > 256 {
		return 0, errors.New("pageSize must be 1..256")
	}
	return n, nil
}
func (s *WalletSession) pendingCompactRange(o ScanOptions, from, target uint64) bool {
	return s.publicHistory.options.Mode == CompactHistory && !o.Offline && from > target &&
		from >= s.protocol.Deployment().Protocol.FromBlock && from <= 1<<53-1 && (o.ToBlock == nil || from <= *o.ToBlock)
}

func (s *WalletSession) SynchronizeHistory(ctx context.Context, o ScanOptions) error {
	size, e := scanSize(o)
	if e != nil {
		return e
	}
	limit, _, e := s.historyTarget(ctx, o)
	target := limit.CanonicalBlock
	if e != nil {
		return e
	}
	v, e := s.publicHistory.Snapshot(ctx)
	if e != nil {
		return e
	}
	from := s.protocol.Deployment().Protocol.FromBlock
	if o.FromBlock != nil {
		from = *o.FromBlock
	}
	if s.pendingCompactRange(o, from, target.Number) {
		return nil
	}
	if from < s.protocol.Deployment().Protocol.FromBlock || from > target.Number {
		return errors.New("invalid history scan range")
	}
	limit.generation = v.Generation
	span := s.publicHistory.fetchSpan(size)
	for q, direction := range historyWindows(v.Coverage, nil, from, target.Number, span, s.publicHistory.options.Mode, o.FromBlock != nil) {
		if o.OnProgress != nil {
			o.OnProgress(HistoryProgress{"processing", direction, q, target})
		}
		e = s.publicHistory.walkScanWindow(ctx, q, false, direction, size, limit, nil, func(page PublicPage) error {
			if o.OnProgress != nil {
				o.OnProgress(HistoryProgress{"committed", direction, page.Range, target})
			}
			return nil
		})
		if e != nil {
			return e
		}
	}
	return nil
}
func (s *WalletSession) ScanHistory(ctx context.Context, d wallet.DeliveryDecryptor, o ScanOptions) (RefreshResult, error) {
	ticket := s.beginShieldCapture()
	select {
	case s.refreshGate <- struct{}{}:
		defer func() { <-s.refreshGate }()
	case <-ctx.Done():
		return RefreshResult{}, ctx.Err()
	}
	return s.scanHistory(ctx, d, o, ticket, nil)
}

type stagedPublicPage struct {
	Page       *PublicPage
	Window     BlockRange
	Direction  string
	Generation uint64
}

type scanLimit struct {
	protocolrpc.CanonicalBlock

	generation uint64
}

func (h *PublicHistory) walkScanWindow(ctx context.Context, q BlockRange, offline bool, direction string, size uint64, limit scanLimit, staged *stagedPublicPage, apply func(PublicPage) error) error {
	remaining := true
	if staged != nil && staged.Generation == limit.generation && staged.Window == q && staged.Direction == direction {
		p := staged.Page
		remaining = false
		if p != nil {
			if err := apply(*p); err != nil {
				return err
			}
			if direction == "forward" {
				remaining = p.Range.ToBlock < q.ToBlock
				q.FromBlock = p.Range.ToBlock + 1
			} else if p.Range.FromBlock > q.FromBlock {
				remaining = true
				q.ToBlock = p.Range.FromBlock - 1
			}
		}
	}
	if remaining {
		if err := h.walkPages(ctx, q, offline, direction, size, apply); err != nil {
			return err
		}
	}
	return nil
}

func (s *WalletSession) scanHistory(ctx context.Context, d wallet.DeliveryDecryptor, o ScanOptions, ticket *shieldPreparationAnchor, staged *stagedPublicPage) (RefreshResult, error) {
	ctx = withScanStateCache(ctx)
	var result RefreshResult
	inventory := o.InventoryOnly && s.publicHistory.options.Mode == CompactHistory && !o.Offline && !o.SkipStateRefresh
	if d == nil {
		return result, errors.New("App delivery decryptor required")
	}
	size, e := scanSize(o)
	if e != nil {
		return result, e
	}
	state, e := s.options.Store.ReadSnapshot(ctx, s.scope)
	if e != nil {
		return result, e
	}
	public, e := s.publicHistory.Snapshot(ctx)
	if e != nil {
		return result, e
	}
	var limit scanLimit
	target := protocolrpc.CanonicalBlock{}
	var head *protocolrpc.CanonicalBlock
	if o.Offline {
		if tip := highestCoverage(public.Coverage); s.publicHistory.options.Mode == CompactHistory && tip != nil && o.ToBlock == nil {
			target = *tip
		} else if public.IndexedHead != nil {
			target = *public.IndexedHead
		} else if state.Scan.IndexedHead != nil {
			target = *state.Scan.IndexedHead
		} else {
			for _, r := range public.Coverage {
				if r.Block.Number > target.Number {
					target = r.Block
				}
			}
		}
		if o.ToBlock != nil && target.Number != *o.ToBlock {
			if *o.ToBlock > target.Number {
				return result, errors.New("offline target unavailable")
			}
			page, err := s.publicHistory.Page(ctx, BlockRange{FromBlock: *o.ToBlock, ToBlock: *o.ToBlock}, true)
			if err != nil {
				return result, err
			}
			if page.Block.Number != *o.ToBlock {
				return result, errors.New("offline canonical block unavailable")
			}
			target = page.Block
		}
	} else {
		limit, head, e = s.historyTarget(ctx, o)
		target = limit.CanonicalBlock
		if e != nil {
			return result, e
		}
		if s.publicHistory.options.Mode == CompactHistory {
			public, e = s.publicHistory.Snapshot(ctx)
			if e != nil {
				return result, e
			}
			if !o.Reset {
				state, e = s.reconcileCompactBranch(ctx, state, public, *head)
				if e != nil {
					return result, e
				}
			}
		} else if e = s.publicHistory.checkCanonical(ctx, public); e != nil {
			_ = s.invalidate(ctx)
			if !o.Reset || !errors.Is(e, ErrPublicHistoryReorg) {
				return result, e
			}
			state, e = s.options.Store.ReadSnapshot(ctx, s.scope)
			if e != nil {
				return result, e
			}
			public, e = s.publicHistory.Snapshot(ctx)
			if e != nil {
				return result, e
			}
		}
	}
	from := s.protocol.Deployment().Protocol.FromBlock
	if o.FromBlock != nil {
		from = *o.FromBlock
	}
	pending := s.pendingCompactRange(o, from, target.Number)
	if pending && o.Reset {
		return result, ErrCompactHistoryPending
	}
	if from < s.protocol.Deployment().Protocol.FromBlock || from > target.Number && !pending {
		return result, errors.New("invalid history scan range")
	}
	if !o.Reset && !o.Offline && s.publicHistory.options.Mode != CompactHistory && state.Scan.hasCompactHistory() {
		if e = s.checkSubmissionBranch(ctx, state, nil); e != nil {
			if errors.Is(e, ErrPublicHistoryReorg) {
				_ = s.invalidate(ctx)
			}
			return result, e
		}
		if !state.Scan.Compact && len(state.Scan.PendingBranch) != 0 {
			state.Invalidated = false
			state.Scan.PendingBranch = nil
			if e = s.commitPrivateBatch(ctx, public.Generation, state.Revision, state); e != nil {
				return result, e
			}
			state, e = s.options.Store.ReadSnapshot(ctx, s.scope)
			if e != nil {
				return result, e
			}
		}
	}
	if !o.Reset && !o.Offline && s.publicHistory.options.Mode != CompactHistory && !state.Scan.hasCompactHistory() {
		for _, saved := range []*protocolrpc.CanonicalBlock{state.ObservedThrough, state.CheckedThrough, state.DiscoveryThrough} {
			if saved != nil {
				if e = s.canonical(ctx, *saved); e != nil {
					_ = s.invalidate(ctx)
					return result, e
				}
			}
		}
	}
	if !s.publicHistory.acceptsScan(state.Scan, public) || state.Invalidated && !(o.Offline && len(state.Scan.PendingBranch) > 0) {
		if !o.Reset {
			_ = s.invalidate(ctx)
			return result, errors.New("wallet requires reset scan")
		}
	}
	resetPending := o.Reset
	if o.Reset {
		if from != s.protocol.Deployment().Protocol.FromBlock {
			return result, errors.New("reset must start at deployment")
		}
		if store, ok := s.recordStore(); ok && s.publicHistory.options.Mode != CompactHistory && !state.Scan.hasCompactHistory() {
			if restorer, ok := store.(JournalRestorer); ok {
				finishWrite := storewatch.WriteAdapter(store, s.scope.Key())
				e = restorer.RestoreExternalizedOperations(ctx, s.scope)
				finishWrite()
				if e != nil {
					return result, e
				}
				state, e = s.options.Store.ReadSnapshot(ctx, s.scope)
				if e != nil {
					return result, e
				}
			}
		}
		for _, saved := range []*protocolrpc.CanonicalBlock{state.ObservedThrough, state.CheckedThrough, state.DiscoveryThrough} {
			if saved != nil && !o.Offline && s.publicHistory.options.Mode != CompactHistory && !state.Scan.hasCompactHistory() {
				if err := s.canonical(ctx, *saved); err != nil {
					if err = s.invalidate(ctx); err != nil {
						return result, err
					}
					state, e = s.options.Store.ReadSnapshot(ctx, s.scope)
					if e != nil {
						return result, e
					}
					break
				}
			}
		}
		// Reset is a scan plan until the first verified page commits.
		// A pending or rejected response must leave private inventory intact.
		state.Scan.Coverage = nil
	}
	resetRevision := state.Scan.ResetRevision
	limit.generation = public.Generation
	span := s.publicHistory.fetchSpan(size)
	windows := historyWindows(state.Scan.Coverage, public.Pages, from, target.Number, span, s.publicHistory.options.Mode, false)
	if inventory {
		windows = joinRecoveryWindows(windows, span)
	}
	for q, direction := range windows {
		if e = ctx.Err(); e != nil {
			return result, e
		}
		if o.OnProgress != nil {
			o.OnProgress(HistoryProgress{"processing", direction, q, target})
		}
		apply := func(page PublicPage) error {
			q := page.Range
			var addedNotes, addedCredits int
			before, e := s.options.Store.ReadSnapshot(ctx, s.scope)
			if e != nil {
				return e
			}
			// Another session can reset, invalidate or switch discovery mode
			// while this session is downloading the next public page.
			if !resetPending && (before.Invalidated && !(o.Offline && len(before.Scan.PendingBranch) > 0) || before.Scan.ResetRevision != resetRevision || !s.publicHistory.acceptsScan(before.Scan, public)) {
				return errors.New("wallet scan changed during discovery")
			}
			next, e := CloneState(before)
			if e != nil {
				return e
			}
			if resetPending {
				if before.Revision != state.Revision {
					return errors.New("wallet changed during reset scan")
				}
				next.Notes = map[common.Hash]StoredNote{}
				next.PostpaidCredit.Grants = map[string]creditsession.StoredState{}
				next.Scan = PrivateScanState{Generation: public.Generation, ResetRevision: before.Revision + 1}
				if s.publicHistory.options.Mode == CompactHistory || before.Scan.hasCompactHistory() {
					if e = s.prepareCompactReset(ctx, before, &next, public, o.Offline); e != nil {
						return e
					}
				}
				next.PreparationSnapshot = nil
				next.DiscoveryThrough = nil
				next.ObservedThrough = nil
				next.CheckedThrough = nil
			}
			if next.Scan.Unresolved == nil {
				next.Scan.Unresolved = map[string]UnresolvedDelivery{}
			}
			replayThrough := target.Number
			if s.publicHistory.options.Mode == CompactHistory {
				// Never schedule replay through a speculative tail. Include
				// newer descendants already scanned during backward recovery.
				replayThrough = compactReplayThrough(&next.Scan, page.Block.Number)
				if next.Scan.CreditReplayTarget != 0 && replayThrough > next.Scan.CreditReplayTarget {
					next.Scan.CreditReplayTarget = replayThrough
					next.Scan.CreditReplayRevision++
				}
			}
			if inventory && direction == "backward" {
				page.Transactions = unscannedTransactions(page.Transactions, next.Scan.Coverage)
			}
			groups := [][]PublicTransaction{page.Transactions}
			if o.Offline && s.publicHistory.options.Mode == CompactHistory {
				groups = compactGroups(page.Transactions, size)
			}
			proofs := s.pageProofs()
			for _, txs := range groups {
				if err := ctx.Err(); err != nil {
					return err
				}
				resolver, e := s.pageResolver(ctx, d, PublicPage{Transactions: txs})
				if e != nil {
					return e
				}
				for _, tx := range txs {
					if len(tx.Batch.Outputs)+len(tx.Batch.CreditStates) == 0 {
						continue
					}
					wrapped := func(m wallet.Method, p wallet.DecryptParams) (any, error) {
						v, e := resolver(m, p)
						if e == nil && o.Offline && !tx.PositionValidated {
							return nil, ErrOnlineMembershipRequired
						}
						if errors.Is(e, wallet.ErrAuthenticationFailed) {
							next.Scan.Unresolved[walletFingerprint(m, p)] = UnresolvedDelivery{m, p, tx, page.Block}
							return nil, wallet.ErrNotRecipient
						}
						return v, e
					}
					ns, cs, _, e := s.readPageTransaction(ctx, tx, page.Block, head, proofs, wrapped)
					if e != nil {
						return e
					}
					for _, n := range ns {
						old, ok := next.Notes[n.Commitment]
						if !ok {
							addedNotes++
						}
						n.ReservedBy = old.ReservedBy
						next.Notes[n.Commitment] = n
					}
					for _, c := range cs {
						k := creditsession.GrantKey(c.Commitment, c.Role)
						old, ok := next.PostpaidCredit.Grants[k]
						if !ok {
							addedCredits++
							scheduleCreditReplay(&next.Scan, tx.block().Number, replayThrough)
						}
						c.ReservedBy = old.ReservedBy
						c = c.MergeGrantStatusFrom(next.PostpaidCredit.Grants)
						c.Consumed = c.Consumed || old.Consumed
						next.PostpaidCredit.Grants[k] = c
					}
				}
			}
			if err := proofs.verify(ctx, s, page.Block, head); err != nil {
				return err
			}
			if o.Offline && !resetPending && (s.publicHistory.options.Mode == CompactHistory || before.Scan.hasCompactHistory()) {
				points, err := s.compactBranchPoints(ctx, &next)
				if err != nil {
					return err
				}
				keepUnverifiedEndpoints(&next.Scan, points, public, page.Block)
			}
			hadCoverage := len(next.Scan.Coverage) > 0
			next.Scan.Coverage, e = MergeCoverage(next.Scan.Coverage, CoverageRange{q.FromBlock, page.Block})
			if e != nil {
				return e
			}
			next.Scan.Generation = public.Generation
			next.Scan.Compact = s.publicHistory.options.Mode == CompactHistory
			if next.Scan.Compact {
				if !before.Scan.Compact {
					next.Scan.IndexedHead = nil
				}
				next.Scan.IndexedHead = higherCompactHead(next.Scan.IndexedHead, public.IndexedHead)
				if !o.Offline && public.FinalizedHead != nil {
					next.Scan.VerifiedFinalizedHead = higherCompactHead(next.Scan.VerifiedFinalizedHead, public.FinalizedHead)
				}
			} else {
				next.Scan.IndexedHead = &target
			}
			if head != nil {
				next.Scan.ChainHead = head
			}
			if next.Scan.RecoveryBoundary == 0 && !(next.Scan.Compact && hadCoverage && s.protocol.Deployment().Protocol.FromBlock == 0) {
				next.Scan.RecoveryBoundary = q.FromBlock
			}
			// A transition without ciphertext matters only for our own parent.
			if creditReplayRelevant(next, page) {
				scheduleCreditReplay(&next.Scan, q.FromBlock, replayThrough)
			}
			next.ObservedThrough = &target
			if s.publicHistory.options.Mode == CompactHistory {
				next.ObservedThrough = &page.Block
				for _, r := range next.Scan.Coverage {
					if r.Block.Number > next.ObservedThrough.Number {
						b := r.Block
						next.ObservedThrough = &b
					}
				}
			}
			next.DiscoveryThrough = nil
			if full := FullyScannedHeight(next.Scan.Coverage, s.protocol.Deployment().Protocol.FromBlock); full != nil {
				for _, r := range next.Scan.Coverage {
					if r.Block.Number == *full {
						b := r.Block
						next.DiscoveryThrough = &b
					}
				}
			}
			next.Invalidated = len(next.Scan.PendingBranch) > 0
			if inventory {
				if e = s.checkCompactInventory(ctx, before, &next, page, *head); e != nil {
					return e
				}
			} else {
				next.Scan.Inventory = nil
				if !o.Offline && !o.SkipStateRefresh {
					if e = s.checkKnownState(ctx, &next, *head); e != nil {
						return e
					}
				}
			}
			if !o.Offline && !o.SkipStateRefresh {
				if _, e = s.indexSpends(ctx, &next, page, true); e != nil {
					return e
				}
			}
			if e = restorePaymentReservations(&next); e != nil {
				return e
			}
			if !o.Offline {
				if next.Scan.Compact && page.Block != target && !(inventory && page.Block == *head) {
					if e = s.canonical(ctx, page.Block); e != nil {
						return e
					}
				}
				if !inventory || target != *head {
					if e = s.canonical(ctx, target); e != nil {
						if !next.Scan.Compact {
							_ = s.invalidate(ctx)
						}
						return e
					}
				}
			}
			e = s.commitPrivateBatch(ctx, public.Generation, before.Revision, next)
			if e != nil {
				return e
			}
			resetRevision = next.Scan.ResetRevision
			resetPending = false
			if !next.Scan.Compact || result.Block == nil || result.Block.Number < page.Block.Number {
				result.Block = &page.Block
			}
			result.AddedNotes += addedNotes
			result.AddedCredits += addedCredits
			if o.OnProgress != nil {
				o.OnProgress(HistoryProgress{"committed", direction, q, target})
			}
			return nil
		}
		e = s.publicHistory.walkScanWindow(ctx, q, o.Offline, direction, size, limit, staged, apply)
		staged = nil
		if e != nil {
			return result, e
		}
	}
	if resetPending {
		return result, ErrCompactHistoryPending
	}
	// Even a successful empty response may advance the independently
	// verified target. It proves no new coverage. Delay the write until
	// after page processing, so a rejected first page changes no inventory.
	if !o.Offline && result.Block == nil && s.publicHistory.options.Mode == CompactHistory &&
		public.IndexedHead != nil && (state.Scan.IndexedHead == nil || state.Scan.IndexedHead.Number < public.IndexedHead.Number) {
		state.Scan.IndexedHead = public.IndexedHead
		state.Scan.Compact = true
		if e = s.commitPrivateBatch(ctx, public.Generation, state.Revision, state); e != nil {
			return result, e
		}
	}
	if pending {
		// A future range is an empty poll. Persist its verified target above
		// without issuing unrelated replay or inventory requests.
		return result, nil
	}
	if !o.Offline {
		if e = s.replayCredits(ctx, target, size, o, &result); e != nil {
			return result, e
		}
		if !o.SkipStateRefresh {
			if inventory {
				current, err := s.options.Store.ReadSnapshot(ctx, s.scope)
				if err != nil {
					return result, err
				}
				// Pending operations still require the original read-only reconciliation.
				// A poll without a new page cannot extend coverage by itself.
				if current.Scan.Inventory != nil && current.CheckedThrough != nil && *current.CheckedThrough == *head && inventoryQuiet(current) {
					return result, nil
				}
			}
			if e = s.refreshState(ctx, StateRefreshOptions{InventoryOnly: inventory}, ticket); e != nil {
				return result, e
			}
		}
	}
	return result, nil
}
func (s *WalletSession) deliveryResolver(ctx context.Context, d wallet.DeliveryDecryptor) walletResolver {
	return func(m wallet.Method, p wallet.DecryptParams) (any, error) {
		c, e := p.Context.ProtocolContext.Core()
		if e != nil {
			return nil, e
		}
		token, e := wallet.Element(p.Context.TokenAddress)
		if e != nil {
			return nil, e
		}
		commitment, e := wallet.Element(common.HexToHash(p.Context.OutputCommitment).Big().String())
		if e != nil {
			return nil, e
		}
		envelope, e := wallet.Bytes(p.Envelope, -1)
		if e != nil {
			return nil, e
		}
		if m == wallet.DecryptNote {
			return s.wallet.DecryptNote(ctx, d, envelope, primitives.NoteDecryptionContext{NoteEncryptionContext: primitives.NoteEncryptionContext{ProtocolContext: c, OutputCommitment: commitment}, TokenAddress: token, OwnerAddress: primitives.BigIntToElement(s.wallet.OwnerAddress().Big()), Clue: decodeClue(p.Context.Clue)})
		}
		role := credit.Owner
		if p.Context.Role == "spender" {
			role = credit.Spender
		}
		return s.wallet.DecryptCreditState(ctx, d, envelope, credit.DeliveryContext{ProtocolContext: c, TokenAddress: token, Commitment: commitment, RecipientIdentity: primitives.BigIntToElement(s.wallet.OwnerAddress().Big()), Clue: decodeClue(p.Context.Clue)}, role)
	}
}

func (s *WalletSession) stageSharedRefresh(ctx context.Context, o RefreshOptions, ticket *shieldPreparationAnchor) (*PendingWalletRefresh, error) {
	options := ScanOptions{FromBlock: refreshLowerBound(o.FromBlock), ToBlock: o.ToBlock, PageSize: o.PageSize, Reset: o.Reset}
	size, e := scanSize(options)
	if e != nil {
		return nil, e
	}
	limit, _, e := s.historyTarget(ctx, options)
	target := limit.CanonicalBlock
	if e != nil {
		return nil, e
	}
	base, e := s.options.Store.ReadSnapshot(ctx, s.scope)
	if e != nil {
		return nil, e
	}
	coverage := base.Scan.Coverage
	if o.Reset {
		coverage = nil
	}
	from := s.protocol.Deployment().Protocol.FromBlock
	if options.FromBlock != nil {
		from = *options.FromBlock
	}
	pending := s.pendingCompactRange(options, from, target.Number)
	if from < s.protocol.Deployment().Protocol.FromBlock || (from > target.Number && !pending) {
		return nil, errors.New("invalid refresh range")
	}
	public, e := s.publicHistory.Snapshot(ctx)
	if e != nil {
		return nil, e
	}
	window, direction, haveWindow := firstHistoryWindow(coverage, public.Pages, from, target.Number, s.publicHistory.fetchSpan(size), s.publicHistory.options.Mode)
	var staged *stagedPublicPage
	if haveWindow {
		generation := public.Generation
		var first *PublicPage
		stage := func() error {
			stop := errors.New("first public batch staged")
			err := s.publicHistory.walkPages(ctx, window, false, direction, size, func(p PublicPage) error {
				first = &p
				return stop
			})
			if errors.Is(err, stop) {
				return nil
			}
			return err
		}
		if e = stage(); e != nil {
			if o.Reset && errors.Is(e, ErrPublicHistoryReorg) {
				snapshot, err := s.publicHistory.Snapshot(ctx)
				if err != nil {
					return nil, err
				}
				generation = snapshot.Generation
				e = stage()
			}
			if e != nil {
				return nil, e
			}
		}
		public, e = s.publicHistory.Snapshot(ctx)
		if e != nil {
			return nil, e
		}
		if public.Generation != generation {
			return nil, errors.New("public history generation changed during staging")
		}
		staged = &stagedPublicPage{Page: first, Generation: generation, Window: window, Direction: direction}
	}
	height := target.Number
	if !pending {
		o.ToBlock = &height
	}
	return &PendingWalletRefresh{Block: &target, session: s, base: base, options: o, staged: staged, shieldCapture: ticket}, nil
}

func refreshLowerBound(n uint64) *uint64 {
	if n == 0 {
		return nil
	}
	return &n
}
