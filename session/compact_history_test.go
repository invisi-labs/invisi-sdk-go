package session

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/invisi-labs/invisi-sdk-go/internal/transaction"
	"github.com/invisi-labs/invisi-sdk-go/primitives"
	"github.com/invisi-labs/invisi-sdk-go/protocol/receipts"
	protocolrpc "github.com/invisi-labs/invisi-sdk-go/rpc"
	"github.com/invisi-labs/invisi-sdk-go/sdk"
	"github.com/invisi-labs/invisi-sdk-go/wallet"
)

// Build wire arguments from the same encrypted Note and Credit fixtures
// exercised by the independent receipt tests.
func compactFixture(t *testing.T, block protocolrpc.CanonicalBlock, receipt *types.Receipt) protocolrpc.EventsPage {
	t.Helper()
	decoder, err := receipts.NewDecoder()
	if err != nil {
		t.Fatal(err)
	}
	var logs []types.Log
	for _, l := range receipt.Logs {
		logs = append(logs, *l)
	}
	batch, err := decoder.Decode(receipts.Block{Number: block.Number, Hash: block.Hash, ParentHash: block.ParentHash, Timestamp: block.Timestamp}, logs)
	if err != nil {
		t.Fatal(err)
	}
	var decimal func(any) any
	decimal = func(v any) any {
		switch x := v.(type) {
		case json.Number:
			return x.String()
		case map[string]any:
			for k, value := range x {
				x[k] = decimal(value)
			}
		case []any:
			for i, value := range x {
				x[i] = decimal(value)
			}
		}
		return v
	}
	core := logs[0].Address
	tx := protocolrpc.EventTransaction{TxHash: receipt.TxHash}
	for _, event := range batch.Events {
		d := json.NewDecoder(bytes.NewReader(event.Data))
		d.UseNumber()
		var v any
		if err = d.Decode(&v); err != nil {
			t.Fatal(err)
		}
		args, err := json.Marshal(decimal(v))
		if err != nil {
			t.Fatal(err)
		}
		tx.Changes = append(tx.Changes, protocolrpc.EventChange{LogIndex: event.LogIndex, Emitter: core, Name: event.Name, Args: args})
	}
	b := protocolrpc.EventBlock{Height: block.Number, Hash: block.Hash, ParentHash: block.ParentHash, Timestamp: block.Timestamp, Parts: 1, Transactions: []protocolrpc.EventTransaction{tx}}
	return protocolrpc.EventsPage{CompactVersion: 1, ChainID: "31337", ProtocolAddress: core, Direction: "forward", Covered: &protocolrpc.EventsCoverage{From: block.Number, Through: block.Number, EndHash: block.Hash}, Blocks: []protocolrpc.EventBlock{b}}
}

func TestCompactWalletLocalDiscoveryAndMembership(t *testing.T) {
	ctx := context.Background()
	s, n, p := publicNoteFixture(t)
	base := s.options.Provider.(sessionProvider)
	originalKey := s.publicHistory.Key()
	tx := p.Transactions[0]
	output := tx.Batch.Outputs[0]
	tx.Receipt.Logs = unifiedNoteLogs(t, s.scope.ProtocolAddress, tx.Receipt.TxHash, p.Block.Hash, output.Token, n.Commitment, output.Ciphertext, output.Clue)
	page := compactFixture(t, p.Block, tx.Receipt)
	var receiptCalls, eventCalls, proofCalls atomic.Int32
	var corrupt atomic.Bool
	provider := countingReceiptProvider{base, tx.Receipt, &receiptCalls}
	deployment := s.protocol.Deployment()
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
			result = map[string]any{"apiVersion": "v1", "protocolVersion": "1", "deployment": deployment, "indexedHead": p.Block}
		case "invisi_getEvents":
			eventCalls.Add(1)
			if string(req.Params[0]) != `{"fromBlock":10,"toBlock":10,"direction":"forward"}` {
				t.Errorf("unexpected discovery fields %s", req.Params[0])
			}
			result = page
		case "invisi_getRoots", "invisi_getMembership":
			result = retainedNoteFixture(base, p.Block, req.Method, req.Params)
			if req.Method == "invisi_getMembership" {
				proofCalls.Add(1)
				if corrupt.Load() {
					result.(map[string]any)["siblings"].([]common.Hash)[0] = common.Hash{1}
				}
			}
		default:
			t.Error("unexpected compact RPC", req.Method)
		}
		json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	defer server.Close()
	rpc, err := protocolrpc.NewProtocolRpcClient(server.URL+"/v1", protocolrpc.ClientOptions{Deployment: &deployment})
	if err != nil {
		t.Fatal(err)
	}
	s.options.Provider = provider
	s.rpc = rpc.WithProvider(provider)
	s.publicHistory, err = NewPublicHistory(PublicHistoryOptions{Mode: CompactHistory, Protocol: s.protocol, Provider: provider, ProtocolRPC: s.rpc})
	if err != nil || s.publicHistory.Key() == originalKey {
		t.Fatal("receipt history cache not isolated", err)
	}
	from := p.Block.Number
	if err = s.SynchronizeHistory(ctx, ScanOptions{FromBlock: &from}); err != nil {
		t.Fatal(err)
	}
	if eventCalls.Load() != 1 || proofCalls.Load() != 0 || receiptCalls.Load() != 0 {
		t.Fatal("public scan read a proof or receipt")
	}
	retained, err := s.publicHistory.Page(ctx, BlockRange{from, from}, true)
	if err != nil || len(retained.Transactions) != 1 || retained.Transactions[0].Receipt != nil || retained.Transactions[0].PositionValidated {
		t.Fatal("incorrect compact trust", err)
	}
	other := *s
	other.options.Store = NewMemoryWalletStore()
	other.wallet, err = localTestWallet("0x" + strings.Repeat("0", 63) + "2")
	if err != nil {
		t.Fatal(err)
	}
	other.scope.OwnerAddress = other.wallet.OwnerAddress()
	if res, err := other.ScanHistory(ctx, testDeliveryDecryptor(&other), ScanOptions{FromBlock: &from, Offline: true}); err != nil || res.AddedNotes != 0 || proofCalls.Load() != 0 {
		t.Fatal("unrelated delivery", res, err)
	}
	if _, err = s.ScanHistory(ctx, testDeliveryDecryptor(s), ScanOptions{FromBlock: &from, Offline: true}); !errors.Is(err, ErrOnlineMembershipRequired) || proofCalls.Load() != 0 {
		t.Fatal("unverified offline ownership", err)
	}
	corrupt.Store(true)
	if res, err := s.ScanHistory(ctx, testDeliveryDecryptor(s), ScanOptions{FromBlock: &from, SkipStateRefresh: true}); err == nil || res.AddedNotes != 0 {
		t.Fatal("invalid membership accepted")
	}
	state, err := s.options.Store.ReadSnapshot(ctx, s.scope)
	if err != nil || len(state.Notes) != 0 || len(state.Scan.Coverage) != 0 {
		t.Fatal("proof error advanced inventory", err)
	}
	corrupt.Store(false)
	res, err := s.ScanHistory(ctx, testDeliveryDecryptor(s), ScanOptions{FromBlock: &from, SkipStateRefresh: true})
	if err != nil || res.AddedNotes != 1 || res.Block == nil || *res.Block != p.Block {
		t.Fatal(res, err)
	}
	if eventCalls.Load() != 1 || receiptCalls.Load() != 0 || proofCalls.Load() != 2 {
		t.Fatal("unexpected discovery or proof reads", eventCalls.Load(), receiptCalls.Load(), proofCalls.Load())
	}
	funds, err := s.GetFundsStatus(ctx, output.Token)
	if err != nil || funds.AreFundsSpendable {
		t.Fatal("membership alone made funds spendable", err)
	}
	if err = s.RefreshStateWithOptions(ctx, StateRefreshOptions{InventoryOnly: true}); err != nil {
		t.Fatal(err)
	}
	funds, err = s.GetFundsStatus(ctx, output.Token)
	if err != nil || !funds.AreFundsSpendable || !funds.RequiresPreparationValidation {
		t.Fatal("missing fresh spend checks", err)
	}
}

func TestTrustedCompactMillionHeightRecoveryAndClippedTail(t *testing.T) {
	ctx := context.Background()
	s, _, _ := testSession(t)
	deployment := s.protocol.Deployment()
	const height = 2_000_004
	header := func(n uint64) *types.Header {
		return &types.Header{Number: new(big.Int).SetUint64(n), Difficulty: new(big.Int), Time: n}
	}
	head := protocolrpc.CanonicalBlock{Number: height, Hash: header(height).Hash(), Timestamp: height}
	var requests, reads atomic.Int32
	expected := []protocolrpc.EventsRequest{
		{FromBlock: 1_000_005, ToBlock: height, Direction: "backward"},
		{FromBlock: 5, ToBlock: 1_000_004, Direction: "backward"},
		{FromBlock: 1, ToBlock: 4, Direction: "backward"},
		{FromBlock: 2_000_002, ToBlock: height, Direction: "forward"},
		{FromBlock: 2_000_002, ToBlock: height, Direction: "forward"},
	}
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
		claims := map[string]any{"apiVersion": "v1", "protocolVersion": "1", "deployment": deployment}
		var result any = claims
		switch req.Method {
		case "invisi_getStatus":
			claims["indexedHead"] = head
		case "invisi_readChainState":
			var q struct{ Kind, Block string }
			if json.Unmarshal(req.Params[0], &q) != nil || q.Kind != "header" || reads.Add(1) > 80 {
				t.Errorf("unexpected chain read %+v", q)
				return
			}
			n := uint64(height)
			if q.Block != "latest" {
				num, ok := new(big.Int).SetString(q.Block, 0)
				if !ok {
					t.Errorf("bad block %s", q.Block)
					return
				}
				n = num.Uint64()
			}
			h := header(n)
			claims["header"] = h
			claims["headerHash"] = h.Hash()
		case "invisi_getEvents":
			i := int(requests.Add(1)) - 1
			var q protocolrpc.EventsRequest
			if json.Unmarshal(req.Params[0], &q) != nil || i >= len(expected) || !reflect.DeepEqual(q, expected[i]) {
				t.Errorf("unexpected compact query %d %+v", i, q)
				return
			}
			end := q.ToBlock
			if i == 0 {
				end -= 3
			}
			p := protocolrpc.EventsPage{CompactVersion: 1, ChainID: deployment.ChainID, ProtocolAddress: deployment.Protocol.Address,
				Direction: q.Direction, Blocks: []protocolrpc.EventBlock{}}
			if i != 3 {
				p.Covered = &protocolrpc.EventsCoverage{From: q.FromBlock, Through: end, EndHash: header(end).Hash()}
			}
			result = p
		default:
			t.Error("unexpected RPC", req.Method)
		}
		json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	defer server.Close()
	rpc, err := protocolrpc.NewProtocolRpcClient(server.URL+"/v1", protocolrpc.ClientOptions{Deployment: &deployment})
	if err != nil {
		t.Fatal(err)
	}
	provider, err := protocolrpc.NewTrustedProvider(rpc, s.protocol.Context())
	if err != nil {
		t.Fatal(err)
	}
	s.options.Provider = provider
	s.rpc = rpc.WithProvider(provider)
	s.options.Store = NewMemoryWalletStore()
	s.publicHistory, err = NewPublicHistory(PublicHistoryOptions{Protocol: s.protocol, Provider: provider, ProtocolRPC: s.rpc})
	if err != nil || s.publicHistory.options.Mode != CompactHistory {
		t.Fatal("wrong trusted default", err)
	}
	var committed []BlockRange
	requested := uint64(height + 5)
	options := ScanOptions{ToBlock: &requested, SkipStateRefresh: true, PageSize: 2, OnProgress: func(p HistoryProgress) {
		if p.Phase == "committed" {
			committed = append(committed, p.Range)
		}
	}}
	for i := range 3 {
		res, err := s.ScanHistory(ctx, wallet.DeliveryDecryptorFuncs{}, options)
		if err != nil {
			t.Fatal(err)
		}
		status, err := s.GetScanStatus(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 && (res.Block == nil || res.Block.Number != height-3) || i == 1 && res.Block != nil {
			t.Fatalf("wrong latest committed block %+v", res.Block)
		}
		if i < 2 {
			if len(committed) != 3 || status.IsSynced || !reflect.DeepEqual(status.UnscannedRanges, []BlockRange{{height - 2, height}}) || len(status.SuggestedScanRanges) != 1 ||
				status.NextAction != "update-head" || status.FinalizedHeight != nil ||
				*status.ChainHeight != height || *status.IndexedHeight != height || status.Progress.Recent.Complete ||
				!status.Progress.Recovery.Complete || status.Progress.Overall.Complete || status.Progress.Overall.TotalBlocks != height ||
				status.Progress.Overall.ScannedBlocks != height-3 || status.AccountThrough == nil || status.AccountThrough.Number != height-3 {
				t.Fatalf("incorrect indexed progress after %d %+v %+v", i, status, committed)
			}
		} else if len(committed) != 4 || !status.IsSynced || status.FinalizedHeight != nil || requests.Load() != 5 || reads.Load() > 50 {
			t.Fatal("unexpected coverage or network cost", status, requests.Load(), reads.Load())
		}
	}
	audit, err := NewPublicHistory(PublicHistoryOptions{Protocol: s.protocol, Provider: provider, ProtocolRPC: s.rpc, Mode: ReceiptHistory})
	if err != nil || audit.Key() == s.publicHistory.Key() {
		t.Fatal("receipt audit opt-in lost", err)
	}
	s.publicHistory = audit
	status, err := s.GetScanStatus(ctx)
	if err != nil || !status.Invalidated || status.IsSynced {
		t.Fatal("compact private coverage satisfied a receipt audit", err)
	}
}

func TestCompactWalletDoesNotAdvancePartialOrFailedCoverage(t *testing.T) {
	for _, failure := range []string{"anchor", "cursor", "remote", "cancel", "stage"} {
		t.Run(failure, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			s, _, _ := testSession(t)
			s.options.Store = NewMemoryWalletStore()
			dep := s.protocol.Deployment()
			provider := s.options.Provider.(sessionProvider)
			header := func(n uint64) protocolrpc.CanonicalBlock {
				h := fixtureHeader(n, provider.head.Time)
				return protocolrpc.CanonicalBlock{Number: n, Hash: h.Hash(), ParentHash: h.ParentHash, Timestamp: h.Time}
			}
			var requests atomic.Int32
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
					body["result"] = map[string]any{"apiVersion": "v1", "protocolVersion": "1", "deployment": dep, "indexedHead": header(10)}
				case "invisi_getEvents":
					var q protocolrpc.EventsRequest
					if err := json.Unmarshal(req.Params[0], &q); err != nil {
						t.Error(err)
						return
					}
					n := requests.Add(1)
					if n == 2 && failure == "stage" {
						if q.FromBlock != 1 || q.ToBlock != 5 || q.Direction != "backward" || q.Cursor != "" {
							t.Errorf("unexpected remaining range %+v", q)
						}
						body["error"] = protocolrpc.ProtocolRpcError{Code: -32103, Message: "too large"}
						break
					}
					if n > 2 || q.FromBlock != 1 || q.ToBlock != 10 || q.Direction != "backward" {
						t.Errorf("unexpected compact request %+v", q)
						return
					}
					token := "opaque"
					block := header(5)
					change := protocolrpc.EventChange{Name: "TreeCreated", Emitter: s.scope.ProtocolAddress, Args: json.RawMessage(`{"treeId":"1"}`)}
					tx := protocolrpc.EventTransaction{TxHash: common.Hash{11}, Changes: []protocolrpc.EventChange{change}}
					fragment := protocolrpc.EventBlock{Height: 5, Hash: block.Hash, ParentHash: block.ParentHash, Timestamp: block.Timestamp, Parts: 2, Transactions: []protocolrpc.EventTransaction{tx}}
					page := protocolrpc.EventsPage{CompactVersion: 1, ChainID: dep.ChainID, ProtocolAddress: dep.Protocol.Address, Direction: q.Direction,
						Covered: &protocolrpc.EventsCoverage{From: 6, Through: 10, EndHash: header(10).Hash}, Blocks: []protocolrpc.EventBlock{fragment}, NextCursor: &token}
					if n == 1 {
						if q.Cursor != "" {
							t.Error("first cursor")
						}
						if failure == "anchor" {
							page.Covered.EndHash = common.Hash{99}

						}
						body["result"] = page
					} else if failure == "cursor" {
						if q.Cursor != token {
							t.Error("continuation cursor")
						}
						body["result"] = page
					} else {
						body["error"] = protocolrpc.ProtocolRpcError{Code: -32103, Message: "too large"}
					}
				default:
					t.Error("unexpected RPC", req.Method)
				}
				json.NewEncoder(w).Encode(body)
			}))
			defer srv.Close()
			rpc, err := protocolrpc.NewProtocolRpcClient(srv.URL+"/v1", protocolrpc.ClientOptions{Deployment: &dep})
			if err != nil {
				t.Fatal(err)
			}
			s.rpc = rpc.WithProvider(provider)
			s.publicHistory, err = NewPublicHistory(PublicHistoryOptions{Mode: CompactHistory, Protocol: s.protocol, Provider: provider, ProtocolRPC: s.rpc})
			if err != nil {
				t.Fatal(err)
			}
			var commits []BlockRange
			if failure == "stage" {
				pending, e := s.Refresh(ctx, RefreshOptions{})
				if e != nil || requests.Load() != 1 {
					t.Fatal("refresh did not stop at first complete batch", e)
				}
				res, e := pending.Decrypt(ctx, wallet.DeliveryDecryptorFuncs{})
				err = e
				if res.Block == nil || *res.Block != header(10) || requests.Load() != 2 {
					t.Fatal("staged discovery lost or refetched", res, e)
				}

			} else {
				_, err = s.ScanHistory(ctx, wallet.DeliveryDecryptorFuncs{}, ScanOptions{SkipStateRefresh: true, OnProgress: func(p HistoryProgress) {
					if p.Phase == "committed" {
						commits = append(commits, p.Range)
						if failure == "cancel" {
							cancel()
						}
					}
				}})
			}
			if err == nil {
				t.Fatal("failed scan succeeded")
			}
			if failure == "remote" {
				var remote *protocolrpc.ProtocolRpcError
				if !errors.As(err, &remote) || remote.Code != -32103 {
					t.Fatal(err)
				}
			}
			if failure == "cancel" && (!errors.Is(err, context.Canceled) || requests.Load() != 1) {
				t.Fatal(err)
			}
			status, err := s.GetScanStatus(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if failure == "anchor" {
				if status.PublicThrough != nil || status.AccountThrough != nil || len(commits) != 0 {
					t.Fatal("bad anchor advanced progress")
				}
			} else if (failure != "stage" && !reflect.DeepEqual(commits, []BlockRange{{6, 10}})) || status.AccountThrough != nil || status.PublicThrough == nil || *status.PublicThrough != header(10) || !reflect.DeepEqual(status.UnscannedRanges, []BlockRange{{1, 5}}) {
				t.Fatalf("account or public progress lost %+v %+v", commits, status)
			}
		})
	}
}

func TestCompactWalletLocalBoundsAndLazyPlan(t *testing.T) {
	const end = uint64(1<<53 - 1)
	q, direction, ok := firstHistoryWindow(nil, nil, 1, end, protocolrpc.MaxEventBlocks, CompactHistory)
	if !ok || direction != "backward" || q != (BlockRange{end - protocolrpc.MaxEventBlocks + 1, end}) {
		t.Fatal(q, direction, ok)
	}
	s, _, _ := testSession(t)
	h, err := NewPublicHistory(PublicHistoryOptions{Mode: CompactHistory, Protocol: s.protocol, Provider: s.options.Provider, ProtocolRPC: s.rpc})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	header := func(n uint64) *types.Header { return fixtureHeader(n, 100) }
	batch := protocolrpc.EventsBatch{Covered: protocolrpc.EventsCoverage{From: 1, Through: 10, EndHash: header(10).Hash()}}
	for _, n := range []uint64{9, 8, 6, 4, 3} {
		b := header(n)
		batch.Blocks = append(batch.Blocks, protocolrpc.EventBlock{Height: n, Hash: b.Hash(), ParentHash: b.ParentHash, Timestamp: b.Time, Parts: 1})
	}
	var pages []BlockRange
	err = h.consumeCompactBatch(ctx, batch, false, 2, 0, func(p PublicPage) error { pages = append(pages, p.Range); return nil })
	if err != nil || !reflect.DeepEqual(pages, []BlockRange{{9, 10}, {5, 8}, {1, 4}}) {
		t.Fatal(pages, err)
	}
	retained, err := h.Page(ctx, BlockRange{2, 10}, true)
	if err != nil || retained.Range != (BlockRange{2, 10}) || len(retained.Headers) != 0 || retained.Block.Hash != header(10).Hash() {
		t.Fatal(retained, err)
	}
}

func TestCompactTipWaitDoesNotStarveRecoveryBehindCache(t *testing.T) {
	for _, tc := range []struct {
		name  string
		end   uint64
		evict bool
	}{{"wait", 0, false}, {"clipped", 7, false}, {"evicted", 7, true}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			s, _, _ := testSession(t)
			provider := s.options.Provider.(sessionProvider)
			deployment := s.protocol.Deployment()
			header := func(n uint64) protocolrpc.CanonicalBlock {
				h := fixtureHeader(n, provider.head.Time)
				return protocolrpc.CanonicalBlock{Number: n, Hash: h.Hash(), ParentHash: h.ParentHash, Timestamp: h.Time}
			}
			expected := []protocolrpc.EventsRequest{
				{FromBlock: 10, ToBlock: 10, Direction: "forward"},
				{FromBlock: 6, ToBlock: 8, Direction: "backward"},
				{FromBlock: 1, ToBlock: 3, Direction: "backward"},
			}
			retention := PublicRetention{}
			if tc.evict {
				retention.MaxPages = 1
				// Downloading 6–7 evicts 4–5, so the next request must include them.
				expected[2].ToBlock = 5
			}
			var calls atomic.Int32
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
				var result any
				switch req.Method {
				case "invisi_getStatus":
					result = map[string]any{"apiVersion": "v1", "protocolVersion": "1", "deployment": deployment, "indexedHead": header(10)}
				case "invisi_getEvents":
					i := int(calls.Add(1)) - 1
					var q protocolrpc.EventsRequest
					if json.Unmarshal(req.Params[0], &q) != nil || i >= len(expected) || !reflect.DeepEqual(q, expected[i]) {
						t.Errorf("unexpected query %d %+v", i, q)
						return
					}
					p := protocolrpc.EventsPage{CompactVersion: 1, ChainID: deployment.ChainID, ProtocolAddress: deployment.Protocol.Address, Direction: q.Direction, Blocks: []protocolrpc.EventBlock{}}
					end := []uint64{0, tc.end, expected[2].ToBlock}[i]
					if end != 0 {
						p.Covered = &protocolrpc.EventsCoverage{From: q.FromBlock, Through: end, EndHash: header(end).Hash}
					}
					result = p
				default:
					t.Errorf("unexpected call %s", req.Method)
				}
				json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
			}))
			defer srv.Close()
			client, err := protocolrpc.NewProtocolRpcClient(srv.URL+"/v1", protocolrpc.ClientOptions{Deployment: &deployment})
			if err != nil {
				t.Fatal(err)
			}
			s.rpc = client.WithProvider(provider)
			s.publicHistory, err = NewPublicHistory(PublicHistoryOptions{Mode: CompactHistory, Provider: provider, Protocol: s.protocol, ProtocolRPC: s.rpc, Store: NewMemoryPublicHistoryStore(retention)})
			if err != nil {
				t.Fatal(err)
			}
			if err = PutPublicPage(ctx, s.publicHistory.Store(), s.publicHistory.Key(), PublicPage{Range: BlockRange{4, 5}, Block: header(5)}, 0); err != nil {
				t.Fatal(err)
			}
			s.options.Store = NewMemoryWalletStore()
			if err = s.options.Store.Update(ctx, s.scope, func(v *WalletState) error {
				v.Scan.Compact = true
				v.Scan.Coverage = []CoverageRange{{FromBlock: 9, Block: header(9)}}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if _, err = s.ScanHistory(ctx, wallet.DeliveryDecryptorFuncs{}, ScanOptions{SkipStateRefresh: true}); err != nil {
				t.Fatal(err)
			}
			status, err := s.GetScanStatus(ctx)
			through := max(uint64(5), tc.end)
			missing := []BlockRange{{through + 1, 8}, {10, 10}}
			if err != nil || calls.Load() != 3 || status.AccountThrough == nil || *status.AccountThrough != header(through) || !reflect.DeepEqual(status.UnscannedRanges, missing) {
				t.Fatalf("older recovery stalled after %d calls %+v: %v", calls.Load(), status, err)
			}
		})
	}
}

func TestCompactReusesLargerCachedBatchWithSmallerLocalLimit(t *testing.T) {
	ctx := context.Background()
	s, _, fixture := publicNoteFixture(t)
	h, err := NewPublicHistory(PublicHistoryOptions{Mode: CompactHistory, Protocol: s.protocol, Provider: s.options.Provider, ProtocolRPC: s.rpc})
	if err != nil {
		t.Fatal(err)
	}
	s.publicHistory = h
	cached := PublicPage{Range: BlockRange{1, 10}, Block: fixture.Block}
	for i, n := range []uint64{2, 4, 4, 6, 8, 9} {
		head := fixtureHeader(n, 100)
		out := fixture.Transactions[0].Batch.Outputs[0]
		out.Commitment = common.Hash{31: byte(i + 1)}
		log := types.Log{TxHash: common.Hash{byte(i + 1)}, BlockNumber: n, BlockHash: head.Hash(), Address: s.scope.ProtocolAddress, Topics: []common.Hash{{1}}}
		b := receipts.Block{Number: n, Hash: head.Hash(), Timestamp: head.Time, ParentHash: head.ParentHash}
		cached.Transactions = append(cached.Transactions, PublicTransaction{Batch: receipts.Batch{Block: b, Logs: []types.Log{log}, Outputs: []receipts.Output{out}}})
	}
	if err = PutPublicPage(ctx, h.Store(), h.Key(), cached, 0); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		direction string
		want      []BlockRange
		counts    []int
	}{
		{"forward", []BlockRange{{1, 4}, {5, 8}, {9, 10}}, []int{3, 2, 1}},
		{"backward", []BlockRange{{9, 10}, {5, 8}, {1, 4}}, []int{1, 2, 3}},
	} {
		var ranges []BlockRange
		var counts []int
		err = h.walkPages(ctx, cached.Range, false, tc.direction, 2, func(p PublicPage) error {
			if p.Block.Hash != fixtureHeader(p.Range.ToBlock, 100).Hash() {
				t.Fatal("unchecked intermediate anchor")
			}
			ranges = append(ranges, p.Range)
			counts = append(counts, len(p.Transactions))
			return nil
		})
		if err != nil || !reflect.DeepEqual(ranges, tc.want) || !reflect.DeepEqual(counts, tc.counts) {
			t.Fatal(tc.direction, ranges, counts, err)
		}
	}
	var batches []int
	detector := detectingDecryptor{detect: func(items []wallet.DeliveryDetectionItem) (wallet.DeliveryDetectionResult, error) {
		batches = append(batches, len(items))
		result := wallet.DeliveryDetectionResult{Owner: s.wallet.OwnerAddress()}
		for _, item := range items {
			result.Results = append(result.Results, wallet.DeliveryDetectionDecision{ID: item.ID, Status: "not-recipient"})
		}
		return result, nil
	}}
	var commits []BlockRange
	_, err = s.ScanHistory(ctx, detector, ScanOptions{Offline: true, PageSize: 2, OnProgress: func(p HistoryProgress) {
		if p.Phase == "committed" {
			commits = append(commits, p.Range)
		}
	}})
	if err != nil || !reflect.DeepEqual(batches, []int{3, 2, 1}) || !reflect.DeepEqual(commits, []BlockRange{cached.Range}) {
		t.Fatal("offline batches or checkpoint", batches, commits, err)
	}
}

func TestCompactResetDefersReplacementUntilVerifiedFirstPage(t *testing.T) {
	ctx := context.Background()
	s, n, p := publicNoteFixture(t)
	base := s.options.Provider.(sessionProvider)
	tx := p.Transactions[0]
	output := tx.Batch.Outputs[0]
	tx.Receipt.Logs = unifiedNoteLogs(t, s.scope.ProtocolAddress, tx.Receipt.TxHash, p.Block.Hash, output.Token, n.Commitment, output.Ciphertext, output.Clue)
	page := compactFixture(t, p.Block, tx.Receipt)
	page.Direction = "backward"
	page.Covered.From = 1
	original, token, _ := testSession(t)
	address, _ := original.wallet.GetAddress()
	op, err := original.PrepareTransfer(ctx, sdk.TransferPreparation{TokenAddress: token, Outputs: testOutputs(original, []testPaymentOutput{{To: address, Amount: big.NewInt(30)}})})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := original.options.Store.ReadSnapshot(ctx, original.scope)
	if err != nil {
		t.Fatal(err)
	}
	store := NewMemoryWalletStore(MemoryWalletStoreOptions{RecentRecords: 0})
	if err = store.Update(ctx, s.scope, func(v *WalletState) error {
		*v = snapshot
		record := v.Operations[op.plan.ID]
		record.Status = "confirmed"
		record.Externalized = true
		v.Operations[record.ID] = record
		v.Notes[n.Commitment] = n
		v.Scan.Coverage = []CoverageRange{{1, p.Block}}
		v.Scan.Unresolved = map[string]UnresolvedDelivery{"stale": {}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s.options.Store = store
	before, err := store.ReadSnapshot(ctx, s.scope)
	if err != nil || len(before.Operations) != 0 || len(before.Notes) != 1 {
		t.Fatal("invalid reset fixture", err)
	}
	deployment := s.protocol.Deployment()
	var calls, proofs atomic.Int32
	indexed := fixtureHeader(11, base.head.Time)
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
			result = map[string]any{"apiVersion": "v1", "protocolVersion": "1", "deployment": deployment, "indexedHead": protocolrpc.CanonicalBlock{Number: 11, Hash: indexed.Hash(), ParentHash: indexed.ParentHash, Timestamp: indexed.Time}}
		case "invisi_getEvents":
			if string(req.Params[0]) != `{"fromBlock":1,"toBlock":10,"direction":"backward"}` {
				t.Errorf("future height requested %s", req.Params[0])
			}
			if calls.Add(1) == 1 {
				pending := page
				pending.Blocks = []protocolrpc.EventBlock{}
				pending.Covered = nil
				result = pending
			} else {
				result = page
			}
		case "invisi_getRoots", "invisi_getMembership":
			result = retainedNoteFixture(base, p.Block, req.Method, req.Params)
			if req.Method == "invisi_getMembership" && proofs.Add(1) == 1 {
				result.(map[string]any)["siblings"].([]common.Hash)[0] = common.Hash{1}
			}
		default:
			t.Error("unexpected RPC", req.Method)
		}
		json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	defer server.Close()
	rpc, err := protocolrpc.NewProtocolRpcClient(server.URL+"/v1", protocolrpc.ClientOptions{Deployment: &deployment})
	if err != nil {
		t.Fatal(err)
	}
	provider := historyChain{base, map[uint64]*types.Header{10: base.head}}
	s.options.Provider = provider
	s.rpc = rpc.WithProvider(provider)
	s.publicHistory, err = NewPublicHistory(PublicHistoryOptions{Mode: CompactHistory, Protocol: s.protocol, Provider: provider, ProtocolRPC: s.rpc})
	if err != nil {
		t.Fatal(err)
	}
	future := uint64(11)
	if res, err := s.ScanHistory(ctx, testDeliveryDecryptor(s), ScanOptions{FromBlock: &future}); err != nil || res.Block != nil || calls.Load() != 0 {
		t.Fatal("future range should be pending", res, err)
	}
	// A successful future poll only advances the verified target. A failed
	// reset must preserve that target and the complete preexisting inventory.
	before.Revision++
	before.Scan.Compact = true
	before.Scan.IndexedHead = &p.Block
	polled, err := store.ReadSnapshot(ctx, s.scope)
	if err != nil || !reflect.DeepEqual(before, polled) {
		t.Fatal("future poll changed more than the verified target", err)
	}
	opts := ScanOptions{Reset: true, SkipStateRefresh: true}
	for i := range 2 {
		res, err := s.ScanHistory(ctx, testDeliveryDecryptor(s), opts)
		if err == nil || (i == 0 && !errors.Is(err, ErrCompactHistoryPending)) || proofs.Load() != int32(i) || res.AddedNotes != 0 {
			t.Fatalf("reset attempt %d %+v %v", i, res, err)
		}
		after, err := store.ReadSnapshot(ctx, s.scope)
		if err != nil || !reflect.DeepEqual(before, after) {
			t.Fatal("failed reset changed private state", err)
		}
	}
	res, err := s.ScanHistory(ctx, testDeliveryDecryptor(s), opts)
	if err != nil || res.AddedNotes != 1 || proofs.Load() != 2 || calls.Load() != 2 {
		t.Fatal("valid reset failed", res, err)
	}
	after, err := store.ReadSnapshot(ctx, s.scope)
	if err != nil || after.Revision != before.Revision+1 || after.Scan.ResetRevision != after.Revision || after.Invalidated || len(after.Scan.Unresolved) != 0 || after.DiscoveryThrough == nil || *after.DiscoveryThrough != p.Block || after.Operations[op.plan.ID].Status != "reorged" || after.Notes[n.Commitment].ReservedBy != op.plan.ID {
		t.Fatal("reset failed to atomically restore archived authority and locks", err)
	}

	// A later wallet rebuild may restore the same operation before its input
	// can be decrypted. Retry must acquire the lock in its first inventory write.
	unavailable := wallet.DeliveryDecryptorFuncs{Note: func(context.Context, []byte, primitives.NoteDecryptionContext) ([]byte, error) {
		return nil, wallet.ErrAuthenticationFailed
	}}
	if _, err := s.ScanHistory(ctx, unavailable, opts); err != nil {
		t.Fatal(err)
	}
	pending, err := store.ReadSnapshot(ctx, s.scope)
	if err != nil || len(pending.Scan.Unresolved) != 1 || len(pending.Notes) != 0 || !pending.Operations[op.plan.ID].Externalized {
		t.Fatal("unresolved input or original authority lost", err)
	}
	if resolved, err := s.RetryUnresolved(ctx, testDeliveryDecryptor(s)); err != nil || resolved != 1 {
		t.Fatal("retry did not restore delivery", resolved, err)
	}
	restored, err := store.ReadSnapshot(ctx, s.scope)
	if err != nil || restored.Revision != pending.Revision+1 || restored.Notes[n.Commitment].ReservedBy != op.plan.ID {
		t.Fatal("deferred delivery not reserved atomically", err)
	}
	funds, err := s.GetFundsStatus(ctx, token)
	if err != nil || funds.AreFundsSpendable || funds.SpendableKnown.Sign() != 0 || funds.ReservedKnown.Cmp(big.NewInt(100)) != 0 {
		t.Fatal("reserved funds were exposed as spendable", funds, err)
	}
	second := op.plan
	second.ID = "second"
	if err := s.reserveExecution(ctx, &transaction.Execution{Runtime: s.runtimeSnapshot(), Plan: second}); err == nil {
		t.Fatal("a second payment reserved the same input")
	}
}

func TestReceiptScanCannotClaimConcurrentCompactCoverage(t *testing.T) {
	ctx := t.Context()
	audit, _ := sharedEmptyFixture(t)
	other := *audit
	other.refreshGate = make(chan struct{}, 1)
	compact, err := NewPublicHistory(PublicHistoryOptions{Mode: CompactHistory, Protocol: audit.protocol, Provider: audit.options.Provider, ProtocolRPC: audit.rpc})
	if err != nil {
		t.Fatal(err)
	}
	other.publicHistory = compact
	h := audit.options.Provider.(historyChain).headers[5]
	end := protocolrpc.CanonicalBlock{Number: 5, Hash: h.Hash(), ParentHash: h.ParentHash, Timestamp: h.Time}
	if err := PutPublicPage(ctx, compact.Store(), compact.Key(), PublicPage{Range: BlockRange{1, 5}, Block: end}, 0); err != nil {
		t.Fatal(err)
	}
	// Commit from a second session after the receipt scan has planned 6–10,
	// but before it reads the snapshot for its first private commit.
	from := uint64(6)
	var interleaved bool
	_, err = audit.ScanHistory(ctx, wallet.DeliveryDecryptorFuncs{}, ScanOptions{FromBlock: &from, SkipStateRefresh: true, OnProgress: func(progress HistoryProgress) {
		if progress.Phase == "processing" && !interleaved {
			interleaved = true
			if _, err := other.ScanHistory(ctx, wallet.DeliveryDecryptorFuncs{}, ScanOptions{Offline: true}); err != nil {
				t.Fatal(err)
			}
		}
	}})
	if !interleaved || err == nil {
		t.Fatal("receipt scan accepted another session's compact coverage")
	}
	state, err := audit.options.Store.ReadSnapshot(ctx, audit.scope)
	if err != nil || !state.Scan.Compact || state.Invalidated || !reflect.DeepEqual(state.Scan.Coverage, []CoverageRange{{1, end}}) {
		t.Fatal("interleaved scan altered committed compact coverage", err)
	}
	if status, err := audit.GetScanStatus(ctx); err != nil || !status.Invalidated || status.IsSynced {
		t.Fatal("receipt reader claimed compact coverage", status, err)
	}
	if _, err = audit.ScanHistory(ctx, wallet.DeliveryDecryptorFuncs{}, ScanOptions{Reset: true, SkipStateRefresh: true}); err != nil {
		t.Fatal("explicit full audit reset failed", err)
	}
	if status, err := audit.GetScanStatus(ctx); err != nil || status.Invalidated || !status.IsSynced {
		t.Fatal("fully audited coverage lost", status, err)
	}
}

type boundedCompactChain struct{ sessionProvider }

func (c boundedCompactChain) HeaderByNumber(ctx context.Context, n *big.Int) (*types.Header, error) {
	if n != nil && n.Cmp(c.head.Number) > 0 {
		return nil, errors.New("future header unavailable")
	}
	return c.sessionProvider.HeaderByNumber(ctx, n)
}

// All 10,000 retained roots are newer than the delivery. The wallet must
// verify its path without claiming discovery through the newer proof point.
func TestCompactOldDeliveryWithNewerRootsAndColdPreparation(t *testing.T) {
	for _, tc := range []struct {
		name            string
		reader, indexed uint64
	}{{"index-ahead", 11, 12}, {"reader-ahead", 12, 11}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s, note, p := publicNoteFixture(t)
			base := s.options.Provider.(sessionProvider)
			header := func(n uint64) protocolrpc.CanonicalBlock {
				h := fixtureHeader(n, base.head.Time)
				return protocolrpc.CanonicalBlock{Number: n, Hash: h.Hash(), ParentHash: h.ParentHash, Timestamp: h.Time}
			}
			base.head = fixtureHeader(tc.reader, base.head.Time)
			provider := boundedCompactChain{base}
			deployment := s.protocol.Deployment()
			tx := p.Transactions[0]
			output := tx.Batch.Outputs[0]
			tx.Receipt.Logs = unifiedNoteLogs(t, s.scope.ProtocolAddress, tx.Receipt.TxHash, p.Block.Hash, output.Token, note.Commitment, output.Ciphertext, output.Clue)
			page := compactFixture(t, p.Block, tx.Receipt)
			page.Direction = "backward"
			page.Covered.From = 1
			var proofs atomic.Int32
			var events atomic.Int32
			rootBlock := header(11)
			indexed := header(tc.indexed)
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
				var result any
				switch req.Method {
				case "invisi_getStatus":
					result = map[string]any{"apiVersion": "v1", "protocolVersion": "1", "deployment": deployment, "indexedHead": indexed}
				case "invisi_getEvents":
					events.Add(1)
					if string(req.Params[0]) != `{"fromBlock":1,"toBlock":10,"direction":"backward"}` {
						t.Errorf("unexpected history request %s", req.Params[0])
					}
					result = page
				case "invisi_getRoots":
					// The RPC keeps only the newest 10,000 roots by leaf count.
					roots := make([]any, 10_000)
					for i := range roots {
						roots[i] = map[string]any{"treeId": 1, "root": common.BigToHash(big.NewInt(int64(i + 1))), "leafCount": i + 2, "block": rootBlock}
					}
					last := retainedNoteFixture(base, rootBlock, req.Method, req.Params).([]any)[0].(map[string]any)
					last["leafCount"] = 10_001
					roots[len(roots)-1] = last
					result = roots
				case "invisi_getMembership":
					proofs.Add(1)
					path := retainedNoteFixture(base, rootBlock, req.Method, req.Params).(map[string]any)
					path["anchor"].(map[string]any)["leafCount"] = 10_001
					result = path
				default:
					t.Error("unexpected RPC", req.Method)
				}
				json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
			}))
			defer srv.Close()
			client, err := protocolrpc.NewProtocolRpcClient(srv.URL+"/v1", protocolrpc.ClientOptions{Deployment: &deployment})
			if err != nil {
				t.Fatal(err)
			}
			s.options.Provider = provider
			s.rpc = client.WithProvider(provider)
			history := func() *PublicHistory {
				h, err := NewPublicHistory(PublicHistoryOptions{Mode: CompactHistory, Protocol: s.protocol, Provider: provider, ProtocolRPC: s.rpc})
				if err != nil {
					t.Fatal(err)
				}
				return h
			}
			s.publicHistory = history()
			end := p.Block.Number
			res, err := s.ScanHistory(ctx, testDeliveryDecryptor(s), ScanOptions{ToBlock: &end, SkipStateRefresh: true})
			if err != nil || res.AddedNotes != 1 || res.Block == nil || *res.Block != p.Block {
				t.Fatal("old delivery could not use newer root", res, err)
			}
			// Simulate restarting with wallet data only, without a cached path.
			s.publicHistory = history()
			if err := s.RefreshState(ctx); err != nil {
				t.Fatal("cold preparation failed", err)
			}
			saved, err := s.options.Store.ReadSnapshot(ctx, s.scope)
			if err != nil || saved.PreparationSnapshot == nil || saved.PreparationSnapshot.Memberships[note.Commitment].Block != header(tc.reader) || proofs.Load() != 2 || events.Load() != 1 {
				t.Fatal("proof not verified at the live observation", proofs.Load(), events.Load(), err)
			}
			if saved.ObservedThrough == nil || *saved.ObservedThrough != p.Block || saved.DiscoveryThrough == nil || *saved.DiscoveryThrough != p.Block || !reflect.DeepEqual(saved.Scan.Coverage, []CoverageRange{{1, p.Block}}) {
				t.Fatal("proof observation advanced discovery")
			}
		})
	}
}

func TestCompactCursorRecoveryKeepsPaymentReservation(t *testing.T) {
	ctx := t.Context()
	s, token, _ := testSession(t)
	address, _ := s.wallet.GetAddress()
	op, err := s.PrepareTransfer(ctx, sdk.TransferPreparation{
		TokenAddress: token, Outputs: testOutputs(s, []testPaymentOutput{{To: address, Amount: big.NewInt(30)}}),
	})
	if err != nil {
		t.Fatal(err)
	}
	_, note, p := publicNoteFixture(t)
	if err := s.options.Store.Update(ctx, s.scope, func(v *WalletState) error {
		record := v.Operations[op.plan.ID]
		record.Externalized = true
		record.Status = "reorged"
		v.Operations[record.ID] = record
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	before, err := s.options.Store.ReadSnapshot(ctx, s.scope)
	if err != nil || before.Notes[note.Commitment].ReservedBy != op.plan.ID {
		t.Fatal("expected an in-flight payment with a reserved input", err)
	}

	base := s.options.Provider.(sessionProvider)
	dep := s.protocol.Deployment()
	tx := p.Transactions[0]
	o := tx.Batch.Outputs[0]
	tx.Receipt.Logs = unifiedNoteLogs(t, s.scope.ProtocolAddress, tx.Receipt.TxHash, p.Block.Hash, token, note.Commitment, o.Ciphertext, o.Clue)
	tip := compactFixture(t, p.Block, tx.Receipt)
	tip.Direction = "backward"
	var calls, proofs atomic.Int32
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
			body["result"] = map[string]any{"apiVersion": "v1", "protocolVersion": "1", "deployment": dep, "indexedHead": p.Block}
		case "invisi_getRoots", "invisi_getMembership":
			if req.Method == "invisi_getMembership" {
				proofs.Add(1)
			}
			body["result"] = retainedNoteFixture(base, p.Block, req.Method, req.Params)
		case "invisi_getEvents":
			var q protocolrpc.EventsRequest
			if err := json.Unmarshal(req.Params[0], &q); err != nil || q.Direction != "backward" {
				t.Errorf("invalid scan request %+v: %v", q, err)
				return
			}
			cursor := "expired"
			switch calls.Add(1) {
			case 1:
				if q.FromBlock != 1 || q.ToBlock != 10 || q.Cursor != "" || q.BlockHash != nil {
					t.Errorf("unexpected initial request %+v", q)
				}
				page := tip
				page.Covered = &protocolrpc.EventsCoverage{From: 6, Through: 10, EndHash: p.Block.Hash}
				page.NextCursor = &cursor
				body["result"] = page
			case 2:
				if q.FromBlock != 1 || q.ToBlock != 10 || q.Cursor != cursor || q.BlockHash != nil {
					t.Errorf("unexpected continuation %+v", q)
				}
				first, e := s.options.Store.ReadSnapshot(ctx, s.scope)
				if e != nil || first.Revision != before.Revision+1 || first.Notes[note.Commitment].ReservedBy != op.plan.ID || !reflect.DeepEqual(first.Scan.Coverage, []CoverageRange{{6, p.Block}}) {
					t.Error("first batch was not committed exactly once with its lock", e)
				}
				body["error"] = protocolrpc.ProtocolRpcError{Code: -32102, Message: "cursor invalid", Data: json.RawMessage(`{"reason":"CURSOR_INVALID"}`)}
			case 3:
				if q.FromBlock != 10 || q.ToBlock != 10 || q.Cursor != "" || q.BlockHash == nil || *q.BlockHash != p.Block.Hash {
					t.Errorf("expected an exact check of the committed endpoint, got %+v", q)
				}
				// The probe contains the same owned Note. It must not reach discovery.
				body["result"] = tip
			case 4:
				if q.FromBlock != 1 || q.ToBlock != 5 || q.Cursor != "" || q.BlockHash != nil {
					t.Errorf("expected recovery of only the missing prefix, got %+v", q)
				}
				page := tip
				page.Covered = &protocolrpc.EventsCoverage{From: 1, Through: 5, EndHash: fixtureHeader(5, base.head.Time).Hash()}
				page.Blocks = []protocolrpc.EventBlock{}
				body["result"] = page
			default:
				t.Error("unexpected repeated discovery request")
			}
		default:
			t.Error("unexpected RPC", req.Method)
		}
		json.NewEncoder(w).Encode(body)
	}))
	defer srv.Close()
	client, err := protocolrpc.NewProtocolRpcClient(srv.URL+"/v1", protocolrpc.ClientOptions{Deployment: &dep})
	if err != nil {
		t.Fatal(err)
	}
	s.rpc = client.WithProvider(base)
	s.publicHistory, err = NewPublicHistory(PublicHistoryOptions{Mode: CompactHistory, Protocol: s.protocol, Provider: base, ProtocolRPC: s.rpc})
	if err != nil {
		t.Fatal(err)
	}
	var committed []BlockRange
	options := ScanOptions{Reset: true, SkipStateRefresh: true, OnProgress: func(progress HistoryProgress) {
		if progress.Phase == "committed" {
			committed = append(committed, progress.Range)
		}
	}}
	res, err := s.ScanHistory(ctx, testDeliveryDecryptor(s), options)
	if err != nil || res.AddedNotes != 1 || res.Block == nil || *res.Block != p.Block || !reflect.DeepEqual(committed, []BlockRange{{6, 10}, {1, 5}}) {
		t.Fatal("recovery lost or repeated a batch", res, committed, err)
	}
	options.Reset = false
	if res, err = s.ScanHistory(ctx, testDeliveryDecryptor(s), options); err != nil || res.AddedNotes != 0 || len(committed) != 2 || proofs.Load() != 1 || calls.Load() != 4 {
		t.Fatal("subsequent scan repeated recovery", res, committed, proofs.Load(), calls.Load(), err)
	}
	state, err := s.options.Store.ReadSnapshot(ctx, s.scope)
	if err != nil || state.Revision != before.Revision+2 || len(state.Notes) != 1 || len(state.Operations) != 1 || !reflect.DeepEqual(state.Scan.Coverage, []CoverageRange{{1, p.Block}}) || state.Notes[note.Commitment].ReservedBy != op.plan.ID || !state.Operations[op.plan.ID].Externalized {
		t.Fatal("unexpected wallet state after recovery", err)
	}
	if status := compactStatus(t, s); !status.IsSynced || status.FinalizedHeight != nil || status.AccountThrough.Number != 10 {
		t.Fatalf("cursor recovery failed to publish its verified upper bound %+v", status)
	}
	if err := s.RefreshStateWithOptions(ctx, StateRefreshOptions{InventoryOnly: true}); err != nil {
		t.Fatal(err)
	}
	funds, err := s.GetFundsStatus(ctx, token)
	if err != nil || funds.AreFundsSpendable || funds.SpendableKnown.Sign() != 0 || funds.ReservedKnown.Cmp(big.NewInt(100)) != 0 {
		t.Fatal("recovery released reserved funds", funds, err)
	}
	next := op.plan
	next.ID = "another"
	if err := s.reserveExecution(ctx, &transaction.Execution{Plan: next, Runtime: s.runtimeSnapshot()}); err == nil || !strings.Contains(err.Error(), "spent or reserved") {
		t.Fatal("second reservation was not rejected by the input lock", err)
	}
}
