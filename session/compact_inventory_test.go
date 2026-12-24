package session

import (
	"context"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/invisi-labs/invisi-sdk-go/credit"
	"github.com/invisi-labs/invisi-sdk-go/protocol/receipts"
	protocolrpc "github.com/invisi-labs/invisi-sdk-go/rpc"
	"github.com/invisi-labs/invisi-sdk-go/sdk"
	creditsession "github.com/invisi-labs/invisi-sdk-go/session/credit"
	"github.com/invisi-labs/invisi-sdk-go/wallet"
)

type inventoryChain struct {
	sessionProvider
	calls atomic.Int32
	spent atomic.Bool
}

func (p *inventoryChain) CallContract(ctx context.Context, msg ethereum.CallMsg, n *big.Int) ([]byte, error) {
	if len(msg.Data) == 36 {
		p.calls.Add(1)
		if p.spent.Load() {
			return big.NewInt(1).FillBytes(make([]byte, 32)), nil
		}
	}
	return p.sessionProvider.CallContract(ctx, msg, n)
}

func inventoryFixture(t *testing.T) (*WalletSession, *inventoryChain, WalletState, common.Hash) {
	var provider *inventoryChain
	s, _, _ := testSessionWithClients(t, nil, func(p sessionProvider) sdk.Provider { provider = &inventoryChain{sessionProvider: p}; return provider })
	v, err := s.options.Store.ReadSnapshot(context.Background(), s.scope)
	if err != nil {
		t.Fatal(err)
	}
	v.Scan.Compact = true
	v.Scan.Inventory = &CompactInventory{Audit: *v.ObservedThrough}
	v.CheckedThrough = v.ObservedThrough
	provider.calls.Store(0)
	for k, n := range v.Notes {
		n.CheckedThrough = v.CheckedThrough
		v.Notes[k] = n
		return s, provider, v, k
	}
	t.Fatal("missing fixture note")
	return nil, nil, WalletState{}, common.Hash{}
}

func TestInventorySpendAndBackwardDiscovery(t *testing.T) {
	s, p, base, key := inventoryFixture(t)
	head := *base.ObservedThrough
	nf := base.Notes[key].Nullifier
	page := PublicPage{Block: head, Range: BlockRange{10, 10}, Transactions: []PublicTransaction{{Batch: receipts.Batch{Nullifiers: []common.Hash{nf}}}}}
	ctx := context.Background()
	next, _ := CloneState(base)
	if err := s.checkCompactInventory(ctx, base, &next, page, head); err == nil {
		t.Fatal("accepted contradictory live read")
	}
	p.spent.Store(true)
	next, _ = CloneState(base)
	if err := s.checkCompactInventory(ctx, base, &next, page, head); err != nil || !next.Notes[key].Spent {
		t.Fatal("spent note still available", err)
	}
	note := base.Notes[key]
	delete(base.Notes, key)
	next, _ = CloneState(base)
	if err := s.checkCompactInventory(ctx, base, &next, page, head); err != nil {
		t.Fatal(err)
	}
	restored, err := CloneState(next)
	if err != nil || len(restored.Scan.Inventory.Unmatched) != 1 {
		t.Fatal("lost reverse hint", err)
	}
	back, _ := CloneState(restored)
	back.Notes[key] = note
	page.Transactions = nil
	p.spent.Store(false)
	if err = s.checkCompactInventory(ctx, restored, &back, page, head); err == nil {
		t.Fatal("accepted reverse disagreement")
	}
	p.spent.Store(true)
	back, _ = CloneState(restored)
	back.Notes[key] = note
	if err = s.checkCompactInventory(ctx, restored, &back, page, head); err != nil || !back.Notes[key].Spent || len(back.Scan.Inventory.Unmatched) != 0 {
		t.Fatal("reverse scan lost consumption", err)
	}
}

func TestInventoryProjectionBoundaries(t *testing.T) {
	_, _, base, key := inventoryFixture(t)
	head := *base.CheckedThrough
	head.Number += 2
	head.Timestamp += 299
	page := PublicPage{Block: head, Range: BlockRange{11, 12}}
	if !canProject(base, page, head) {
		t.Fatal("contiguous extension refused")
	}
	for name, mutate := range map[string]func(*WalletState, *PublicPage){
		"gap":         func(_ *WalletState, p *PublicPage) { p.Range.FromBlock++ },
		"clipped":     func(_ *WalletState, p *PublicPage) { p.Range.ToBlock-- },
		"hash":        func(_ *WalletState, p *PublicPage) { p.Block.Hash[0] ^= 1 },
		"audit":       func(v *WalletState, _ *PublicPage) { v.Scan.Inventory.Audit.Timestamp-- },
		"reset":       func(v *WalletState, _ *PublicPage) { v.Scan.Inventory = nil },
		"reorg":       func(v *WalletState, _ *PublicPage) { v.Invalidated = true },
		"reservation": func(v *WalletState, _ *PublicPage) { n := v.Notes[key]; n.ReservedBy = "intent"; v.Notes[key] = n },
		"unresolved failure": func(v *WalletState, _ *PublicPage) {
			v.Operations["pending"] = OperationRecord{Status: "failed", Externalized: true}
		},
		"audit fork": func(v *WalletState, _ *PublicPage) { v.Scan.Inventory.Audit.Hash[0] ^= 1 },
		"uncertain": func(v *WalletState, _ *PublicPage) {
			v.Operations["intent"] = OperationRecord{Status: "uncertain", Externalized: true}
		},
	} {
		t.Run(name, func(t *testing.T) {
			v, _ := CloneState(base)
			q := page
			mutate(&v, &q)
			if canProject(v, q, head) {
				t.Fatal("unsafe projection")
			}
		})
	}
}

func TestCompactInventoryScanReadsOnceAcrossEmptyExtension(t *testing.T) {
	s, p, _, key := inventoryFixture(t)
	ctx := context.Background()
	deployment := s.protocol.Deployment()
	var height atomic.Uint64
	height.Store(10)
	var pages atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     uint64
			Method string
			Params []json.RawMessage
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		var result any
		switch req.Method {
		case "invisi_getStatus":
			n := height.Load()
			h := fixtureHeader(n, 100)
			result = map[string]any{"apiVersion": "v1", "protocolVersion": "1", "deployment": deployment, "indexedHead": protocolrpc.CanonicalBlock{Number: n, Hash: h.Hash(), ParentHash: h.ParentHash, Timestamp: h.Time}}
		case "invisi_getEvents":
			pages.Add(1)
			var q protocolrpc.EventsRequest
			if err := json.Unmarshal(req.Params[0], &q); err != nil {
				t.Error(err)
				return
			}
			result = protocolrpc.EventsPage{CompactVersion: 1, ChainID: deployment.ChainID, ProtocolAddress: deployment.Protocol.Address, Direction: q.Direction, Blocks: []protocolrpc.EventBlock{}, Covered: &protocolrpc.EventsCoverage{From: q.FromBlock, Through: q.ToBlock, EndHash: fixtureHeader(q.ToBlock, 100).Hash()}}
		default:
			t.Error("unexpected request", req.Method)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	defer server.Close()
	rpc, err := protocolrpc.NewProtocolRpcClient(server.URL+"/v1", protocolrpc.ClientOptions{Deployment: &deployment})
	if err != nil {
		t.Fatal(err)
	}
	s.rpc = rpc.WithProvider(p)
	s.publicHistory, err = NewPublicHistory(PublicHistoryOptions{Mode: CompactHistory, Provider: p, Protocol: s.protocol, ProtocolRPC: s.rpc})
	if err != nil {
		t.Fatal(err)
	}
	for i, h := range []uint64{10, 11, 11, 12} {
		height.Store(h)
		p.head = fixtureHeader(h, 100)
		if i == 3 {
			if err = s.options.Store.Update(ctx, s.scope, func(v *WalletState) error { v.Scan.Inventory = nil; return nil }); err != nil {
				t.Fatal(err)
			}
			p.spent.Store(true)
		}
		if _, err = s.ScanHistory(ctx, wallet.DeliveryDecryptorFuncs{}, ScanOptions{InventoryOnly: true}); err != nil {
			t.Fatalf("round %d: %v", i, err)
		}
		state, err := s.options.Store.ReadSnapshot(ctx, s.scope)
		if err != nil || state.Scan.Inventory == nil || state.Notes[key].Spent != (i == 3) || state.CheckedThrough.Number != h || state.PreparationSnapshot != nil {
			t.Fatal("invalid inventory", i, err)
		}
		if p.calls.Load() != []int32{1, 1, 1, 2}[i] {
			t.Fatal("unexpected read count", i, p.calls.Load())
		}
	}
	status, err := s.GetScanStatus(ctx)
	if err != nil || !status.IsSynced || len(status.UnscannedRanges) != 0 || pages.Load() != 3 {
		t.Fatal("incorrect coverage", status, err, pages.Load())
	}
}

func TestInventoryCreditRevocationRechecksBothRoles(t *testing.T) {
	s, _, base, _ := inventoryFixture(t)
	p := &independentStateProvider{Provider: s.options.Provider}
	s.options.Provider = p
	p.revoked.Store(true)
	head := *base.CheckedThrough
	for _, role := range []credit.Role{credit.Owner, credit.Spender} {
		g := creditsession.StoredState{Nullifier: common.HexToHash("0x42"), Role: role, Delivery: credit.DeliveryState{State: syncGrantState()}}
		if err := g.SetGrantStatus(1, &head); err != nil {
			t.Fatal(err)
		}
		base.PostpaidCredit.Grants[creditsession.GrantKey(g.Commitment, role)] = g
	}
	page := PublicPage{Block: head, Range: BlockRange{10, 10}, Transactions: []PublicTransaction{{Batch: receipts.Batch{Events: []receipts.Event{{Name: "CreditRevoked"}}}}}}
	next, _ := CloneState(base)
	if err := s.checkCompactInventory(t.Context(), base, &next, page, head); err != nil {
		t.Fatal(err)
	}
	if len(next.PostpaidCredit.Grants) != 2 || p.calls.Load() != 2 {
		t.Fatal("did not coalesce grant reads", p.calls.Load())
	}
	for _, g := range next.PostpaidCredit.Grants {
		if !g.Revoked {
			t.Fatal("missing revocation", g.Role)
		}
	}
}

func TestInventoryJoinedRecoveryPreservesEachHole(t *testing.T) {
	var ranges []CoverageRange
	var txs []PublicTransaction
	for i := uint64(1); i <= 300; i++ {
		if i%2 == 0 {
			ranges = append(ranges, CoverageRange{i, protocolrpc.CanonicalBlock{Number: i}})
		}
		txs = append(txs, PublicTransaction{Batch: receipts.Batch{Block: receipts.Block{Number: i}}})
	}
	var got []BlockRange
	for q, d := range joinRecoveryWindows(historyWindows(ranges, nil, 1, 303, 1000000, CompactHistory, false), 1000000) {
		if (len(got) == 0) != (d == "forward") {
			t.Fatal("wrong direction", d)
		}
		got = append(got, q)
	}
	if len(got) != 2 || got[0] != (BlockRange{301, 303}) || got[1] != (BlockRange{1, 299}) {
		t.Fatal("incorrect windows", got)
	}
	filtered := unscannedTransactions(txs, ranges)
	if len(filtered) != 150 || len(unscannedTransactions(txs, nil)) != 300 {
		t.Fatal("account coverage leaked")
	}
	for i, tx := range filtered {
		if tx.block().Number != uint64(i*2+1) || txs[i].block().Number != uint64(i+1) {
			t.Fatal("lost transaction or altered shared page")
		}
	}
	for q := range joinRecoveryWindows(historyWindows(ranges, nil, 1, 300, 64, CompactHistory, false), 64) {
		if q.ToBlock-q.FromBlock >= 64 {
			t.Fatal("span exceeded", q)
		}
	}
}

func TestInventoryAuditAndUncertainHold(t *testing.T) {
	s, p, base, key := inventoryFixture(t)
	head := *base.CheckedThrough
	page := PublicPage{Range: BlockRange{10, 10}, Block: head}
	p.spent.Store(true)
	base.Scan.Inventory.Audit.Timestamp = 0
	head.Timestamp = inventoryAuditSeconds
	page.Block = head
	// Test the exact threshold separately from the provider's immutable header.
	prior := base
	prior.CheckedThrough = &head
	prior.ObservedThrough = &head
	if canProject(prior, page, head) {
		t.Fatal("audit deadline skipped")
	}
	head = *base.CheckedThrough
	page.Block = head
	n := base.Notes[key]
	n.ReservedBy = "payment"
	base.Notes[key] = n
	base.Operations["payment"] = OperationRecord{ID: "payment", Status: "uncertain", Externalized: true, Inputs: []common.Hash{key}}
	next, _ := CloneState(base)
	if err := s.checkCompactInventory(t.Context(), base, &next, page, head); err != nil {
		t.Fatal(err)
	}
	if !next.Notes[key].Spent || next.Notes[key].ReservedBy != "payment" || next.Operations["payment"].Status != "uncertain" {
		t.Fatal("changed payment or missed spend")
	}
}

func TestInventoryDeadlineRepairsUnreportedSpend(t *testing.T) {
	s, p, base, key := inventoryFixture(t)
	head := *base.CheckedThrough
	head.Number = 11
	h := fixtureHeader(11, 100)
	h.Time = 400
	p.head = h
	head.Timestamp = h.Time
	head.Hash = h.Hash()
	head.ParentHash = h.ParentHash
	// Keep height 10 on the original branch when advancing the clock.
	s.options.Provider = inventoryTimeProvider{p}
	page := PublicPage{Block: head, Range: BlockRange{11, 11}}
	p.spent.Store(true)
	next, _ := CloneState(base)
	if err := s.checkCompactInventory(t.Context(), base, &next, page, head); err != nil || !next.Notes[key].Spent || next.Scan.Inventory.Audit != head || p.calls.Load() != 1 {
		t.Fatal("audit missed spend", err)
	}
}

type inventoryTimeProvider struct{ *inventoryChain }

func (p inventoryTimeProvider) HeaderByNumber(ctx context.Context, n *big.Int) (*types.Header, error) {
	if n != nil && n.Uint64() == 10 {
		return fixtureHeader(10, 100), nil
	}
	return p.inventoryChain.HeaderByNumber(ctx, n)
}

func TestInventoryJoinedRecoveryOnlyCommitsCoveredBlocks(t *testing.T) {
	s, _ := compactTipFixture(t, []compactTipStep{
		{from: 1, to: 9, direction: "backward", end: 6},
		{from: 7, to: 9, direction: "backward", fail: true},
		{from: 7, to: 9, direction: "backward", end: 9},
	})
	if err := s.options.Store.Update(t.Context(), s.scope, func(v *WalletState) error {
		v.Scan.Compact = true
		for _, n := range []uint64{2, 4, 6, 8, 10} {
			v.Scan.Coverage = append(v.Scan.Coverage, CoverageRange{n, compactCheckpoint(s, n)})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		_, err := s.ScanHistory(t.Context(), wallet.DeliveryDecryptorFuncs{}, ScanOptions{InventoryOnly: true})
		if (err != nil) != (i == 1) {
			t.Fatal("unexpected result", i, err)
		}
		status := compactStatus(t, s)
		gaps := status.UnscannedRanges
		if i < 2 && (status.IsSynced || len(gaps) != 2 || gaps[0] != (BlockRange{7, 7}) || gaps[1] != (BlockRange{9, 9})) {
			t.Fatal("lost missing blocks", gaps)
		}
		if i == 2 && (!status.IsSynced || len(gaps) != 0) {
			t.Fatal("recovery incomplete", gaps)
		}
	}
}

func TestInventoryProjectedBalanceCannotAuthorizeConsumedInput(t *testing.T) {
	ctx := t.Context()
	s, token, _ := testSession(t, 2000000000)
	p := &independentStateProvider{Provider: s.options.Provider}
	s.options.Provider = p
	s.rpc = s.rpc.WithProvider(p)
	if err := s.RefreshStateWithOptions(ctx, StateRefreshOptions{InventoryOnly: true}); err != nil {
		t.Fatal(err)
	}
	var err error
	s.publicHistory, err = NewPublicHistory(PublicHistoryOptions{Mode: CompactHistory, Protocol: s.protocol, Provider: p, ProtocolRPC: s.rpc})
	if err != nil {
		t.Fatal(err)
	}
	state, err := s.options.Store.ReadSnapshot(ctx, s.scope)
	if err != nil {
		t.Fatal(err)
	}
	state.Scan.Compact = true
	state.Scan.Inventory = &CompactInventory{Audit: *state.CheckedThrough}
	next, err := CloneState(state)
	if err != nil {
		t.Fatal(err)
	}
	p.spent.Store(true)
	page := PublicPage{Range: BlockRange{10, 10}, Block: *state.CheckedThrough}
	if err := s.checkCompactInventory(ctx, state, &next, page, page.Block); err != nil {
		t.Fatal(err)
	}
	if err := s.commitPrivateBatch(ctx, state.Scan.Generation, state.Revision, next); err != nil {
		t.Fatal(err)
	}
	funds, err := s.GetFundsStatus(ctx, token)
	if err != nil || !funds.AreFundsSpendable || !funds.RequiresPreparationValidation {
		t.Fatal("missing projection", funds, err)
	}
	addr, _ := s.wallet.GetAddress()
	_, err = s.PrepareTransfer(ctx, sdk.TransferPreparation{TokenAddress: token, Outputs: testOutputs(s, []testPaymentOutput{{To: addr, Amount: big.NewInt(30)}})})
	if err == nil || !strings.Contains(err.Error(), "consumed") {
		t.Fatal("live preparation did not reject spent input", err)
	}
	after, err := s.options.Store.ReadSnapshot(ctx, s.scope)
	if err != nil || len(after.Operations) != 0 || !inventoryQuiet(after) {
		t.Fatal("failed preparation left a payment", err)
	}
}
