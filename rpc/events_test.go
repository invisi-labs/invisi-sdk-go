package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum/common"
)

var eventScope = DeploymentContext{ChainID: 97, ProtocolAddress: common.Address{1}}

func eventClient(t *testing.T, respond func(EventsRequest) any) *ProtocolRpcClient {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     uint64
			Method string
			Params []json.RawMessage
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Method != "invisi_getEvents" || len(req.Params) != 1 || r.URL.Path != "/v1/chains/97" {
			t.Errorf("invalid request %+v: %v", req, err)
			return
		}
		var q EventsRequest
		if err := json.Unmarshal(req.Params[0], &q); err != nil {
			t.Error(err)
			return
		}
		want, _ := json.Marshal(q)
		if string(want) != string(req.Params[0]) {
			t.Errorf("unexpected event request payload %s", req.Params[0])
		}
		body := map[string]any{"id": req.ID, "jsonrpc": "2.0"}
		result := respond(q)
		if e, ok := result.(ProtocolRpcError); ok {
			body["error"] = e
		} else {
			body["result"] = result
		}
		if err := json.NewEncoder(w).Encode(body); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(srv.Close)
	deployment := ProtocolDeployment{ChainID: "97", Protocol: ContractDeployment{eventScope.ProtocolAddress, common.Hash{1}, 10},
		Registry: &ContractDeployment{common.Address{2}, common.Hash{2}, 5}, BroadcasterRegistry: &ContractDeployment{common.Address{3}, common.Hash{3}, 7}}
	client, err := NewProtocolRpcClient(srv.URL+"/v1", ClientOptions{Deployment: &deployment})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func eventFragment(height, part, parts uint64) EventBlock {
	change := EventChange{LogIndex: uint(part), Emitter: eventScope.ProtocolAddress, Name: "TreeCreated", Args: json.RawMessage(`{"treeId":"1"}`)}
	tx := EventTransaction{TxIndex: uint(part), TxHash: common.Hash{byte(height), byte(part)}, Changes: []EventChange{change}}
	return EventBlock{Height: height, Hash: common.Hash{byte(height)}, ParentHash: common.Hash{byte(height - 1)}, Timestamp: height * 100,
		Part: part, Parts: parts, Transactions: []EventTransaction{tx}}
}

func eventPage(direction string, from, through uint64, token string, blocks ...EventBlock) EventsPage {
	p := EventsPage{CompactVersion: 1, ChainID: "97", ProtocolAddress: eventScope.ProtocolAddress, Direction: direction, Blocks: blocks}
	if p.Blocks == nil {
		p.Blocks = []EventBlock{}
	}
	if through > 0 {
		p.Covered = &EventsCoverage{from, through, common.Hash{byte(through)}}
	}
	if token != "" {
		p.NextCursor = &token
	}
	return p
}

func TestCompactScanDirectionsFragmentsAndEffectiveEnd(t *testing.T) {
	for _, direction := range []string{"forward", "backward"} {
		t.Run(direction, func(t *testing.T) {
			q := EventsRequest{FromBlock: 10, ToBlock: 19, Direction: direction}
			pages := []EventsPage{
				eventPage(direction, 10, 12, "one", eventFragment(11, 0, 1), eventFragment(13, 0, 3)),
				eventPage(direction, 0, 0, "two", eventFragment(13, 1, 3)),
				eventPage(direction, 13, 16, "", eventFragment(13, 2, 3), eventFragment(16, 0, 1)),
			}
			if direction == "backward" {
				hash := common.Hash{19}
				q.BlockHash = &hash
				pages[0] = eventPage(direction, 14, 19, "one", eventFragment(18, 0, 1), eventFragment(13, 0, 3))
				pages[2] = eventPage(direction, 10, 13, "", eventFragment(13, 2, 3), eventFragment(11, 0, 1))
			}
			var requests atomic.Int32
			client := eventClient(t, func(got EventsRequest) any {
				j := int(requests.Add(1)) - 1
				want := q
				want.Cursor = []string{"", "one", "two"}[j]
				if !reflect.DeepEqual(got, want) {
					t.Errorf("continuation changed query %+v", got)
				}
				return pages[j]
			})
			var batches []EventsBatch
			err := client.ScanEvents(context.Background(), eventScope, q, func(b EventsBatch) error { batches = append(batches, b); return nil })
			if err != nil || requests.Load() != 3 || len(batches) != 2 || batches[0].Covered != *pages[0].Covered || batches[1].Covered != *pages[2].Covered ||
				len(batches[0].Blocks) != 1 || len(batches[1].Blocks) != 2 || len(batches[1].Blocks[0].Transactions) != 3 {
				t.Fatalf("incomplete scan %+v %v", batches, err)
			}
			for i, tx := range batches[1].Blocks[0].Transactions {
				if len(tx.Logs) != 1 || tx.Logs[0].Index != uint(i) || tx.Logs[0].TxHash != tx.TxHash || tx.Logs[0].BlockNumber != 13 {
					t.Fatal("fragment binding lost")
				}
			}
		})
	}
}

func TestCompactBoundsEmptyAndPending(t *testing.T) {
	ctx := context.Background()
	var count atomic.Int32
	c := eventClient(t, func(q EventsRequest) any {
		switch count.Add(1) {
		case 1:
			return eventPage(q.Direction, 5, 100, "")
		case 2:
			return eventPage(q.Direction, 0, 0, "")
		default:
			return ProtocolRpcError{Code: -32104, Message: "conflict"}
		}
	})
	zero := common.Hash{}
	for _, q := range []EventsRequest{
		{FromBlock: 4, ToBlock: 10, Direction: "forward"},
		{FromBlock: 10, ToBlock: 9, Direction: "forward"},
		{FromBlock: 5, ToBlock: 1_000_005, Direction: "forward"},
		{FromBlock: maxEventNumber, ToBlock: maxEventNumber + 1, Direction: "forward"},
		{FromBlock: 5, ToBlock: 5, Direction: "oldest"},
		{FromBlock: 5, ToBlock: 9, Direction: "backward", BlockHash: &zero},
	} {
		if _, err := c.GetEvents(ctx, eventScope, q); err == nil {
			t.Fatal("invalid request accepted", q)
		}
	}
	if count.Load() != 0 {
		t.Fatal("invalid requests sent")
	}
	q := EventsRequest{FromBlock: 5, ToBlock: 1_000_004, Direction: "backward"}
	visited := 0
	visit := func(b EventsBatch) error {
		visited++
		if len(b.Blocks) != 0 || b.Covered.From != 5 || b.Covered.Through != 100 {
			t.Errorf("wrong empty coverage %+v", b)
		}
		return nil
	}
	for range 2 {
		if err := c.ScanEvents(ctx, eventScope, q, visit); err != nil {
			t.Fatal(err)
		}
	}
	var remote *ProtocolRpcError
	if err := c.ScanEvents(ctx, eventScope, q, visit); !errors.As(err, &remote) || remote.Code != -32104 || visited != 1 {
		t.Fatalf("pending/error advanced coverage %d %v", visited, err)
	}
}

func TestCompactRejectsMalformedWireAndABI(t *testing.T) {
	q := EventsRequest{FromBlock: 10, ToBlock: 20, Direction: "forward"}
	p := eventPage(q.Direction, 10, 20, "", eventFragment(20, 0, 1))
	raw, _ := json.Marshal(p)
	original := string(raw)
	for _, pair := range [][2]string{
		{`"compactVersion":1`, `"compactVersion":2`},
		{`"chainId":"97"`, `"chainId":"98"`},
		{`"direction":"forward"`, `"direction":"backward"`},
		{`"covered":{`, `"covered":{"from":10,`},
		{`"through":20`, `"through":"20"`},
		{`"part":0,`, ""},
		{`"logIndex":0`, `"logIndex":null`},
		{`"logIndex":0`, `"logIndex":4294967296`},
		{`"txIndex":0`, `"txIndex":9007199254740992`},
		{`"parts":1`, `"parts":2`},
		{`"TreeCreated"`, `"UnknownEvent"`},
		{`"treeId":"1"`, `"treeId":1`},
		{`"treeId":"1"`, `"treeId":"01"`},
		{`"treeId":"1"`, `"treeId":"1","treeId":"2"`},
		{`"treeId":"1"`, `"treeId":"1","extra":"2"`},
		{`"nextCursor":null`, `"nextCursor":""`},
		{`"nextCursor":null`, `"NextCursor":null`},
	} {
		mutated := strings.Replace(original, pair[0], pair[1], 1)
		if original == mutated {
			t.Fatal(pair)
		}
		c := eventClient(t, func(EventsRequest) any { return json.RawMessage(mutated) })
		if _, err := c.GetEvents(context.Background(), eventScope, q); err == nil {
			t.Errorf("accepted %v", pair)
		}
	}
	for _, change := range []func(*EventsPage){
		func(p *EventsPage) { p.ProtocolAddress = common.Address{4} },
		func(p *EventsPage) { p.Covered.EndHash = common.Hash{42} },
		func(p *EventsPage) { p.Blocks[0].Transactions[0].Changes[0].Emitter = common.Address{3} },
		func(p *EventsPage) { p.Blocks = append(p.Blocks, eventFragment(19, 0, 1)) },
		func(p *EventsPage) { p.Blocks = append(p.Blocks, p.Blocks[0]) },
		func(p *EventsPage) {
			tx := p.Blocks[0].Transactions[0]
			tx.TxHash = common.Hash{8}
			tx.TxIndex = 1
			p.Blocks[0].Transactions = append(p.Blocks[0].Transactions, tx)
		},
	} {
		bad := eventPage(q.Direction, 10, 20, "", eventFragment(20, 0, 1))
		change(&bad)
		c := eventClient(t, func(EventsRequest) any { return bad })
		if _, err := c.GetEvents(context.Background(), eventScope, q); err == nil {
			t.Errorf("invalid page accepted %+v", bad)
		}
	}
}

func TestCompactContinuationIntegrity(t *testing.T) {
	q := EventsRequest{FromBlock: 10, ToBlock: 19, Direction: "forward"}
	for _, mutate := range []func(*EventsPage){
		func(p *EventsPage) { p.Blocks = nil },
		func(p *EventsPage) { p.Covered.From = 11 },
		func(p *EventsPage) { p.Blocks[0].Hash = common.Hash{9} },
		func(p *EventsPage) { p.Blocks[0].ParentHash = common.Hash{44} },
		func(p *EventsPage) { p.Blocks[0].Timestamp++ },
		func(p *EventsPage) { p.Blocks[0].Part = 0 },
		func(p *EventsPage) { p.Blocks[0].Transactions[0].TxIndex = 0 },
		func(p *EventsPage) { p.Blocks[0].Transactions[0].Changes[0].LogIndex = 0 },
		func(p *EventsPage) { *p.NextCursor = "token" },
	} {
		second := eventPage("forward", 10, 12, "next", eventFragment(10, 1, 2))
		mutate(&second)
		client := eventClient(t, func(r EventsRequest) any {
			if r.Cursor == "" {
				return eventPage("forward", 0, 0, "token", eventFragment(10, 0, 2))
			}
			return second
		})
		if err := client.ScanEvents(context.Background(), eventScope, q, func(EventsBatch) error { t.Fatal("committed invalid continuation"); return nil }); err == nil {
			t.Error("invalid continuation accepted")
		}
	}
	client := eventClient(t, func(r EventsRequest) any {
		n := uint64(10)
		if r.Cursor == "a" {
			n = 11
		} else if r.Cursor == "b" {
			n = 12
		}
		return eventPage("forward", n, n, fmt.Sprintf("%c", 'a'+(n-10)%2))
	})
	calls := 0
	if err := client.ScanEvents(context.Background(), eventScope, q, func(EventsBatch) error { calls++; return nil }); err == nil || calls != 2 {
		t.Fatal("cursor cycle", calls, err)
	}
}

func TestCompactRegistryAndCreditRevocation(t *testing.T) {
	p := eventPage("forward", 7, 10, "", eventFragment(7, 0, 1), eventFragment(10, 0, 1))
	operator := common.Address{8}
	p.Blocks[0].Transactions[0].Changes[0] = EventChange{Emitter: common.Address{3}, Name: "AvailabilitySet", Args: json.RawMessage(fmt.Sprintf(`{"operator":%q,"enabled":true}`, operator.Hex()))}
	p.Blocks[1].Transactions[0].Changes[0] = EventChange{Emitter: eventScope.ProtocolAddress, Name: "CreditRevoked", Args: json.RawMessage(fmt.Sprintf(`{"owner":%q,"token":%q,"grantId":"1","feeRecipient":%q,"feeAmount":"0"}`, operator.Hex(), common.Address{}.Hex(), common.Address{}.Hex()))}
	client := eventClient(t, func(EventsRequest) any { return p })
	result, err := client.GetEvents(context.Background(), eventScope, EventsRequest{FromBlock: 7, ToBlock: 10, Direction: "forward"})
	if err != nil || len(result.Blocks) != 2 || len(result.Blocks[1].Transactions[0].Logs) != 1 {
		t.Fatal(result, err)
	}
}

func TestCompactRejectsRepeatedTransactionAcrossCompletePages(t *testing.T) {
	q := EventsRequest{FromBlock: 10, ToBlock: 19, Direction: "forward"}
	first := eventFragment(10, 0, 1)
	last := eventFragment(19, 0, 1)
	last.Transactions[0].TxHash = first.Transactions[0].TxHash
	client := eventClient(t, func(r EventsRequest) any {
		switch r.Cursor {
		case "":
			return eventPage("forward", 10, 11, "a", first)
		case "a":
			return eventPage("forward", 12, 18, "b")
		default:
			return eventPage("forward", 19, 19, "", last)
		}
	})
	visited := 0
	err := client.ScanEvents(context.Background(), eventScope, q, func(EventsBatch) error { visited++; return nil })
	if err == nil || visited != 2 {
		t.Fatalf("duplicate transaction allowed, visited=%d err=%v", visited, err)
	}
}

func TestCompactCursorAndAssemblyLimits(t *testing.T) {
	q := EventsRequest{FromBlock: 10, ToBlock: 19, Direction: "forward"}
	token := strings.Repeat("x", 4096)
	var calls atomic.Int32
	client := eventClient(t, func(r EventsRequest) any {
		calls.Add(1)
		if r.Cursor == "" {
			return eventPage("forward", 10, 11, token)
		}
		return eventPage("forward", 12, 13, token+"x")
	})
	page, err := client.GetEvents(context.Background(), eventScope, q)
	if err != nil || page.NextCursor == nil || *page.NextCursor != token {
		t.Fatal("valid cursor rejected", err)
	}
	q.Cursor = token
	if _, err = client.GetEvents(context.Background(), eventScope, q); err == nil {
		t.Fatal("oversized response cursor accepted")
	}
	q.Cursor = token + "x"
	if _, err = client.GetEvents(context.Background(), eventScope, q); err == nil || calls.Load() != 2 {
		t.Fatal("oversized request cursor sent")
	}

	var scan eventScanState
	for i := range 8 {
		if err := scan.checkRemaining([]EventBlock{eventFragment(10, uint64(i), 10)}, 8<<20); err != nil {
			t.Fatal("64 MiB must fit", err)
		}
	}
	if err := scan.checkRemaining([]EventBlock{eventFragment(10, 8, 10)}, 1); err == nil {
		t.Fatal("incomplete block exceeded 64 MiB")
	}
	scan.buffered = 64 << 20
	if err := scan.checkRemaining([]EventBlock{eventFragment(10, 8, 9), eventFragment(11, 0, 2)}, 1024); err != nil || scan.buffered != 1024 {
		t.Fatal("new block inherited old buffer", err)
	}
}

func TestCompactRejectsBlockHashAtDifferentHeights(t *testing.T) {
	q := EventsRequest{FromBlock: 10, ToBlock: 19, Direction: "forward"}
	first := eventFragment(10, 0, 1)
	second := eventFragment(11, 0, 1)
	second.Hash = first.Hash
	for _, split := range []bool{false, true} {
		client := eventClient(t, func(r EventsRequest) any {
			if !split {
				return eventPage("forward", 10, 19, "", first, second)
			}
			if r.Cursor == "" {
				return eventPage("forward", 10, 10, "next", first)
			}
			return eventPage("forward", 11, 19, "", second)
		})
		commits := 0
		err := client.ScanEvents(context.Background(), eventScope, q, func(EventsBatch) error { commits++; return nil })
		if err == nil || (!split && commits != 0) || (split && commits != 1) {
			t.Fatal("reused block hash", split, commits, err)
		}
	}
}

func TestCompactRestartOnlyMissingHeights(t *testing.T) {
	for _, direction := range []string{"forward", "backward"} {
		t.Run(direction, func(t *testing.T) {
			const middle uint64 = 13
			upper := common.Hash{19}
			q := EventsRequest{FromBlock: 10, ToBlock: 19, Direction: direction, BlockHash: &upper}
			a, b, lo, hi := uint64(10), uint64(12), middle, uint64(19)
			if direction == "backward" {
				a, b, lo, hi = 14, 19, 10, middle
			}
			var calls atomic.Int32
			c := eventClient(t, func(got EventsRequest) any {
				i := calls.Add(1)
				switch i {
				case 1:
					return eventPage(direction, a, b, "more", eventFragment(middle, 0, 2))
				case 2:
					return ProtocolRpcError{Code: -32102, Data: json.RawMessage(`{"reason":"CURSOR_INVALID"}`)}
				case 3:
					if got.FromBlock != b || got.ToBlock != b || got.Cursor != "" || got.BlockHash == nil || *got.BlockHash != (common.Hash{byte(b)}) {
						t.Errorf("missing anchor check: %+v", got)
					}
					return eventPage(direction, b, b, "")
				case 4, 5:
					if got.FromBlock != lo || got.ToBlock != hi || got.BlockHash == nil || *got.BlockHash != (common.Hash{byte(hi)}) || (got.Cursor == "") != (i == 4) {
						t.Errorf("wrong recovery gap: %+v", got)
					}
					if i == 4 {
						return eventPage(direction, 0, 0, "more", eventFragment(middle, 0, 2))
					}
					return eventPage(direction, lo, hi, "", eventFragment(middle, 1, 2))
				default:
					t.Errorf("unexpected retry")
					return ProtocolRpcError{Code: -32104}
				}
			})
			var batches []EventsBatch
			err := c.ScanEvents(t.Context(), eventScope, q, func(batch EventsBatch) error { batches = append(batches, batch); return nil })
			if err != nil || len(batches) != 2 || len(batches[0].Blocks) != 0 || len(batches[1].Blocks) != 1 || len(batches[1].Blocks[0].Transactions) != 2 || calls.Load() != 5 {
				t.Fatalf("restart lost or repeated events: %+v %v", batches, err)
			}
		})
	}
}

func TestCompactRestartBoundAndAnchorFailure(t *testing.T) {
	for _, tc := range []struct {
		name, data string
		calls      int32
	}{
		{"legacy", "", 6}, {"rotating", `{"reason":"CURSOR_INVALID"}`, 6},
		{"mismatch", `{"reason":"ANCHOR_MISMATCH"}`, 2}, {"unknown", `{"reason":"OTHER"}`, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			c := eventClient(t, func(q EventsRequest) any {
				if calls.Add(1) > tc.calls {
					return ProtocolRpcError{Code: -32104}
				}
				if q.Cursor == "" {
					return eventPage(q.Direction, 0, 0, "same", eventFragment(10, 0, 2))
				}
				return ProtocolRpcError{Code: -32102, Data: json.RawMessage(tc.data)}
			})
			err := c.ScanEvents(t.Context(), eventScope, EventsRequest{FromBlock: 10, ToBlock: 10, Direction: "forward"}, func(EventsBatch) error { t.Fatal("released incomplete height"); return nil })
			var remote *ProtocolRpcError
			if !errors.As(err, &remote) || remote.Code != -32102 || calls.Load() != tc.calls {
				t.Fatalf("calls %d, err %v", calls.Load(), err)
			}
		})
	}
}
