package session

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"

	protocolrpc "github.com/invisi-labs/invisi-sdk-go/rpc"
	"github.com/invisi-labs/invisi-sdk-go/wallet"
)

type compactTipStep struct {
	from, to     uint64
	direction    string
	end          uint64 // zero is a successful response without coverage
	cursor, next string
	fail         bool
}

func compactTipFixture(t *testing.T, steps []compactTipStep, final ...*atomic.Uint64) (*WalletSession, *atomic.Uint64) {
	t.Helper()
	s, _, _ := testSession(t)
	s.options.Store = NewMemoryWalletStore()
	base := s.options.Provider.(sessionProvider)
	header := func(n uint64) protocolrpc.CanonicalBlock {
		h := fixtureHeader(n, base.head.Time)
		return protocolrpc.CanonicalBlock{Number: n, Hash: h.Hash(), ParentHash: h.ParentHash, Timestamp: h.Time}
	}
	d := s.protocol.Deployment()
	var calls atomic.Int32
	var indexed atomic.Uint64
	indexed.Store(11) // Chain reader remains at 10.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     uint64
			Method string
			Params []json.RawMessage
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		body := map[string]any{"jsonrpc": "2.0", "id": req.ID}
		switch req.Method {
		case "invisi_getStatus":
			result := map[string]any{"apiVersion": "v1", "protocolVersion": "1", "deployment": d, "indexedHead": header(indexed.Load())}
			if len(final) > 0 {
				if f := final[0].Load(); f != 0 {
					b := header(f)
					latest := header(10)
					result["finality"] = protocolrpc.ChainFinality{
						Latest:    protocolrpc.FinalityHead{Status: protocolrpc.FinalityAvailable, Block: &latest},
						Safe:      protocolrpc.FinalityHead{Status: protocolrpc.FinalityUnsupported},
						Finalized: protocolrpc.FinalityHead{Status: protocolrpc.FinalityAvailable, Block: &b},
					}
				}
			}
			body["result"] = result
		case "invisi_getEvents":
			i := int(calls.Add(1) - 1)
			var q protocolrpc.EventsRequest
			if err := json.Unmarshal(req.Params[0], &q); err != nil || i >= len(steps) {
				t.Errorf("unexpected event query %d %+v", i, q)
				return
			}
			step := steps[i]
			if q.FromBlock != step.from || q.ToBlock != step.to || q.Cursor != step.cursor || q.Direction != step.direction || q.BlockHash != nil {
				t.Errorf("step %d got %+v, want %+v", i, q, step)
				return
			}
			if step.fail {
				body["error"] = protocolrpc.ProtocolRpcError{Code: -32103, Message: "interrupted"}
				break
			}
			p := protocolrpc.EventsPage{CompactVersion: 1, ChainID: d.ChainID, ProtocolAddress: d.Protocol.Address, Direction: q.Direction, Blocks: []protocolrpc.EventBlock{}}
			if step.end != 0 {
				p.Covered = &protocolrpc.EventsCoverage{From: step.from, Through: step.end, EndHash: header(step.end).Hash}
			}
			if step.next != "" {
				p.NextCursor = &step.next
			}
			body["result"] = p
		default:
			t.Error("unexpected call", req.Method)
		}
		json.NewEncoder(w).Encode(body)
	}))
	t.Cleanup(func() {
		srv.Close()
		if int(calls.Load()) != len(steps) {
			t.Errorf("made %d requests, expected %d", calls.Load(), len(steps))
		}
	})
	c, err := protocolrpc.NewProtocolRpcClient(srv.URL+"/v1", protocolrpc.ClientOptions{Deployment: &d})
	if err != nil {
		t.Fatal(err)
	}
	s.rpc = c.WithProvider(base)
	s.publicHistory, err = NewPublicHistory(PublicHistoryOptions{Mode: CompactHistory, Provider: base, Protocol: s.protocol, ProtocolRPC: s.rpc})
	if err != nil {
		t.Fatal(err)
	}
	return s, &indexed
}

func compactStatus(t *testing.T, s *WalletSession) WalletScanStatus {
	t.Helper()
	status, err := s.GetScanStatus(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return status
}

func TestCompactIndexedTargetSurvivesClippingAndRestart(t *testing.T) {
	ctx := context.Background()
	s, indexed := compactTipFixture(t, []compactTipStep{
		{from: 1, to: 10, direction: "backward"},
		{from: 1, to: 6, direction: "backward", end: 6},
		{from: 8, to: 10, direction: "forward"},
		{from: 7, to: 10, direction: "forward"},
		{from: 7, to: 10, direction: "forward", end: 8, next: "more"},
		{from: 7, to: 10, direction: "forward", cursor: "more", fail: true},
		{from: 9, to: 10, direction: "forward", end: 9},
		{from: 10, to: 10, direction: "forward"},
		{from: 10, to: 10, direction: "forward"},
		{from: 10, to: 10, direction: "forward", end: 10},
	})
	var committed []BlockRange
	scan := func(from, to uint64, fail bool) WalletScanStatus {
		t.Helper()
		o := ScanOptions{SkipStateRefresh: true, OnProgress: func(p HistoryProgress) {
			if p.Phase == "committed" {
				committed = append(committed, p.Range)
			}
		}}
		if from != 0 {
			o.FromBlock = &from
		}
		if to != 0 {
			o.ToBlock = &to
		}
		if _, err := s.ScanHistory(ctx, wallet.DeliveryDecryptorFuncs{}, o); (err != nil) != fail {
			t.Fatalf("expected failure=%v, got %v", fail, err)
		}
		got := compactStatus(t, s)
		if got.ChainHeight == nil || *got.ChainHeight != 10 || got.IndexedHeight == nil || *got.IndexedHeight != 10 {
			t.Fatalf("wrong observed heights %+v", got)
		}
		return got
	}
	check := func(got WalletScanStatus, tip uint64) {
		t.Helper()
		if got.FinalizedHeight != nil || got.Progress.Overall.TotalBlocks != 10 || got.IsSynced != (tip == 10) || got.ScanComplete != got.IsSynced {
			t.Fatalf("incorrect indexed completion at %d: %+v", tip, got)
		}
		if tip != 0 && (got.AccountThrough == nil || got.AccountThrough.Number != tip) {
			t.Fatalf("wrong coverage %+v", got)
		}
		if tip < 10 && got.NextAction != "update-head" {
			t.Fatal("missing tip work", got)
		}
		if tip == 10 && (got.NextAction != "none" || len(got.UnscannedRanges) != 0 || len(got.SuggestedScanRanges) != 0) {
			t.Fatalf("unfinished coverage %+v", got)
		}
	}
	check(scan(0, 0, false), 0)
	manual := scan(0, 6, false)
	check(manual, 0)
	if !reflect.DeepEqual(manual.UnscannedRanges, []BlockRange{{7, 10}}) {
		t.Fatalf("manual scan hid tail %+v", manual)
	}
	check(scan(8, 0, false), 0) // A non-adjacent empty reply proves nothing about height 7.
	check(scan(0, 10, false), 6)
	interrupted := scan(0, 0, true)
	check(interrupted, 0)
	if !reflect.DeepEqual(interrupted.UnscannedRanges, []BlockRange{{9, 10}}) {
		t.Fatalf("lost committed prefix %+v", interrupted)
	}
	check(scan(0, 0, false), 9)
	old := s.publicHistory.options
	var err error
	s.publicHistory, err = NewPublicHistory(old)
	if err != nil {
		t.Fatal(err)
	}
	check(compactStatus(t, s), 9)
	indexed.Store(12)
	check(scan(0, 0, false), 9)
	// Reopening with only private compact checkpoints must re-establish
	// the real endpoint, without fabricating any public coverage.
	old.Store = NewMemoryPublicHistoryStore(PublicRetention{})
	s.publicHistory, err = NewPublicHistory(old)
	if err != nil {
		t.Fatal(err)
	}
	check(compactStatus(t, s), 0)
	reopened := scan(0, 0, false)
	check(reopened, 9)
	if reopened.PublicThrough != nil {
		t.Fatal("empty tail manufactured public coverage")
	}
	check(scan(0, 0, false), 10)
	old.Store = NewMemoryPublicHistoryStore(PublicRetention{})
	s.publicHistory, err = NewPublicHistory(old)
	if err != nil {
		t.Fatal(err)
	}
	check(scan(0, 0, false), 10)
	if !reflect.DeepEqual(committed, []BlockRange{{1, 6}, {7, 8}, {9, 9}, {10, 10}}) {
		t.Fatal("lost or repeated ranges", committed)
	}
}

func TestCompactIndexedTipKeepsHistoricalGapsAndCredit(t *testing.T) {
	ctx := context.Background()
	s, _ := compactTipFixture(t, []compactTipStep{
		{from: 7, to: 10, direction: "backward", end: 8},
		{from: 9, to: 10, direction: "forward"},
		{from: 1, to: 6, direction: "backward", end: 6},
		{from: 9, to: 10, direction: "forward", end: 10},
	})
	scan := func(from *uint64) WalletScanStatus {
		t.Helper()
		if _, err := s.ScanHistory(ctx, wallet.DeliveryDecryptorFuncs{}, ScanOptions{FromBlock: from, SkipStateRefresh: true}); err != nil {
			t.Fatal(err)
		}
		return compactStatus(t, s)
	}
	from := uint64(7)
	got := scan(&from)
	if got.IsSynced || got.ScanComplete || got.NextAction != "update-head" || got.FinalizedHeight != nil ||
		!reflect.DeepEqual(got.UnscannedRanges, []BlockRange{{1, 6}, {9, 10}}) ||
		!reflect.DeepEqual(got.SuggestedScanRanges, []SuggestedScanRange{{BlockRange{9, 10}, "forward"}, {BlockRange{1, 6}, "backward"}}) ||
		got.Progress.Recent.Complete || got.Progress.Recovery.TotalBlocks != 6 || got.Progress.Overall.TotalBlocks != 10 {
		t.Fatalf("wrong historical gaps %+v", got)
	}
	if got = scan(nil); got.IsSynced || got.AccountThrough.Number != 8 {
		t.Fatalf("empty tail blocked backfill %+v", got)
	}
	if err := s.options.Store.Update(ctx, s.scope, func(v *WalletState) error {
		scheduleCreditReplay(&v.Scan, 7, 8)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	got = compactStatus(t, s)
	if got.ScanComplete || got.IsSynced || !got.CreditRecoveryPending || got.NextAction != "update-head" {
		t.Fatalf("pending replay hidden %+v", got)
	}
	if got = scan(nil); !got.IsSynced || got.CreditRecoveryPending || got.AccountThrough.Number != 10 {
		t.Fatalf("credit required unfinalized tail %+v", got)
	}
}

func TestCompactPublicTipAndOfflineCache(t *testing.T) {
	ctx := context.Background()
	s, _ := compactTipFixture(t, []compactTipStep{
		{from: 1, to: 10, direction: "backward", end: 8},
		{from: 9, to: 10, direction: "forward", end: 9},
	})
	if err := s.SynchronizeHistory(ctx, ScanOptions{}); err != nil {
		t.Fatal(err)
	}
	got := compactStatus(t, s)
	if got.FinalizedHeight != nil || got.IsSynced || got.AccountThrough != nil {
		t.Fatalf("public tip confused with private coverage %+v", got)
	}
	if _, err := s.ScanHistory(ctx, wallet.DeliveryDecryptorFuncs{}, ScanOptions{Offline: true}); err != nil {
		t.Fatal(err)
	}
	if got = compactStatus(t, s); got.IsSynced || got.AccountThrough.Number != 8 {
		t.Fatalf("offline scan hid the tail %+v", got)
	}
	if err := s.SynchronizeHistory(ctx, ScanOptions{}); err != nil {
		t.Fatal(err)
	}
	if got = compactStatus(t, s); got.IsSynced || got.NextAction != "update-head" || !reflect.DeepEqual(got.UnscannedRanges, []BlockRange{{9, 10}}) {
		t.Fatalf("new public delivery invisible %+v", got)
	}
	if _, err := s.ScanHistory(ctx, wallet.DeliveryDecryptorFuncs{}, ScanOptions{Offline: true}); err != nil {
		t.Fatal(err)
	}
	if got = compactStatus(t, s); got.IsSynced || got.AccountThrough.Number != 9 {
		t.Fatalf("cache did not advance %+v", got)
	}
	if err := s.publicHistory.rewindCanonicalHistory(ctx, 0); err != ErrPublicHistoryReorg {
		t.Fatal(err)
	}
	if got = compactStatus(t, s); !got.Invalidated || got.IsSynced || got.FinalizedHeight != nil || got.NextAction != "rebuild" {
		t.Fatalf("old tip survived rewind %+v", got)
	}
}

func TestCompactLaggingIndexDoesNotLowerProgress(t *testing.T) {
	s, indexed := compactTipFixture(t, []compactTipStep{
		{from: 1, to: 10, direction: "backward"},
		{from: 1, to: 8, direction: "backward", end: 7},
	})
	for _, idx := range []uint64{11, 8} {
		indexed.Store(idx)
		if _, err := s.ScanHistory(context.Background(), wallet.DeliveryDecryptorFuncs{}, ScanOptions{SkipStateRefresh: true}); err != nil {
			t.Fatal(err)
		}
	}
	got := compactStatus(t, s)
	if got.IsSynced || got.FinalizedHeight != nil || *got.IndexedHeight != 10 || got.AccountThrough.Number != 7 {
		t.Fatalf("incorrect progress during index lag %+v", got)
	}
}

func TestCompactStagedTipFreezesNaturalBound(t *testing.T) {
	ctx := context.Background()
	s, indexed := compactTipFixture(t, []compactTipStep{
		{from: 1, to: 8, direction: "backward", end: 7},
		{from: 8, to: 10, direction: "forward", end: 9},
	})
	indexed.Store(8)
	pending, err := s.Refresh(ctx, RefreshOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := compactStatus(t, s); got.FinalizedHeight != nil || got.IsSynced {
		t.Fatalf("unapplied page finalized %+v", got)
	}
	indexed.Store(10)
	if _, err = pending.Decrypt(ctx, wallet.DeliveryDecryptorFuncs{}); err != nil {
		t.Fatal(err)
	}
	if got := compactStatus(t, s); got.IsSynced || got.FinalizedHeight != nil || *got.IndexedHeight != 10 || got.AccountThrough.Number != 7 {
		t.Fatalf("frozen tip lost %+v", got)
	}
	if _, err = s.ScanHistory(ctx, wallet.DeliveryDecryptorFuncs{}, ScanOptions{SkipStateRefresh: true}); err != nil {
		t.Fatal(err)
	}
	if got := compactStatus(t, s); got.IsSynced || got.FinalizedHeight != nil || got.AccountThrough.Number != 9 {
		t.Fatalf("old bound blocked progress %+v", got)
	}
}

func TestCompactCoverageCannotInventMissingIndexHead(t *testing.T) {
	s, _ := compactTipFixture(t, nil)
	tip, chain := compactCheckpoint(s, 9), compactCheckpoint(s, 10)
	coverage := []CoverageRange{{1, tip}}
	public := PublicHistoryState{KnownHead: &chain, Coverage: coverage}
	account := WalletState{Scan: PrivateScanState{Compact: true, Coverage: coverage}}
	status := BuildScanStatus(1, account, public)
	if status.AccountThrough == nil || status.PublicThrough == nil || status.IndexedHeight != nil || status.Progress != nil ||
		status.IsSynced || status.ScanComplete || status.NextAction != "discover-head" || len(status.SuggestedScanRanges) != 0 {
		t.Fatalf("coverage fabricated an index target %+v", status)
	}
	account.Scan.Compact = false
	receipt := BuildScanStatus(1, account, public)
	if receipt.IndexedHeight == nil || *receipt.IndexedHeight != tip.Number || receipt.Progress == nil || receipt.Progress.Overall.TotalBlocks != chain.Number {
		t.Fatalf("receipt progress changed %+v", receipt)
	}
}

func TestCompactLaggingIndexAfterCacheLoss(t *testing.T) {
	ctx := t.Context()
	s, index := compactTipFixture(t, []compactTipStep{{from: 1, to: 10, direction: "backward", end: 8}})
	if _, err := s.ScanHistory(ctx, wallet.DeliveryDecryptorFuncs{}, ScanOptions{SkipStateRefresh: true}); err != nil {
		t.Fatal(err)
	}
	before := compactStatus(t, s)
	if before.IsSynced || before.IndexedHeight == nil || *before.IndexedHeight != 10 {
		t.Fatal(before)
	}
	var err error
	s.publicHistory, err = NewPublicHistory(PublicHistoryOptions{Mode: CompactHistory, Provider: s.options.Provider, Protocol: s.protocol, ProtocolRPC: s.rpc})
	if err != nil {
		t.Fatal(err)
	}
	index.Store(8)
	if _, err := s.ScanHistory(ctx, wallet.DeliveryDecryptorFuncs{}, ScanOptions{SkipStateRefresh: true}); err != nil {
		t.Fatal(err)
	}
	after := compactStatus(t, s)
	if after.IsSynced || after.IndexedHeight == nil || *after.IndexedHeight != 10 || !reflect.DeepEqual(after.UnscannedRanges, []BlockRange{{9, 10}}) {
		t.Fatal("hidden gap after cache loss")
	}
}

func TestCompactEmptyScanPersistsOnlyVerifiedTarget(t *testing.T) {
	ctx := t.Context()
	s, index := compactTipFixture(t, []compactTipStep{
		{from: 1, to: 10, direction: "backward"},
		{from: 1, to: 8, direction: "backward", end: 8},
	})
	if _, err := s.ScanHistory(ctx, wallet.DeliveryDecryptorFuncs{}, ScanOptions{SkipStateRefresh: true}); err != nil {
		t.Fatal(err)
	}
	v, err := s.options.Store.ReadSnapshot(ctx, s.scope)
	if err != nil || v.Scan.IndexedHead == nil || *v.Scan.IndexedHead != compactCheckpoint(s, 10) || len(v.Scan.Coverage) != 0 || v.ObservedThrough != nil {
		t.Fatal("empty response lost target or invented coverage", err)
	}
	s.publicHistory, err = NewPublicHistory(PublicHistoryOptions{Mode: CompactHistory, Provider: s.options.Provider, Protocol: s.protocol, ProtocolRPC: s.rpc})
	if err != nil {
		t.Fatal(err)
	}
	index.Store(8)
	if _, err = s.ScanHistory(ctx, wallet.DeliveryDecryptorFuncs{}, ScanOptions{SkipStateRefresh: true}); err != nil {
		t.Fatal(err)
	}
	v, err = s.options.Store.ReadSnapshot(ctx, s.scope)
	if err != nil || v.Scan.IndexedHead == nil || *v.Scan.IndexedHead != compactCheckpoint(s, 10) || v.DiscoveryThrough == nil || v.DiscoveryThrough.Number != 8 || compactStatus(t, s).IsSynced {
		t.Fatal("lower endpoint overwrote verified target", err)
	}
}

func TestCompactForkCanReplaceUncoveredTarget(t *testing.T) {
	ctx := t.Context()
	s, index := compactTipFixture(t, []compactTipStep{{from: 8, to: 8, direction: "forward", end: 8}})
	stable, old := compactCheckpoint(s, 7), compactCheckpoint(s, 10)
	old.Hash[0] ^= 1
	index.Store(8)
	if err := s.options.Store.Update(ctx, s.scope, func(v *WalletState) error {
		v.Scan = PrivateScanState{Compact: true, IndexedHead: &old, VerifiedFinalizedHead: &stable, Coverage: []CoverageRange{{1, stable}}}
		v.DiscoveryThrough = &stable
		v.ObservedThrough = &stable
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ScanHistory(ctx, wallet.DeliveryDecryptorFuncs{}, ScanOptions{SkipStateRefresh: true}); err != nil {
		t.Fatal(err)
	}
	if status := compactStatus(t, s); !status.IsSynced || status.IndexedHeight == nil || *status.IndexedHeight != 8 {
		t.Fatal("disproved higher target survived fork", status)
	}
}

func TestCompactRejectsNewFinalityFromDifferentBranch(t *testing.T) {
	ctx := t.Context()
	s, _ := compactTipFixture(t, nil)
	h := s.publicHistory
	old := compactCheckpoint(s, 10)
	if err := PutPublicPage(ctx, h.Store(), h.Key(), PublicPage{Range: BlockRange{1, 10}, Block: old}, 0); err != nil {
		t.Fatal(err)
	}
	before, err := h.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	candidate := old
	candidate.Hash[0] ^= 1
	if err = h.observeCompactHeads(ctx, &candidate, &candidate, &candidate); err != ErrPublicHistoryReorg {
		t.Fatal("mixed branches accepted", err)
	}
	after, err := h.Snapshot(ctx)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatal("mismatched finality changed public snapshot", err)
	}
	if err = h.observeCompactHeads(ctx, &old, &old, &old); err != nil {
		t.Fatal("same-branch finality rejected", err)
	}
}
