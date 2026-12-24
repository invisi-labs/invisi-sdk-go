package session

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/invisi-labs/invisi-sdk-go/credit"
	"github.com/invisi-labs/invisi-sdk-go/internal/transaction"
	"github.com/invisi-labs/invisi-sdk-go/protocol/receipts"
	protocolrpc "github.com/invisi-labs/invisi-sdk-go/rpc"
	"github.com/invisi-labs/invisi-sdk-go/rpc/broadcaster"
	sdk "github.com/invisi-labs/invisi-sdk-go/sdk"
	creditsession "github.com/invisi-labs/invisi-sdk-go/session/credit"
	"github.com/invisi-labs/invisi-sdk-go/wallet"
)

func compactCheckpoint(s *WalletSession, n uint64) protocolrpc.CanonicalBlock {
	b := fixtureHeader(n, s.options.Provider.(sessionProvider).head.Time)
	return protocolrpc.CanonicalBlock{Number: n, Hash: b.Hash(), ParentHash: b.ParentHash, Timestamp: b.Time}
}

func TestCompactFinalityIndependentOfCoverage(t *testing.T) {
	ctx := t.Context()
	var finalized atomic.Uint64
	s, index := compactTipFixture(t, []compactTipStep{
		{from: 1, to: 5, direction: "backward", end: 5},
		{from: 6, to: 9, direction: "forward", end: 9},
	}, &finalized)
	index.Store(9)
	finalized.Store(7)
	scan := func(to *uint64) WalletScanStatus {
		t.Helper()
		if _, err := s.ScanHistory(ctx, wallet.DeliveryDecryptorFuncs{}, ScanOptions{ToBlock: to, SkipStateRefresh: true}); err != nil {
			t.Fatal(err)
		}
		return compactStatus(t, s)
	}
	to := uint64(5)
	status := scan(&to)
	if *status.IndexedHeight != 9 || *status.ChainHeight != 10 || *status.FinalizedHeight != 7 || status.IsSynced || !reflect.DeepEqual(status.UnscannedRanges, []BlockRange{{6, 9}}) {
		t.Fatal("manual bound replaced indexed tip", status)
	}
	status = scan(nil)
	if !status.IsSynced || *status.FinalizedHeight != 7 || *status.FullyScannedHeight != 9 {
		t.Fatal("reversible tail blocked discovery", status)
	}
	finalized.Store(10)
	status = scan(nil)
	if !status.IsSynced || *status.FinalizedHeight != 9 {
		t.Fatal("stable checkpoint exceeded index", status)
	}
	state, err := s.options.Store.ReadSnapshot(ctx, s.scope)
	if err != nil || state.Scan.VerifiedFinalizedHead == nil || *state.Scan.VerifiedFinalizedHead != compactCheckpoint(s, 9) {
		t.Fatal("private checkpoint did not follow finality on quiet chain", err)
	}
	// Reopening an older cache must not promote its inferred tip.
	old, err := json.Marshal(map[string]any{"FinalizedHead": compactCheckpoint(s, 9)})
	var decoded PublicHistoryState
	if err != nil || json.Unmarshal(old, &decoded) != nil || decoded.FinalizedHead != nil {
		t.Fatal("legacy finality was trusted")
	}
}

func TestCompactReorgClipsAtPreviousCheckpointAndRecoversArchive(t *testing.T) {
	ctx := t.Context()
	var finalized atomic.Uint64
	finalized.Store(9) // Finality has already advanced beyond the old fork.
	s, _ := compactTipFixture(t, []compactTipStep{
		{from: 8, to: 10, direction: "forward", end: 10},
		{from: 4, to: 5, direction: "backward", end: 5},
	}, &finalized)
	stable := compactCheckpoint(s, 7)
	old := compactCheckpoint(s, 10)
	old.Hash = common.Hash{0xff}
	lower := compactCheckpoint(s, 3)
	ranges := []CoverageRange{{1, lower}, {6, old}}
	h := s.publicHistory
	for _, r := range ranges {
		if err := PutPublicPage(ctx, h.options.Store, h.key, PublicPage{Range: BlockRange{r.FromBlock, r.Block.Number}, Block: r.Block}, 0); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.options.Store.Update(ctx, h.key, func(v *PublicHistoryState) error { v.FinalizedHead = &stable; v.IndexedHead = &old; return nil }); err != nil {
		t.Fatal(err)
	}
	store := NewMemoryWalletStore(MemoryWalletStoreOptions{RecentRecords: 0})
	s.options.Store = store
	known := StoredNote{Commitment: common.Hash{1}, Block: &lower, CheckedThrough: &old, Spent: true}
	orphan := StoredNote{Commitment: common.Hash{2}, Block: &old, Spent: true}
	hash := common.Hash{17}
	plan := transaction.Plan{ID: "paid", Inputs: []StoredNote{known}}
	raw, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.Update(ctx, s.scope, func(v *WalletState) error {
		v.Scan = PrivateScanState{Compact: true, Coverage: ranges, RecoveryBoundary: 6, VerifiedFinalizedHead: &stable, IndexedHead: &old}
		v.ObservedThrough = &old
		v.CheckedThrough = &old
		v.DiscoveryThrough = &lower
		v.Notes[known.Commitment] = known
		v.Notes[orphan.Commitment] = orphan
		v.Operations[plan.ID] = OperationRecord{ID: plan.ID, Status: "confirmed", Plan: raw, Externalized: true, ResolvedAt: &old, TransactionHash: hash}
		v.PostpaidCredit.Grants["orphan"] = creditsession.StoredState{Delivery: credit.DeliveryState{State: syncGrantState()}, SourceBlock: &old, Consumed: true, GrantStatusBlock: &old}
		v.PostpaidCredit.Grants["prior"] = creditsession.StoredState{Delivery: credit.DeliveryState{State: syncGrantState()}, SourceBlock: &lower, Consumed: true, GrantStatusBlock: &old, GrantStatus: 2, Revoked: true}
		v.PostpaidCredit.Operations["draw"] = creditsession.Journal{ID: "draw", Externalized: true, ResolvedAt: &old, TransactionHash: hash, Status: "confirmed", BroadcasterRequestID: "original-request"}
		v.Scan.Unresolved = map[string]UnresolvedDelivery{
			"orphan": {Transaction: PublicTransaction{Batch: receipts.Batch{Block: receipts.Block{Number: 10, Hash: old.Hash}}}, Anchor: old},
			"prior":  {Transaction: PublicTransaction{Batch: receipts.Batch{Block: receipts.Block{Number: 3, Hash: lower.Hash}}}, Anchor: old},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var commits []BlockRange
	_, err = s.ScanHistory(ctx, wallet.DeliveryDecryptorFuncs{}, ScanOptions{SkipStateRefresh: true, OnProgress: func(p HistoryProgress) {
		if p.Phase == "committed" {
			commits = append(commits, p.Range)
		}
	}})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(commits, []BlockRange{{8, 10}, {4, 5}}) {
		t.Fatalf("lost a gap or rescanned a stable interval: %+v", commits)
	}
	state, err := s.fullHistorySnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if state.Invalidated || state.Scan.Generation != 1 || state.Scan.VerifiedFinalizedHead.Number != 9 || state.DiscoveryThrough.Number != 10 || len(state.Notes) != 1 || len(state.PostpaidCredit.Grants) != 1 || state.Records.Counts["notes"] != 1 || state.Records.Counts["credits"] != 1 {
		t.Fatal("wrong surviving inventory or coverage", state.Scan)
	}
	if len(state.Scan.Unresolved) != 1 || state.Scan.Unresolved["prior"].Anchor != stable {
		t.Fatal("unresolved candidates not rebound to stable branch")
	}
	if n := state.Notes[known.Commitment]; n.Spent || n.ReservedBy != "paid" || n.CheckedThrough == nil || n.CheckedThrough.Hash == old.Hash {
		t.Fatalf("orphan consumption survived or reservation lost: %+v", n)
	}
	if g := state.PostpaidCredit.Grants["prior"]; g.Consumed || g.Revoked || g.GrantStatusBlock == nil || g.GrantStatusBlock.Hash == old.Hash {
		t.Fatal("orphan credit status survived")
	}
	if op := state.Operations["paid"]; !op.Externalized || op.TransactionHash != hash || op.Status != "reorged" || op.ResolvedAt != nil || op.WorkerID != "" {
		t.Fatal("externalized payment identity lost")
	}
	if op := state.PostpaidCredit.Operations["draw"]; !op.Externalized || op.TransactionHash != hash || op.BroadcasterRequestID != "original-request" || op.Status != "reorged" {
		t.Fatal("externalized Credit identity lost")
	}
	plan.ID = "another"
	if err = s.reserveExecution(ctx, &transaction.Execution{Runtime: s.runtimeSnapshot(), Plan: plan}); err == nil {
		t.Fatal("double reservation succeeded")
	}
	if _, err = s.ScanHistory(ctx, wallet.DeliveryDecryptorFuncs{}, ScanOptions{SkipStateRefresh: true}); err != nil {
		t.Fatal(err)
	}
	if got := compactStatus(t, s); !got.IsSynced || got.UnresolvedCount != 1 || got.AssetCompleteness == "complete" {
		t.Fatal("unexpected coverage state", got)
	}
}

type compactFailHeader struct{ sessionProvider }

func (p compactFailHeader) HeaderByNumber(ctx context.Context, n *big.Int) (*types.Header, error) {
	if n != nil && n.Uint64() == 7 {
		return nil, context.DeadlineExceeded
	}
	return p.sessionProvider.HeaderByNumber(ctx, n)
}
func TestCompactUnavailableAnchorAndFinalizedConflictNeverReset(t *testing.T) {
	ctx := t.Context()
	s, _ := compactTipFixture(t, nil)
	h := s.publicHistory
	checkpoint := compactCheckpoint(s, 7)
	for _, failure := range []error{context.DeadlineExceeded, errCompactFinalityConflict} {
		if failure == errCompactFinalityConflict {
			checkpoint.Hash = common.Hash{99}
		} else {
			h.options.Provider = compactFailHeader{s.options.Provider.(sessionProvider)}
		}
		if err := h.options.Store.Update(ctx, h.key, func(v *PublicHistoryState) error {
			v.FinalizedHead = &checkpoint
			v.Coverage = []CoverageRange{{1, checkpoint}}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		before, _ := h.Snapshot(ctx)
		if _, err := s.ScanHistory(ctx, wallet.DeliveryDecryptorFuncs{}, ScanOptions{}); !errors.Is(err, failure) {
			t.Fatalf("want %v got %v", failure, err)
		}
		after, _ := h.Snapshot(ctx)
		if !reflect.DeepEqual(before, after) {
			t.Fatal("reset healthy progress on unavailable/conflicting finality")
		}
		h.options.Provider = s.options.Provider
	}
}

func TestCompactRebuildWithoutTrustedCheckpoint(t *testing.T) {
	ctx := t.Context()
	s, _ := compactTipFixture(t, []compactTipStep{{from: 1, to: 10, direction: "backward", end: 10}})
	stale := compactCheckpoint(s, 10)
	stale.Hash = common.Hash{0x99}
	coverage := []CoverageRange{{1, stale}}
	h := s.publicHistory
	if err := h.options.Store.Update(ctx, h.key, func(v *PublicHistoryState) error { v.Coverage = coverage; return nil }); err != nil {
		t.Fatal(err)
	}
	if err := s.options.Store.Update(ctx, s.scope, func(v *WalletState) error {
		v.Scan = PrivateScanState{Compact: true, Coverage: coverage}
		v.ObservedThrough = &stale
		v.Notes[common.Hash{5}] = StoredNote{Commitment: common.Hash{5}, Block: &stale}
		v.Operations["pending"] = OperationRecord{ID: "pending", Externalized: true, Status: "broadcast", Plan: json.RawMessage("{}"), WorkerID: "original", TransactionHash: common.Hash{3}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ScanHistory(ctx, wallet.DeliveryDecryptorFuncs{}, ScanOptions{SkipStateRefresh: true}); err != nil {
		t.Fatal(err)
	}
	state, err := s.options.Store.ReadSnapshot(ctx, s.scope)
	if err != nil || state.Scan.VerifiedFinalizedHead != nil || state.Scan.Generation != 1 || len(state.Notes) != 0 || state.Operations["pending"].WorkerID != "" || !state.Operations["pending"].ReconcileOnly || state.Operations["pending"].TransactionHash != (common.Hash{3}) {
		t.Fatal("stale coverage or lost external identity", err)
	}
	got := compactStatus(t, s)
	if got.FinalizedHeight != nil || !got.IsSynced || got.AccountThrough.Hash == stale.Hash {
		t.Fatalf("bad recovery without trusted finality %+v", got)
	}
}

type noNativeFinality struct{ sessionProvider }

func (noNativeFinality) HeaderByTag(context.Context, protocolrpc.FinalityTag) (*types.Header, error) {
	return nil, protocolrpc.ErrFinalityUnsupported
}
func TestCompactNeverTrustsUnverifiedStatusFinality(t *testing.T) {
	var f atomic.Uint64
	f.Store(7)
	s, _ := compactTipFixture(t, []compactTipStep{{from: 1, to: 10, end: 10, direction: "backward"}}, &f)
	base := noNativeFinality{s.options.Provider.(sessionProvider)}
	s.rpc = s.rpc.WithProvider(base)
	if _, err := s.ScanHistory(t.Context(), wallet.DeliveryDecryptorFuncs{}, ScanOptions{SkipStateRefresh: true}); err != nil {
		t.Fatal(err)
	}
	if got := compactStatus(t, s); !got.IsSynced || got.FinalizedHeight != nil {
		t.Fatal("finality without native authentication", got)
	}
}

func TestCompactReorgNeverResubmits(t *testing.T) {
	for _, path := range []string{"rewind", "public-first", "state-refresh", "reset", "reset-inventory", "reset-skip-refresh", "offline-reset", "same-branch-reset", "before-retry-send", "disjoint-cache", "adjacent-cache", "adjacent-preparation"} {
		t.Run(path, func(t *testing.T) {
			t.Run("lost-ack", func(t *testing.T) { checkCompactSubmission(t, true, path) })
			if path == "rewind" || path == "reset" || path == "reset-inventory" {
				t.Run("known-request", func(t *testing.T) { checkCompactSubmission(t, false, path) })
			}
		})
	}
}

func checkCompactSubmission(t *testing.T, dropAck bool, path string) {
	ctx := t.Context()
	s, token, _ := testSession(t, uint64(time.Now().Unix()))
	address, _ := s.wallet.GetAddress()
	op, err := s.PrepareTransfer(ctx, sdk.TransferPreparation{TokenAddress: token, Outputs: testOutputs(s, []testPaymentOutput{{To: address, Amount: big.NewInt(30)}})})
	if err != nil {
		t.Fatal(err)
	}
	var submissions, polls atomic.Int32
	c, _ := testBroadcasterExecution(t, op, []int64{5}, false, nil, "direct", func(method string, _ json.RawMessage) {
		if method == "broadcaster_submitTransaction" {
			submissions.Add(1)
		} else if method == "broadcaster_getTransactionStatus" {
			polls.Add(1)
		}
	})
	if err = c.Quote(ctx, op, sdk.BroadcasterQuoteOptions{MaxFeeAmount: big.NewInt(10)}); err != nil {
		t.Fatal(err)
	}
	if op, err = authorizeForTest(op, ctx); err != nil {
		t.Fatal(err)
	}
	if op, err = op.Prove(ctx); err != nil {
		t.Fatal(err)
	}
	lost, err := broadcaster.NewClient(c.Configuration(), broadcaster.Options{HTTPClient: &http.Client{Transport: dropScheduledSubmitResponse{}}})
	if err != nil {
		t.Fatal(err)
	}
	first := c
	if dropAck {
		first = lost
	}
	if _, err = first.Submit(ctx, op); (err != nil) != dropAck || submissions.Load() != 1 || op.plan.Broadcaster.Request == nil || (op.plan.Broadcaster.RequestID == "") != dropAck {
		t.Fatal("unexpected first submission result", err)
	}
	s.publicHistory, err = NewPublicHistory(PublicHistoryOptions{Mode: CompactHistory, Provider: s.options.Provider, Protocol: s.protocol, ProtocolRPC: s.rpc})
	if err != nil {
		t.Fatal(err)
	}
	op.session.publicHistory = s.publicHistory
	stable, head := compactCheckpoint(s, 7), compactCheckpoint(s, 10)
	orphan := head
	switch path {
	case "same-branch-reset", "before-retry-send", "adjacent-cache":
		// The provider still agrees with the original wallet.
	case "adjacent-preparation":
		// Only the frozen operation remembers height 10.
		orphan = stable
	default:
		orphan.Hash = common.Hash{42}
	}
	if err = s.options.Store.Update(ctx, s.scope, func(v *WalletState) error {
		v.Scan = PrivateScanState{Compact: true, VerifiedFinalizedHead: &stable, Coverage: []CoverageRange{{1, orphan}}}
		v.ObservedThrough = &orphan
		for key, note := range v.Notes {
			note.Block = &stable
			v.Notes[key] = note
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	before, err := s.options.Store.ReadSnapshot(ctx, s.scope)
	if err != nil {
		t.Fatal(err)
	}
	h := s.publicHistory
	var state WalletState
	switch path {
	case "rewind":
		state, err = s.reconcileCompactBranch(ctx, before, PublicHistoryState{FinalizedHead: &stable, IndexedHead: &head}, head)
	case "adjacent-cache", "adjacent-preparation":
		if op.plan.Block.Hash != head.Hash || s.canonical(ctx, head) != nil {
			t.Fatal("expected the native provider to retain the original preparation point")
		}
		child := fixtureHeader(11, head.Timestamp)
		child.ParentHash[0] ^= 1
		block := protocolrpc.CanonicalBlock{Number: 11, Hash: child.Hash(), ParentHash: child.ParentHash, Timestamp: child.Time}
		if err = PutPublicPage(ctx, h.Store(), h.Key(), PublicPage{Range: BlockRange{11, 11}, Block: block}, 0); err != nil {
			t.Fatal(err)
		}
		resumed, err := s.Resume(ctx, op.ID())
		if err != nil {
			t.Fatal(err)
		}
		if _, err = c.Submit(ctx, resumed); err == nil || submissions.Load() != 1 || polls.Load() != 0 {
			t.Fatal("replacement cache contradicted the original parent but payment was retried", err)
		}
		after, err := s.options.Store.ReadSnapshot(ctx, s.scope)
		if err != nil || after.Scan.Generation != 0 || !after.Operations[op.ID()].Externalized ||
			after.Notes[op.plan.Inputs[0].Commitment].ReservedBy != op.ID() ||
			!reflect.DeepEqual(after.Operations[op.ID()].Plan, before.Operations[op.ID()].Plan) {
			t.Fatal("conflicting cache changed the frozen request or released its input", err)
		}
		return
	case "disjoint-cache":
		if err = PutPublicPage(ctx, h.Store(), h.Key(), PublicPage{Range: BlockRange{1, 7}, Block: stable}, 0); err != nil {
			t.Fatal(err)
		}
		if _, err = c.Submit(ctx, op); err == nil || submissions.Load() != 1 {
			t.Fatal("replacement cache hid a fork", err)
		}
		return
	case "before-retry-send":
		orig := s.runtime.SendGeneration
		checks := 0
		s.runtime.SendGeneration = func(ctx context.Context, e *transaction.Execution) (uint64, error) {
			if checks++; checks == 2 {
				if err := h.options.Store.Update(ctx, h.key, func(v *PublicHistoryState) error { v.Generation++; return nil }); err != nil {
					return 0, err
				}
			}
			return orig(ctx, e)
		}
		if _, err = c.Submit(ctx, op); checks != 2 || err == nil || submissions.Load() != 1 {
			t.Fatal("retry sent after authority changed", err)
		}
		return
	case "public-first", "state-refresh":
		if err = PutPublicPage(ctx, h.options.Store, h.key, PublicPage{Range: BlockRange{1, 10}, Block: orphan}, 0); err != nil {
			t.Fatal(err)
		}
		if path == "public-first" {
			from := head.Number + 1
			if err = s.SynchronizeHistory(ctx, ScanOptions{FromBlock: &from}); err != nil {
				t.Fatal(err)
			}
		} else if err = s.RefreshStateWithOptions(ctx, StateRefreshOptions{InventoryOnly: true}); !errors.Is(err, ErrPublicHistoryReorg) {
			t.Fatal(err)
		}
		if _, err = c.Submit(ctx, op); err == nil || submissions.Load() != 1 {
			t.Fatal("old handle submitted before private rewind", err)
		}
		if !compactStatus(t, s).Invalidated {
			t.Fatal("wallet not invalidated")
		}
		return
	default:
		if err = PutPublicPage(ctx, h.options.Store, h.key, PublicPage{Range: BlockRange{1, 10}, Block: head}, 0); err != nil {
			t.Fatal(err)
		}
		if _, err = s.ScanHistory(ctx, wallet.DeliveryDecryptorFuncs{}, ScanOptions{Reset: true, InventoryOnly: path == "reset-inventory", SkipStateRefresh: path != "reset" && path != "reset-inventory", Offline: path == "offline-reset"}); err != nil {
			t.Fatal(err)
		}
		if path == "same-branch-reset" {
			if _, err = c.Submit(ctx, op); err != nil || submissions.Load() != 2 {
				t.Fatal("same-branch idempotent recovery failed", err)
			}
			return
		}
		state, err = s.options.Store.ReadSnapshot(ctx, s.scope)
	}
	if err != nil {
		t.Fatal(err)
	}
	record := state.Operations[op.ID()]
	if !record.Externalized || !record.ReconcileOnly || record.WorkerID != "" || !reflect.DeepEqual(record.Plan, before.Operations[op.ID()].Plan) {
		t.Fatal("did not retain and fence the original payment")
	}
	if _, err = c.Submit(ctx, op); err == nil {
		t.Fatal("old handle accepted")
	}
	resumed, err := s.Resume(ctx, op.ID())
	if err != nil {
		t.Fatal(err)
	}
	resumed, err = resumed.Reconcile(ctx)
	if err != nil || resumed.Status() != "uncertain" {
		t.Fatal("read-only reconciliation failed", err)
	}
	if _, err = c.Submit(ctx, resumed); (err != nil) != dropAck || submissions.Load() != 1 || (polls.Load() == 0) != dropAck {
		t.Fatal("only a status lookup for a known request is allowed", err, submissions.Load(), polls.Load())
	}
	if err = resumed.ValidateSubmission(ctx); err == nil {
		t.Fatal("ambiguous submission granted send authority")
	}
	after, err := s.options.Store.ReadSnapshot(ctx, s.scope)
	if err != nil || path == "rewind" && after.Notes[op.plan.Inputs[0].Commitment].ReservedBy != op.ID() {
		t.Fatal("lost original input reservation", err)
	}
}

func TestCompactResetPrunesOrphansAndFencesArchivedOperations(t *testing.T) {
	ctx := t.Context()
	s, _ := compactTipFixture(t, []compactTipStep{{from: 1, to: 10, direction: "backward", end: 10}})
	store := NewMemoryWalletStore(MemoryWalletStoreOptions{RecentRecords: 0})
	s.options.Store = store
	orphan := compactCheckpoint(s, 10)
	orphan.Hash = common.Hash{92}
	n := StoredNote{Commitment: common.Hash{3}, Block: &orphan, Spent: true}
	plan := transaction.Plan{ID: "paid", Inputs: []StoredNote{n}}
	raw, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Update(ctx, s.scope, func(v *WalletState) error {
		v.Scan = PrivateScanState{Compact: true, Coverage: []CoverageRange{{1, orphan}}}
		v.ObservedThrough = &orphan
		v.Notes[n.Commitment] = n
		v.Operations["paid"] = OperationRecord{ID: "paid", Status: "confirmed", Plan: raw, Externalized: true, ResolvedAt: &orphan, TransactionHash: common.Hash{4}}
		v.Operations["pending"] = OperationRecord{ID: "pending", Status: "uncertain", Plan: json.RawMessage("{}"), Externalized: true, WorkerID: "old"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ScanHistory(ctx, wallet.DeliveryDecryptorFuncs{}, ScanOptions{Reset: true, SkipStateRefresh: true}); err != nil {
		t.Fatal(err)
	}
	v, err := s.fullHistorySnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Notes) != 0 {
		t.Errorf("orphaned archived note retained, IsSynced=%v", compactStatus(t, s).IsSynced)
	}
	if len(v.Operations) != 2 || v.Records.Counts["notes"] != 0 {
		t.Fatal("incorrect archived inventory")
	}
	for id, o := range v.Operations {
		if !o.ReconcileOnly || o.WorkerID != "" {
			t.Errorf("%s: status=%s, reconcileOnly=%v, worker=%q", id, o.Status, o.ReconcileOnly, o.WorkerID)
		}
	}
}

func compactReservationFixture(t *testing.T) (*WalletSession, StoredNote) {
	t.Helper()
	ctx := t.Context()
	s, _, _ := testSession(t)
	h, err := NewPublicHistory(PublicHistoryOptions{Mode: CompactHistory, Provider: s.options.Provider, Protocol: s.protocol, ProtocolRPC: s.rpc})
	if err != nil {
		t.Fatal(err)
	}
	s.publicHistory = h
	if err = PutPublicPage(ctx, h.options.Store, h.key, PublicPage{Range: BlockRange{8, 10}, Block: compactCheckpoint(s, 10)}, 0); err != nil {
		t.Fatal(err)
	}
	stable := compactCheckpoint(s, 7)
	old := compactCheckpoint(s, 10)
	old.Hash = common.Hash{0xfe}
	snapshot, err := s.options.Store.ReadSnapshot(ctx, s.scope)
	if err != nil {
		t.Fatal(err)
	}
	var known StoredNote
	for _, note := range snapshot.Notes {
		known = note
	}
	known.Block = &stable
	known.CheckedThrough = &old
	return s, known
}

func TestCompactReorgReplacesDraftReservation(t *testing.T) {
	ctx := t.Context()
	s, known := compactReservationFixture(t)
	stable, old := *known.Block, *known.CheckedThrough
	known.ReservedBy = "draft"
	plan := transaction.Plan{ID: "original", Deadline: old.Timestamp + 120, Inputs: []StoredNote{known}}
	raw, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	plan.ID = "draft"
	raw2, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.options.Store.Update(ctx, s.scope, func(v *WalletState) error {
		v.Scan = PrivateScanState{Compact: true, Coverage: []CoverageRange{{1, old}}, VerifiedFinalizedHead: &stable, IndexedHead: &old}
		v.ObservedThrough = &old
		v.CheckedThrough = &old
		v.DiscoveryThrough = &old
		v.Notes[known.Commitment] = known
		v.Operations["original"] = OperationRecord{ID: "original", Status: "failed", Plan: raw, Externalized: true, ResolvedAt: &old, TransactionHash: common.Hash{17}}
		v.Operations["draft"] = OperationRecord{ID: "draft", Status: "prepared", Plan: raw2}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := s.ScanHistory(ctx, wallet.DeliveryDecryptorFuncs{}, ScanOptions{}); err != nil {
			t.Fatal(err)
		}
		v, err := s.options.Store.ReadSnapshot(ctx, s.scope)
		if err != nil || v.Notes[known.Commitment].ReservedBy != "original" || !v.Operations["original"].ReconcileOnly || v.Operations["draft"].Status != "failed" {
			t.Fatal("reservation did not survive rescan", err)
		}
		reopened := *s
		reopened.refreshGate = make(chan struct{}, 1)
		s = &reopened
	}
}

func TestCompactConsecutiveForksKeepAllPaymentClaims(t *testing.T) {
	for _, earlier := range []string{"a", "z"} {
		t.Run("first-"+earlier, func(t *testing.T) {
			ctx := t.Context()
			s, n := compactReservationFixture(t)
			stable, old := *n.Block, *n.CheckedThrough
			later := "z"
			if earlier == "z" {
				later = "a"
			}
			n.ReservedBy = later
			state := syncGrantState()
			commitment, err := state.Commitment()
			if err != nil {
				t.Fatal(err)
			}
			hash := common.Hash(commitment.Bytes())
			s.options.Store = NewMemoryWalletStore(MemoryWalletStoreOptions{RecentRecords: 0})
			if err = s.options.Store.Update(ctx, s.scope, func(v *WalletState) error {
				v.Notes[n.Commitment] = n
				for _, role := range []credit.Role{credit.Owner, credit.Spender} {
					v.PostpaidCredit.Grants[creditsession.GrantKey(hash, role)] = creditsession.StoredState{Delivery: credit.DeliveryState{State: state}, Role: role, Commitment: hash, SourceBlock: &stable, GrantStatus: 1, GrantStatusBlock: &stable, ReservedBy: later}
				}
				for _, id := range []string{earlier, later} {
					status := "uncertain"
					var resolved *protocolrpc.CanonicalBlock
					if id == earlier {
						status = "failed"
						resolved = &old
					}
					raw, err := json.Marshal(transaction.Plan{ID: id, Deadline: old.Timestamp + 120, Inputs: []StoredNote{n}})
					if err != nil {
						return err
					}
					v.Operations[id] = OperationRecord{ID: id, Status: status, Externalized: true, ResolvedAt: resolved, Plan: raw}
					v.PostpaidCredit.Operations[id] = creditsession.Journal{ID: id, Status: status, Externalized: true, ResolvedAt: resolved, Intent: credit.Intent{Inputs: []credit.LocatedState{{State: state}}}}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			for i := range 2 {
				old.Hash[0] = byte(i + 1)
				if err = s.options.Store.Update(ctx, s.scope, func(v *WalletState) error {
					v.Scan = PrivateScanState{Compact: true, VerifiedFinalizedHead: &stable, Coverage: []CoverageRange{{1, old}}, RecoveryBoundary: 10}
					v.ObservedThrough = &old
					v.CheckedThrough = &old
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if _, err = s.ScanHistory(ctx, wallet.DeliveryDecryptorFuncs{}, ScanOptions{SkipStateRefresh: true}); err != nil {
					t.Fatal(err)
				}
				v, err := s.options.Store.ReadSnapshot(ctx, s.scope)
				if err != nil || v.Notes[n.Commitment].ReservedBy != "a" || v.Scan.RecoveryBoundary != 8 || !compactStatus(t, s).IsSynced {
					t.Fatal("wallet did not recover both claims", err)
				}
				for _, id := range []string{earlier, later} {
					if !v.Operations[id].ReconcileOnly || !v.PostpaidCredit.Operations[id].ReconcileOnly {
						t.Fatal("lost pending payment", id)
					}
				}
				// Let the display owner expire. Both Credit roles and the Note
				// must transfer to the other journal in the same store write.
				expired := &Operation{session: s, plan: transaction.Plan{ID: "a", Deadline: old.Timestamp - 1, Inputs: []StoredNote{n}}, status: "reorged"}
				if _, err = expired.reconcileSpendState(ctx); err != nil {
					t.Fatal(err)
				}
				if err = (creditStoreAdapter{session: s}).Update(ctx, func(v *creditsession.State) error {
					r := v.Operations["a"]
					r.Status = "reverted"
					r.ResolvedAt = &old
					v.Operations["a"] = r
					for k, g := range v.Grants {
						if g.ReservedBy != "a" {
							return errors.New("inconsistent Credit owner")
						}
						g.ReservedBy = ""
						v.Grants[k] = g
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				v, err = s.options.Store.ReadSnapshot(ctx, s.scope)
				if err != nil || v.Notes[n.Commitment].ReservedBy != "z" || len(v.PostpaidCredit.Grants) != 2 {
					t.Fatal("lost second claim", err)
				}
				for _, g := range v.PostpaidCredit.Grants {
					if g.ReservedBy != "z" {
						t.Fatal("released a Credit role")
					}
				}
			}
		})
	}
}

func TestCompactOfflineResetRechecksArchivedResultAfterInterruption(t *testing.T) {
	for _, fork := range []bool{true, false} {
		name := "same-branch"
		if fork {
			name = "different-branch"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			s, _ := compactTipFixture(t, []compactTipStep{{from: 1, to: 7, direction: "backward", end: 7}})
			stable, old, head := compactCheckpoint(s, 7), compactCheckpoint(s, 9), compactCheckpoint(s, 10)
			if fork {
				old.Hash = common.Hash{91}
			}
			h := s.publicHistory
			if err := PutPublicPage(ctx, h.options.Store, h.key, PublicPage{Range: BlockRange{8, 10}, Block: head}, 0); err != nil {
				t.Fatal(err)
			}
			store := NewMemoryWalletStore(MemoryWalletStoreOptions{RecentRecords: 0})
			s.options.Store = store
			if err := store.Update(ctx, s.scope, func(v *WalletState) error {
				v.Scan = PrivateScanState{Compact: true, VerifiedFinalizedHead: &stable, Coverage: []CoverageRange{{1, old}}, IndexedHead: &old}
				v.ObservedThrough = &old
				v.Operations["paid"] = OperationRecord{ID: "paid", Status: "confirmed", Externalized: true, ResolvedAt: &old, Plan: json.RawMessage("{}")}
				v.Operations["lost"] = OperationRecord{ID: "lost", Status: "uncertain", Externalized: true, WorkerID: "worker", Plan: json.RawMessage("{}")}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			cancelled, cancel := context.WithCancel(ctx)
			defer cancel()
			_, err := s.ScanHistory(cancelled, wallet.DeliveryDecryptorFuncs{}, ScanOptions{Offline: true, Reset: true, OnProgress: func(p HistoryProgress) {
				if p.Phase == "committed" {
					cancel()
				}
			}})
			if !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
			partial, err := store.ReadSnapshot(ctx, s.scope)
			if err != nil || !partial.Invalidated || len(partial.Scan.PendingBranch) == 0 || !reflect.DeepEqual(partial.Scan.Coverage, []CoverageRange{{8, head}}) {
				t.Fatal("unverified reset opened send authority", err)
			}
			reopened := *s
			reopened.publicHistory, err = NewPublicHistory(h.options)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = reopened.ScanHistory(ctx, wallet.DeliveryDecryptorFuncs{}, ScanOptions{SkipStateRefresh: true}); err != nil {
				t.Fatal(err)
			}
			v, err := reopened.fullHistorySnapshot(ctx)
			if err != nil || v.Invalidated || len(v.Scan.PendingBranch) != 0 || !compactStatus(t, &reopened).IsSynced {
				t.Fatal("incomplete branch recovery", err)
			}
			if len(v.Operations) != 2 || v.Operations["paid"].ReconcileOnly != fork || v.Operations["lost"].ReconcileOnly != fork || (v.Operations["paid"].Status == "confirmed") == fork {
				t.Fatal("wrong branch verdict")
			}
		})
	}
}
