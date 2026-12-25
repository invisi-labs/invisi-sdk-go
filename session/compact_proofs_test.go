package session

import (
	"encoding/binary"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/invisi-labs/invisi-sdk-go/primitives"
	protocolrpc "github.com/invisi-labs/invisi-sdk-go/rpc"
)

func compactTestPaths(t *testing.T, leaves []common.Hash) (common.Hash, [][]common.Hash) {
	t.Helper()
	nodes := slices.Clone(leaves)
	paths := make([][]common.Hash, len(nodes))
	for level := range primitives.TreeDepth {
		if len(nodes)%2 != 0 {
			nodes = append(nodes, common.Hash{})
		}
		for i := range paths {
			paths[i] = append(paths[i], nodes[(i>>level)^1])
		}
		for i := 0; i < len(nodes); i += 2 {
			h, err := primitives.Poseidon2Hash(primitives.BigIntToElement(nodes[i].Big()), primitives.BigIntToElement(nodes[i+1].Big()))
			if err != nil {
				t.Fatal(err)
			}
			nodes[i/2] = common.Hash(h.Bytes())
		}
		nodes = nodes[:len(nodes)/2]
	}
	return nodes[0], paths
}

// One changed height spans a full batch and a partial batch. An error in
// either must leave the entire private window eligible for retry.
func TestTrustedCompactPageBatchesOwnedPathsAndSpentAtomically(t *testing.T) {
	ctx := t.Context()
	const count = 21
	s, token, keys, _ := multiNoteRefreshFixture(t, count)
	base := s.options.Provider.(sessionProvider)
	state, err := s.options.Store.ReadSnapshot(ctx, s.scope)
	if err != nil {
		t.Fatal(err)
	}
	block := *state.ObservedThrough
	pins := s.protocol.Deployment()
	var page protocolrpc.EventsPage
	for i, key := range keys {
		n := state.Notes[key]
		cipher, err := primitives.EncryptPrivateTransferNote(s.wallet.ViewingPublicKey(), n.Note, primitives.NoteEncryptionContext{ProtocolContext: s.coreContext(), OutputCommitment: primitives.BigIntToElement(key.Big())})
		if err != nil {
			t.Fatal(err)
		}
		clue := make([]byte, 68)
		clue[64] = 24
		hash := common.BigToHash(big.NewInt(int64(i + 1)))
		logs := unifiedNoteLogs(t, s.scope.ProtocolAddress, hash, block.Hash, token, key, cipher, clue)
		// Both CommitmentsInserted and NoteOutputs begin with startLeafIndex.
		for _, l := range logs[1:3] {
			binary.BigEndian.PutUint32(l.Data[28:32], uint32(i))
		}
		for _, l := range logs {
			l.TxIndex = uint(i)
			l.Index += uint(i * len(logs))
		}
		one := compactFixture(t, block, &types.Receipt{TxHash: hash, Logs: logs})
		if i == 0 {
			page = one
			page.Direction = "backward"
		} else {
			tx := one.Blocks[0].Transactions[0]
			tx.TxIndex = uint(i)
			page.Blocks[0].Transactions = append(page.Blocks[0].Transactions, tx)
		}
	}
	root, paths := compactTestPaths(t, keys)
	anchor := map[string]any{"treeId": 1, "root": root, "leafCount": count, "block": block}
	type request struct {
		ID     uint64
		Method string
		Params []json.RawMessage
	}
	var fault atomic.Value
	var events, proofs, roots, spent, audits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		batch := body[0] == '['
		if !batch {
			body = append(append([]byte{'['}, body...), ']')
		}
		var requests []request
		if err := json.Unmarshal(body, &requests); err != nil || len(requests) > 20 || len(requests) == 0 {
			t.Error("invalid request", err, len(requests))
			return
		}
		failure := fault.Load().(string)
		var responses []map[string]any
		for _, q := range requests {
			response := map[string]any{"apiVersion": "v1", "protocolVersion": "1", "deployment": pins}
			var result any = response
			switch q.Method {
			case "invisi_getStatus":
				response["indexedHead"] = block
			case "invisi_getEvents":
				events.Add(1)
				result = page
			case "invisi_getRoots":
				roots.Add(1)
				result = []any{anchor}
			case "invisi_getMembership":
				var index int
				var gotRoot common.Hash
				if batch == (failure == "standalone") || json.Unmarshal(q.Params[1], &index) != nil || json.Unmarshal(q.Params[2], &gotRoot) != nil || gotRoot != root {
					t.Error("wrong compact proof request")
					return
				}
				path := slices.Clone(paths[index])
				if failure == "path" && index == count-1 {
					path[1] = common.HexToHash("0xff")
				}
				result = map[string]any{"anchor": anchor, "leafIndex": index, "commitment": keys[index], "siblings": path}
			case "invisi_readChainState":
				var input struct {
					Kind, Block string
					Address     common.Address
					Data        hexutil.Bytes
				}
				if err := json.Unmarshal(q.Params[0], &input); err != nil {
					t.Error(err)
					return
				}
				switch input.Kind {
				case "header":
					header := base.head
					if failure == "fork" && proofs.Load() == 2 {
						header = types.CopyHeader(header)
						header.Extra = []byte{42}
					}
					response["header"], response["headerHash"] = header, header.Hash()
				case "code":
					response["data"] = "0x6000"
					if batch {
						audits.Add(1)
						if failure == "runtime" {
							response["data"] = "0x6001"
						}
					}
				case "call":
					data, err := base.CallContract(r.Context(), ethereum.CallMsg{To: &input.Address, Data: input.Data}, base.head.Number)
					if err != nil {
						t.Error(err)
						return
					}
					if batch && failure == "spent" && len(requests) == 1 {
						data[31] = 2
					}
					response["data"] = hexutil.Bytes(data)
				default:
					t.Error("unexpected chain read", input.Kind)
				}
			default:
				t.Error("unexpected RPC", q.Method)
			}
			responses = append(responses, map[string]any{"jsonrpc": "2.0", "id": q.ID, "result": result})
		}
		if !batch {
			_ = json.NewEncoder(w).Encode(responses[0])
			return
		}
		if requests[0].Method == "invisi_getMembership" {
			proofs.Add(1)
			if len(requests) == 1 && failure == "missing" {
				responses = responses[:0]
			}
			if len(requests) > 1 {
				switch failure {
				case "duplicate":
					responses[1]["id"] = responses[0]["id"]
				case "crossed":
					responses[0]["result"], responses[1]["result"] = responses[1]["result"], responses[0]["result"]
				}
			}
		} else if len(requests) != 3 {
			spent.Add(1)
		}
		slices.Reverse(responses)
		_ = json.NewEncoder(w).Encode(responses)
	}))
	defer server.Close()
	client, err := protocolrpc.NewProtocolRpcClient(server.URL+"/v1", protocolrpc.ClientOptions{Deployment: &pins})
	if err != nil {
		t.Fatal(err)
	}
	provider, err := protocolrpc.NewTrustedProvider(client, s.protocol.Context())
	if err != nil {
		t.Fatal(err)
	}
	s.options.Provider = provider
	s.rpc = client.WithProvider(provider)
	s.options.Store = NewMemoryWalletStore()
	s.publicHistory, err = NewPublicHistory(PublicHistoryOptions{Protocol: s.protocol, Provider: provider, ProtocolRPC: s.rpc})
	if err != nil {
		t.Fatal(err)
	}
	options := ScanOptions{FromBlock: &block.Number, InventoryOnly: true}
	for _, failure := range []string{"missing", "duplicate", "crossed", "path", "fork", "runtime", "spent", "ok", "repeat"} {
		fault.Store(failure)
		proofs.Store(0)
		roots.Store(0)
		spent.Store(0)
		audits.Store(0)
		res, err := s.ScanHistory(ctx, testDeliveryDecryptor(s), options)
		saved, readErr := s.options.Store.ReadSnapshot(ctx, s.scope)
		if readErr != nil {
			t.Fatal(readErr)
		}
		if failure != "ok" && failure != "repeat" {
			if err == nil || res.AddedNotes != 0 || len(saved.Notes) != 0 || len(saved.Scan.Coverage) != 0 {
				t.Fatal("partial page committed", failure, err, res.AddedNotes, len(saved.Notes), saved.Scan.Coverage)
			}
			continue
		}
		if err != nil || len(saved.Notes) != count || !slices.Equal(saved.Scan.Coverage, []CoverageRange{{block.Number, block}}) || saved.CheckedThrough == nil || *saved.CheckedThrough != block {
			t.Fatal("verified retry", failure, err, res.AddedNotes, len(saved.Notes), saved.Scan.Coverage)
		}
		if failure == "ok" && (res.AddedNotes != count || roots.Load() != 1 || proofs.Load() != 2 || spent.Load() != 2 || audits.Load() != 1) {
			t.Fatal("unexpected discovery work", res.AddedNotes, roots.Load(), proofs.Load(), spent.Load())
		}
		if failure == "repeat" && (res.AddedNotes != 0 || proofs.Load() != 0 || events.Load() != 1) {
			t.Fatal("repeat scan duplicated deliveries", res.AddedNotes, proofs.Load(), events.Load())
		}
	}

	spent.Store(0)
	if err := s.RefreshState(ctx); err != nil {
		t.Fatal(err)
	}
	saved, err := s.options.Store.ReadSnapshot(ctx, s.scope)
	if err != nil || saved.PreparationSnapshot == nil || len(saved.PreparationSnapshot.Memberships) != count || spent.Load() != 2 || proofs.Load() != 0 {
		t.Fatal("full refresh failed to capture grouped observations", err, spent.Load(), proofs.Load())
	}

	// An ordinary membership call or another client's index must not silently
	// opt into the same-publisher compact trust boundary.
	fault.Store("standalone")
	other, err := protocolrpc.NewProtocolRpcClient(server.URL+"/v1", protocolrpc.ClientOptions{Deployment: &pins})
	if err != nil {
		t.Fatal(err)
	}
	if provider.TrustsCompactEvents(other) || !provider.TrustsCompactEvents(s.rpc) {
		t.Fatal("publisher identity did not follow the originating client")
	}
	inputs := []protocolrpc.MembershipInput{{TreeID: 1, LeafIndex: 0, Commitment: keys[0]}, {TreeID: 1, LeafIndex: 1, Commitment: keys[1]}}
	if _, err := s.rpc.GetMemberships(ctx, s.protocol.Context(), inputs, block); err != nil {
		t.Fatal(err)
	}
	if _, err := other.WithProvider(provider).GetEventMemberships(ctx, s.protocol.Context(), inputs, block, block.Number); err != nil {
		t.Fatal(err)
	}
}
