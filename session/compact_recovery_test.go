package session

import (
	"context"
	"errors"
	"math/big"
	"reflect"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/invisi-labs/invisi-sdk-go/credit"
	"github.com/invisi-labs/invisi-sdk-go/internal/transaction"
	protocolrpc "github.com/invisi-labs/invisi-sdk-go/rpc"
	creditsession "github.com/invisi-labs/invisi-sdk-go/session/credit"
	"github.com/invisi-labs/invisi-sdk-go/wallet"
)

type compactCreditReceipt struct {
	tx      common.Hash
	block   protocolrpc.CanonicalBlock
	success bool
}

func (r compactCreditReceipt) Reconcile(_ context.Context, _ credit.Intent, data []byte, hash common.Hash) (*creditsession.Outcome, error) {
	if hash != r.tx {
		return nil, nil
	}
	return &creditsession.Outcome{TransactionHash: hash, Calldata: data, BlockHash: r.block.Hash, BlockNumber: r.block.Number, Success: r.success}, nil
}

func seedCompactCreditClaims(t *testing.T, s *WalletSession, ids ...string) {
	t.Helper()
	ctx := t.Context()
	s.options.Store = NewMemoryWalletStore(MemoryWalletStoreOptions{RecentRecords: 0})
	stable := compactCheckpoint(s, 7)
	grant := syncGrantState()
	c, err := grant.Commitment()
	if err != nil {
		t.Fatal(err)
	}
	nf, err := grant.Nullifier()
	if err != nil {
		t.Fatal(err)
	}
	hash := common.Hash(c.Bytes())
	err = s.options.Store.Update(ctx, s.scope, func(v *WalletState) error {
		v.Scan = PrivateScanState{Compact: true, VerifiedFinalizedHead: &stable, Coverage: []CoverageRange{{1, stable}}, IndexedHead: &stable}
		v.DiscoveryThrough = &stable
		v.CheckedThrough = &stable
		v.ObservedThrough = &stable
		for _, role := range []credit.Role{credit.Owner, credit.Spender} {
			k := creditsession.GrantKey(hash, role)
			v.PostpaidCredit.Grants[k] = creditsession.StoredState{Delivery: credit.DeliveryState{State: grant}, Role: role, Commitment: hash, Nullifier: common.Hash(nf.Bytes()), SourceBlock: &stable, GrantStatus: 1, GrantStatusBlock: &stable, ReservedBy: ids[0]}
		}
		for _, id := range ids {
			v.PostpaidCredit.Operations[id] = creditsession.Journal{ID: id, Status: "uncertain", Externalized: true, ReconcileOnly: len(ids) > 1, TransactionHash: common.Hash{id[0]}, Calldata: []byte{id[0]}, Intent: credit.Intent{Inputs: []credit.LocatedState{{State: grant}}}}
		}
		return restorePaymentReservations(v)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestCompactConfirmedCreditConsumesBothRolesForEitherReservationOwner(t *testing.T) {
	for _, id := range []string{"a", "z"} {
		t.Run("confirmed-"+id, func(t *testing.T) {
			ctx := t.Context()
			s, _ := compactTipFixture(t, nil)
			seedCompactCreditClaims(t, s, "a", "z")
			c, err := s.Credit()
			if err != nil {
				t.Fatal(err)
			}
			loser := "a"
			if id == "a" {
				loser = "z"
			}
			if err = c.ReconcilePending(ctx, compactCreditReceipt{common.Hash{id[0]}, compactCheckpoint(s, 8), true}); err != nil {
				t.Fatal(err)
			}
			mid, err := s.fullHistorySnapshot(ctx)
			if err != nil || len(mid.PostpaidCredit.Grants) != 2 {
				t.Fatal("missing grants after confirmation", err)
			}
			for _, g := range mid.PostpaidCredit.Grants {
				if !g.Consumed || g.ReservedBy != loser {
					t.Fatalf("role %v after confirmation consumed=%t reservedBy=%q", g.Role, g.Consumed, g.ReservedBy)
				}
			}
			if err = c.ReconcilePending(ctx, compactCreditReceipt{common.Hash{loser[0]}, compactCheckpoint(s, 9), false}); err != nil {
				t.Fatal(err)
			}
			v, err := s.fullHistorySnapshot(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(v.PostpaidCredit.Grants) != 2 || v.PostpaidCredit.Operations[id].Status != "confirmed" || v.PostpaidCredit.Operations[loser].Status != "reverted" {
				t.Fatal("expected one confirmed and one reverted claim on both roles")
			}
			for _, g := range v.PostpaidCredit.Grants {
				if !g.Consumed || g.ReservedBy != "" {
					t.Errorf("confirmed=%s reverted=%s role=%v consumed=%v reservedBy=%q", id, loser, g.Role, g.Consumed, g.ReservedBy)
				}
			}
		})
	}
}

func TestCompactScanRestoresArchivedCreditAboveDiscovery(t *testing.T) {
	ctx := t.Context()
	s, _ := compactTipFixture(t, []compactTipStep{{from: 8, to: 10, direction: "forward", end: 10}})
	seedCompactCreditClaims(t, s, "a")
	c, err := s.Credit()
	if err != nil {
		t.Fatal(err)
	}
	old := compactCheckpoint(s, 9)
	old.Hash[0] ^= 1
	if err = c.ReconcilePending(ctx, compactCreditReceipt{common.Hash{'a'}, old, true}); err != nil {
		t.Fatal(err)
	}
	before, err := s.options.Store.ReadSnapshot(ctx, s.scope)
	if err != nil || len(before.PostpaidCredit.Operations) != 0 {
		t.Fatal("archive not reached", err)
	}
	h := s.publicHistory
	if err = PutPublicPage(ctx, h.Store(), h.Key(), PublicPage{Range: BlockRange{8, 9}, Block: old}, 0); err != nil {
		t.Fatal(err)
	}
	if _, err = s.ScanHistory(ctx, wallet.DeliveryDecryptorFuncs{}, ScanOptions{SkipStateRefresh: true}); err != nil {
		t.Fatal(err)
	}
	v, err := s.fullHistorySnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	o := v.PostpaidCredit.Operations["a"]
	if !o.ReconcileOnly || o.Status != "reorged" || o.ResolvedAt != nil || o.TransactionHash != (common.Hash{'a'}) || !o.Externalized || o.WorkerID != "" {
		t.Errorf("generation=%d synced=%v operation=%s reconcileOnly=%v resolved_on_orphan=%v", v.Scan.Generation, compactStatus(t, s).IsSynced, o.Status, o.ReconcileOnly, o.ResolvedAt != nil && o.ResolvedAt.Hash == old.Hash)
	}
	if len(v.PostpaidCredit.Grants) != 2 || v.Scan.Generation != 1 || !compactStatus(t, s).IsSynced {
		t.Fatal("failed to rescan the reversible suffix and restore Credit inventory")
	}
	for _, g := range v.PostpaidCredit.Grants {
		if g.Consumed || g.ReservedBy != "a" {
			t.Fatalf("orphaned receipt retained consumption or released role %v", g.Role)
		}
	}
}

func TestCompactFutureRangeRetainsIndexedTargetAfterCacheLoss(t *testing.T) {
	ctx := t.Context()
	s, index := compactTipFixture(t, []compactTipStep{{from: 1, to: 8, direction: "backward", end: 8}})
	index.Store(8)
	if _, err := s.ScanHistory(ctx, wallet.DeliveryDecryptorFuncs{}, ScanOptions{SkipStateRefresh: true}); err != nil {
		t.Fatal(err)
	}
	index.Store(10)
	f := uint64(11)
	if _, err := s.ScanHistory(ctx, wallet.DeliveryDecryptorFuncs{}, ScanOptions{SkipStateRefresh: true, FromBlock: &f}); err != nil {
		t.Fatal(err)
	}
	before := compactStatus(t, s)
	wantGaps := []BlockRange{{9, 10}}
	if before.IndexedHeight == nil || *before.IndexedHeight != 10 || before.IsSynced || !slices.Equal(before.UnscannedRanges, wantGaps) {
		t.Fatalf("future poll hid the uncovered tail %+v", before)
	}
	var err error
	s.publicHistory, err = NewPublicHistory(PublicHistoryOptions{Mode: CompactHistory, Provider: s.options.Provider, Protocol: s.protocol, ProtocolRPC: s.rpc})
	if err != nil {
		t.Fatal(err)
	}
	index.Store(8)
	if _, err = s.ScanHistory(ctx, wallet.DeliveryDecryptorFuncs{}, ScanOptions{SkipStateRefresh: true}); err != nil {
		t.Fatal(err)
	}
	after := compactStatus(t, s)
	if after.IsSynced || after.IndexedHeight == nil || *after.IndexedHeight != 10 || !slices.Equal(after.UnscannedRanges, wantGaps) {
		t.Fatalf("lost target after cache loss %+v", after)
	}
}

type singleStaleHeaderProvider struct {
	sessionProvider
	stale *types.Header
}

func (p *singleStaleHeaderProvider) HeaderByNumber(ctx context.Context, n *big.Int) (*types.Header, error) {
	if n != nil && p.stale != nil && p.stale.Number.Cmp(n) == 0 {
		v := p.stale
		p.stale = nil
		return v, nil
	}
	return p.sessionProvider.HeaderByNumber(ctx, n)
}

func TestCompactFinalityRejectsStaleAdjacentEndpointAndAllowsRetry(t *testing.T) {
	ctx := t.Context()
	s, _ := compactTipFixture(t, nil)
	h := s.publicHistory
	old := compactCheckpoint(s, 8)
	stale := fixtureHeader(8, old.Timestamp)
	stale.Extra = []byte{1}
	old.Hash = stale.Hash()
	head, final := compactCheckpoint(s, 10), compactCheckpoint(s, 9)
	if err := PutPublicPage(ctx, h.Store(), h.Key(), PublicPage{Range: BlockRange{1, 8}, Block: old}, 0); err != nil {
		t.Fatal(err)
	}
	h.options.Provider = &singleStaleHeaderProvider{sessionProvider: s.options.Provider.(sessionProvider), stale: stale}
	before, err := h.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = h.observeCompactHeads(ctx, &head, &head, &final); !errors.Is(err, ErrPublicHistoryReorg) {
		t.Fatal("mixed observation accepted", err)
	}
	pub, err := h.Snapshot(ctx)
	if err != nil || !reflect.DeepEqual(pub, before) {
		t.Fatal("mixed observation changed coverage or finalized checkpoint", err)
	}
	if err = h.observeCompactHeads(ctx, &head, &head, &final); err != nil {
		t.Fatal("clean retry failed", err)
	}
	pub, err = h.Snapshot(ctx)
	if err != nil || len(pub.Coverage) != 0 || pub.Generation != 1 || pub.FinalizedHead == nil || *pub.FinalizedHead != final {
		t.Fatal("retry did not remove the orphan before advancing finality", err)
	}
}

func TestCompactOfflineAppendRetainsOldAnchorUntilOnlineVerification(t *testing.T) {
	for _, fork := range []bool{false, true} {
		name := "same-branch"
		var steps []compactTipStep
		if fork {
			name = "fork"
			steps = []compactTipStep{{from: 1, to: 8, direction: "backward", end: 8}}
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			s, _ := compactTipFixture(t, steps)
			original, token, _ := testSession(t)
			seed, err := original.options.Store.ReadSnapshot(ctx, original.scope)
			if err != nil || len(seed.Notes) != 1 {
				t.Fatal("expected one original Note", err)
			}
			h := s.publicHistory
			old, head := compactCheckpoint(s, 8), compactCheckpoint(s, 10)
			if fork {
				stale := fixtureHeader(8, old.Timestamp)
				stale.Extra = []byte{1}
				old.Hash = stale.Hash()
			}
			if err = s.options.Store.Update(ctx, s.scope, func(v *WalletState) error {
				v.Scan = PrivateScanState{Compact: true, Coverage: []CoverageRange{{1, old}}, IndexedHead: &old}
				v.DiscoveryThrough = &old
				v.ObservedThrough = &old
				for k, n := range seed.Notes {
					n.Block = &old
					n.CheckedThrough = &head
					v.Notes[k] = n
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err = PutPublicPage(ctx, h.Store(), h.Key(), PublicPage{Range: BlockRange{9, 10}, Block: head}, 0); err != nil {
				t.Fatal(err)
			}
			if err = h.Store().Update(ctx, h.Key(), func(v *PublicHistoryState) error {
				v.IndexedHead = &head
				v.KnownHead = &head
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if _, err = s.ScanHistory(ctx, wallet.DeliveryDecryptorFuncs{}, ScanOptions{Offline: true}); err != nil {
				t.Fatal(err)
			}
			v, err := s.options.Store.ReadSnapshot(ctx, s.scope)
			if err != nil || !v.Invalidated || !slices.Contains(v.Scan.PendingBranch, old) || compactStatus(t, s).IsSynced {
				t.Fatal("offline merge lost its unverified boundary", err)
			}
			funds, err := s.GetFundsStatus(ctx, token)
			if err != nil || !funds.Invalidated || funds.AreFundsSpendable || funds.SpendableKnown.Sign() != 0 {
				t.Fatal("unverified Note available for payment", err)
			}
			if _, err = s.ScanHistory(ctx, wallet.DeliveryDecryptorFuncs{}, ScanOptions{SkipStateRefresh: true}); err != nil {
				t.Fatal(err)
			}
			if err = s.RefreshStateWithOptions(ctx, StateRefreshOptions{InventoryOnly: true}); err != nil {
				t.Fatal(err)
			}
			v, err = s.fullHistorySnapshot(ctx)
			if err != nil || v.Invalidated || len(v.Scan.PendingBranch) != 0 || !compactStatus(t, s).IsSynced || !slices.Equal(v.Scan.Coverage, []CoverageRange{{1, head}}) {
				t.Fatal("incomplete online recovery", err)
			}
			funds, err = s.GetFundsStatus(ctx, token)
			if err != nil {
				t.Fatal(err)
			}
			if fork && (len(v.Notes) != 0 || funds.AreFundsSpendable || funds.SpendableKnown.Sign() != 0) {
				t.Fatal("orphaned Note survived the replacement branch")
			}
			if fork {
				// Independently scan the entire replacement chain without the
				// retained page, wallet checkpoints or previous inventory.
				fresh, _ := compactTipFixture(t, []compactTipStep{{from: 1, to: 10, direction: "backward", end: 10}})
				if _, err = fresh.ScanHistory(ctx, wallet.DeliveryDecryptorFuncs{}, ScanOptions{SkipStateRefresh: true}); err != nil {
					t.Fatal(err)
				}
				if err = fresh.RefreshStateWithOptions(ctx, StateRefreshOptions{InventoryOnly: true}); err != nil {
					t.Fatal(err)
				}
				baseline, err := fresh.fullHistorySnapshot(ctx)
				if err != nil {
					t.Fatal(err)
				}
				expected, err := fresh.GetFundsStatus(ctx, token)
				if err != nil || !compactStatus(t, fresh).IsSynced || !reflect.DeepEqual(funds, expected) ||
					!reflect.DeepEqual(v.Notes, baseline.Notes) || !reflect.DeepEqual(v.PostpaidCredit.Grants, baseline.PostpaidCredit.Grants) ||
					!slices.Equal(v.Scan.Coverage, baseline.Scan.Coverage) || !reflect.DeepEqual(v.DiscoveryThrough, baseline.DiscoveryThrough) ||
					!reflect.DeepEqual(v.Scan.Unresolved, baseline.Scan.Unresolved) {
					t.Fatal("recovered balances, inventory or coverage differ from a fresh full scan", err)
				}
			}
			if !fork && (len(v.Notes) != 1 || !funds.AreFundsSpendable || funds.SpendableKnown.Cmp(big.NewInt(100)) != 0) {
				t.Fatal("same-branch verification lost the original Note")
			}
		})
	}
}

type journalReadCounter struct {
	*MemoryWalletStore
	pages int
}

func (c *journalReadCounter) ReadRecords(ctx context.Context, scope WalletScope, q RecordQuery) (RecordPage, error) {
	if q.Kind == "operations" || q.Kind == "credit-operations" {
		c.pages++
	}
	return c.MemoryWalletStore.ReadRecords(ctx, scope, q)
}

func TestCompactLegacyJournalResultsIndexedOnceAndPrunedAtVerifiedFinality(t *testing.T) {
	ctx := t.Context()
	var finalized atomic.Uint64
	s, _ := compactTipFixture(t, nil, &finalized)
	store := &journalReadCounter{MemoryWalletStore: NewMemoryWalletStore(MemoryWalletStoreOptions{RecentRecords: 0})}
	s.options.Store = store
	tip, stable := compactCheckpoint(s, 10), compactCheckpoint(s, 7)
	if err := store.Update(ctx, s.scope, func(v *WalletState) error {
		v.Scan = PrivateScanState{Compact: true, Coverage: []CoverageRange{{1, tip}}, IndexedHead: &tip, VerifiedFinalizedHead: &stable}
		for i, n := range []uint64{6, 8, 8, 9} {
			id := string(rune('a' + i))
			b := compactCheckpoint(s, n)
			v.Operations[id] = OperationRecord{ID: id, Status: "expired", Externalized: true, ResolvedAt: &b}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Simulate a snapshot written before result checkpoints were indexed.
	v := store.states[s.scope.Key()]
	if len(v.Operations) != 0 || len(v.ReversibleResults) != 2 {
		t.Fatal("active journals or duplicate result checkpoints")
	}
	v.ReversibleResults = nil
	store.states[s.scope.Key()] = v
	for i, f := range []uint64{7, 7, 8, 9} {
		finalized.Store(f)
		if _, err := s.ScanHistory(ctx, wallet.DeliveryDecryptorFuncs{}, ScanOptions{SkipStateRefresh: true}); err != nil {
			t.Fatal(err)
		}
		v, err := store.ReadSnapshot(ctx, s.scope)
		if err != nil || v.ReversibleResults == nil || len(v.ReversibleResults) != int(9-f) || store.pages != 1 || len(v.Operations) != 0 {
			t.Fatalf("poll %d checkpoints=%v archive reads=%d err=%v", i, v.ReversibleResults, store.pages, err)
		}
	}
}

func TestReceiptResetPreservesCompactFinalityAndRejectsConflict(t *testing.T) {
	for _, fork := range []bool{false, true} {
		name := "same-branch"
		if fork {
			name = "conflicting-finality"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			s, _ := sharedEmptyFixture(t)
			h := s.options.Provider.(historyChain).headers[8]
			stable := protocolrpc.CanonicalBlock{Number: 8, Hash: h.Hash(), ParentHash: h.ParentHash, Timestamp: h.Time}
			if fork {
				stable.Hash[0] ^= 1
			}
			if err := s.options.Store.Update(ctx, s.scope, func(v *WalletState) error {
				v.Scan = PrivateScanState{Compact: true, VerifiedFinalizedHead: &stable, Coverage: []CoverageRange{{1, stable}}, IndexedHead: &stable}
				v.DiscoveryThrough = &stable
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			before, err := s.options.Store.ReadSnapshot(ctx, s.scope)
			if err != nil {
				t.Fatal(err)
			}
			_, scanErr := s.ScanHistory(ctx, wallet.DeliveryDecryptorFuncs{}, ScanOptions{Reset: true, SkipStateRefresh: true})
			after, err := s.options.Store.ReadSnapshot(ctx, s.scope)
			if err != nil || after.Scan.VerifiedFinalizedHead == nil || *after.Scan.VerifiedFinalizedHead != stable {
				t.Fatal("receipt audit erased compact finality", err)
			}
			if fork {
				if !errors.Is(scanErr, errCompactFinalityConflict) || !reflect.DeepEqual(before, after) {
					t.Fatal("conflicting finality changed private state", scanErr)
				}
			} else if scanErr != nil || after.Scan.Compact || !after.Scan.hasCompactHistory() || !compactStatus(t, s).IsSynced {
				t.Fatal("successful receipt audit lost branch evidence", scanErr)
			}
		})
	}
}

func TestCompactScanRestoresArchivedExpiryWithUnchangedCacheGeneration(t *testing.T) {
	ctx := t.Context()
	s, _ := compactTipFixture(t, []compactTipStep{{from: 8, to: 10, direction: "forward", end: 10}})
	s.options.Store = NewMemoryWalletStore(MemoryWalletStoreOptions{RecentRecords: 0})
	stable, expired := compactCheckpoint(s, 7), compactCheckpoint(s, 9)
	expired.Hash[0] ^= 1
	note := StoredNote{Commitment: common.Hash{1}, Nullifier: common.Hash{2}, Block: &stable}
	hash := common.Hash{9}
	if err := s.options.Store.Update(ctx, s.scope, func(v *WalletState) error {
		v.Scan = PrivateScanState{Compact: true, VerifiedFinalizedHead: &stable, Coverage: []CoverageRange{{1, stable}}, IndexedHead: &stable}
		v.DiscoveryThrough = &stable
		v.ObservedThrough = &stable
		v.Notes[note.Commitment] = note
		v.Operations["original"] = OperationRecord{
			ID: "original", Status: "expired", TransactionHash: hash,
			Externalized: true, ResolvedAt: &expired, Inputs: []common.Hash{note.Commitment},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	before, err := s.options.Store.ReadSnapshot(ctx, s.scope)
	if err != nil || len(before.Operations) != 0 || len(before.ReversibleResults) != 1 {
		t.Fatal("expiry not archived", err)
	}
	if _, err = s.ScanHistory(ctx, wallet.DeliveryDecryptorFuncs{}, ScanOptions{SkipStateRefresh: true}); err != nil {
		t.Fatal(err)
	}
	after, err := s.options.Store.ReadSnapshot(ctx, s.scope)
	if err != nil {
		t.Fatal(err)
	}
	op := after.Operations["original"]
	if after.Scan.Generation != before.Scan.Generation || len(after.ReversibleResults) != 0 ||
		op.Status != "reorged" || !op.ReconcileOnly || op.ResolvedAt != nil || op.TransactionHash != hash ||
		after.Notes[note.Commitment].ReservedBy != op.ID {
		t.Fatal("orphaned expiry released the original reservation")
	}
	next := transaction.Plan{ID: "replacement", Inputs: []StoredNote{note}}
	if err := s.reserveExecution(ctx, &transaction.Execution{Runtime: s.runtimeSnapshot(), Plan: next}); err == nil {
		t.Fatal("allowed an overlapping payment after expiry was invalidated")
	}
}
