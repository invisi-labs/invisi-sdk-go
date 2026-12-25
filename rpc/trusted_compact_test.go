package rpc

import (
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

func TestCompactDeploymentAndSpentReadsAreFenced(t *testing.T) {
	ctx := t.Context()
	header := &types.Header{Number: big.NewInt(10), Difficulty: big.NewInt(0)}
	block, _ := canonicalHeader(header)
	pins := ProtocolDeployment{
		ChainID:  "1",
		Protocol: ContractDeployment{Address: common.HexToAddress("1"), RuntimeCodeHash: crypto.Keccak256Hash([]byte{1})},
		Registry: &ContractDeployment{Address: common.HexToAddress("2"), RuntimeCodeHash: crypto.Keccak256Hash([]byte{2})},
	}
	var failure atomic.Value
	var spentReads atomic.Int32
	type request struct {
		ID     uint64
		Method string
		Params []trustedRequest
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var raw json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
			t.Error(err)
			return
		}
		batch := raw[0] == '['
		if !batch {
			raw = append(append([]byte{'['}, raw...), ']')
		}
		var reqs []request
		if err := json.Unmarshal(raw, &reqs); err != nil {
			t.Error(err)
			return
		}
		mode := failure.Load().(string)
		var rows []map[string]any
		for _, req := range reqs {
			input := req.Params[0]
			if req.Method != "invisi_readChainState" || input.Block != "0xa" {
				t.Error("unpinned read", req)
				return
			}
			out := trustedResponse{APIVersion: "v1", ProtocolVersion: "1", Deployment: pins}
			switch input.Kind {
			case "header":
				h := types.CopyHeader(header)
				if mode == "fork-before" || mode == "fork-after" && spentReads.Load() > 0 {
					h.Extra = []byte{0xff}
				}
				out.Header, out.HeaderHash = h, h.Hash()
			case "code":
				out.Data = []byte{input.Address[19]}
				if mode == "registry-code" && input.Address == pins.Registry.Address {
					out.Data = []byte{3}
				}
			case "call":
				out.Data = make([]byte, 32)
				switch {
				case slices.Equal(input.Data, crypto.Keccak256([]byte("VERSION()"))[:4]):
					out.Data[31] = 1
					if mode == "version" {
						out.Data[31] = 2
					}
				case slices.Equal(input.Data, crypto.Keccak256([]byte("addressRegistry()"))[:4]):
					copy(out.Data[12:], pins.Registry.Address[:])
					if mode == "registry-address" {
						out.Data[0] = 1
					}
				case len(input.Data) == 36 && slices.Equal(input.Data[:4], crypto.Keccak256([]byte("isNullifierSpent(bytes32)"))[:4]):
					spentReads.Add(1)
					out.Data[31] = input.Data[35] % 2
					if mode == "pins" {
						out.ProtocolVersion = "2"
					}
				default:
					t.Error("unexpected call", input)
				}
			default:
				t.Error("unexpected read", input)
			}
			rows = append(rows, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": out})
		}
		if !batch {
			_ = json.NewEncoder(w).Encode(rows[0])
			return
		}
		slices.Reverse(rows)
		_ = json.NewEncoder(w).Encode(rows)
	}))
	defer server.Close()
	client, err := NewProtocolRpcClient(server.URL+"/v1", ClientOptions{Deployment: &pins})
	if err != nil {
		t.Fatal(err)
	}
	provider, err := NewTrustedProvider(client, DeploymentContext{1, pins.Protocol.Address})
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"ok", "registry-address", "registry-code", "version", "fork-before"} {
		failure.Store(mode)
		if err := provider.ValidateCompactDeployment(ctx, pins, *block); (err == nil) != (mode == "ok") {
			t.Fatal(mode, err)
		}
	}
	ids := []common.Hash{common.HexToHash("1"), common.HexToHash("2")}
	for _, mode := range []string{"ok", "pins", "fork-before", "fork-after"} {
		failure.Store(mode)
		spentReads.Store(0)
		got, err := provider.GetCompactSpent(ctx, ids, *block)
		if mode == "ok" {
			if err != nil || !slices.Equal(got, []bool{true, false}) {
				t.Fatal("spent order", got, err)
			}
		} else if err == nil || got != nil || mode == "fork-before" && spentReads.Load() != 0 {
			t.Fatal("invalid batch escaped", mode, got, err)
		}
	}
}
