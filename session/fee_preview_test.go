package session

import (
	"context"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/invisi-labs/invisi-sdk-go/primitives"
	"github.com/invisi-labs/invisi-sdk-go/protocol"
	protocolrpc "github.com/invisi-labs/invisi-sdk-go/rpc"
	"github.com/invisi-labs/invisi-sdk-go/rpc/broadcaster"
	"github.com/invisi-labs/invisi-sdk-go/sdk"
)

func TestFeePreviewDetachedFromPreparation(t *testing.T) {
	ctx := context.Background()
	s, token, prover := testSession(t)
	address, _ := s.wallet.GetAddress()
	outputs := testOutputs(s, []testPaymentOutput{{To: address, Amount: big.NewInt(12)}, {To: address, Amount: big.NewInt(15)}})
	transfer := sdk.TransferPreparation{TokenAddress: token, Outputs: outputs}
	before, _ := s.fencedSnapshot(ctx)
	for range 2 {
		preview, err := s.PreviewTransferFee(ctx, transfer)
		if err != nil {
			t.Fatal(err)
		}
		intent, err := broadcaster.DecodeIntent(preview.Intent)
		if err != nil || intent.Token != token || intent.Deadline.Uint64() != preview.Deadline || preview.ProofCapacity == 0 || !preview.Gas.Available {
			t.Fatal("missing transfer preview", err)
		}
	}
	shield, err := s.PreviewShieldFee(ctx, sdk.ShieldPreparation{TokenAddress: token, Outputs: outputs, Funding: sdk.FundingSource{Payer: s.scope.OwnerAddress, Amount: big.NewInt(27)}})
	if err != nil || shield.ProofCapacity != 0 || len(shield.Intent) == 0 {
		t.Fatal("invalid shield preview", err)
	}
	after, _ := s.fencedSnapshot(ctx)
	if !reflect.DeepEqual(before, after) || len(prover.requests) != 0 {
		t.Fatal("preview mutated the wallet or proved an operation")
	}
	if _, err = s.PrepareTransfer(ctx, transfer); err != nil {
		t.Fatal(err)
	}
	if _, err = s.PreviewTransferFee(ctx, transfer); err == nil {
		t.Fatal("preview selected reserved input")
	}
	if _, err = s.PrepareTransfer(ctx, transfer); err == nil {
		t.Fatal("reserved twice")
	}
	state, _ := s.fencedSnapshot(ctx)
	if len(state.Operations) != 1 {
		t.Fatal("expected one actual preparation")
	}
}

type previewAudit struct {
	calls, paths, facts                                     atomic.Int32
	spent, malformed, badCode, changeWallet, expired, reorg atomic.Bool
}

// The session keeps its independent payment provider. Only its compact
// public history uses this local, pinned Protocol RPC.
func previewFixture(t *testing.T) (*WalletSession, sdk.TransferPreparation, *previewAudit, *independentStateProvider) {
	t.Helper()
	ctx := context.Background()
	s, token, _ := testSession(t)
	base := s.options.Provider.(sessionProvider)
	independent := &independentStateProvider{Provider: base}
	s.options.Provider = independent
	s.rpc = s.rpc.WithProvider(independent)
	state, _ := s.fencedSnapshot(ctx)
	d := s.protocol.Deployment()
	audit := new(previewAudit)
	type request struct {
		ID     uint64
		Method string
		Params []json.RawMessage
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		audit.calls.Add(1)
		var raw json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
			t.Error(err)
			return
		}
		var qs []request
		batch := raw[0] == '['
		if !batch {
			raw = append(append([]byte{'['}, raw...), ']')
		}
		if err := json.Unmarshal(raw, &qs); err != nil {
			t.Error(err)
			return
		}
		var rows []any
		for _, q := range qs {
			claims := map[string]any{"apiVersion": "v1", "protocolVersion": "1", "deployment": d}
			var result any = claims
			switch q.Method {
			case "invisi_readChainState":
				var req struct {
					Kind, Block string
					Address     common.Address
					Data        hexutil.Bytes
				}
				if err := json.Unmarshal(q.Params[0], &req); err != nil {
					t.Error(err)
					return
				}
				switch req.Kind {
				case "header":
					h := fixtureHeader(10, 100)
					if req.Block != "latest" && audit.reorg.Load() {
						h.Extra = []byte{1}
					}
					claims["header"], claims["headerHash"] = h, h.Hash()
				case "code":
					claims["data"] = "0x6000"
					if audit.badCode.Load() {
						claims["data"] = "0x00"
					}
				case "call":
					abi, _ := protocol.ProtocolABI()
					method, err := abi.MethodById(req.Data[:4])
					if err != nil {
						t.Error(err)
						return
					}
					data, err := base.CallContract(ctx, ethereum.CallMsg{To: &req.Address, Data: req.Data}, big.NewInt(10))
					if err != nil {
						t.Error(err)
						return
					}
					if method.RawName == "rootHistory" && audit.expired.Swap(false) {
						data[31] = 0
					}
					if method.RawName == "isNullifierSpent" {
						audit.facts.Add(1)
						if audit.spent.Load() {
							data[31] = 1
						}
						if audit.malformed.Load() {
							data[31] = 2
						}
						if audit.changeWallet.Swap(false) {
							if err := s.options.Store.Update(ctx, s.scope, func(v *WalletState) error { return nil }); err != nil {
								t.Error(err)
							}
						}
					}
					claims["data"] = hexutil.Encode(data)
				default:
					t.Errorf("unexpected chain request %s", req.Kind)
				}
			case "invisi_getStatus":
				claims["indexedHead"] = *state.ObservedThrough
			case "invisi_getMembership", "invisi_getRoots":
				if q.Method == "invisi_getMembership" {
					audit.paths.Add(1)
				}
				result = retainedNoteFixture(base, *state.ObservedThrough, q.Method, q.Params)
			default:
				t.Errorf("unexpected RPC %s", q.Method)
			}
			rows = append(rows, map[string]any{"id": q.ID, "jsonrpc": "2.0", "result": result})
		}
		if batch {
			_ = json.NewEncoder(w).Encode(rows)
		} else {
			_ = json.NewEncoder(w).Encode(rows[0])
		}
	}))
	t.Cleanup(server.Close)
	client, err := protocolrpc.NewProtocolRpcClient(server.URL+"/v1", protocolrpc.ClientOptions{Deployment: &d})
	if err != nil {
		t.Fatal(err)
	}
	provider, err := protocolrpc.NewTrustedProvider(client, s.protocol.Context())
	if err != nil {
		t.Fatal(err)
	}
	s.publicHistory, err = NewPublicHistory(PublicHistoryOptions{Provider: provider, Protocol: s.protocol, ProtocolRPC: client})
	if err != nil {
		t.Fatal(err)
	}
	return s, sdk.TransferPreparation{TokenAddress: token, Withdrawal: &sdk.Withdrawal{To: s.scope.OwnerAddress, Amount: big.NewInt(100)}}, audit, independent
}

func TestTrustedFeePreviewReusesPathsButPaymentIsIndependent(t *testing.T) {
	ctx := context.Background()
	s, input, audit, independent := previewFixture(t)
	before, _ := s.fencedSnapshot(ctx)
	if _, err := s.PreviewTransferFee(ctx, input); err != nil {
		t.Fatal(err)
	}
	audit.calls.Store(0)
	if _, err := s.PreviewTransferFee(ctx, input); err != nil {
		t.Fatal(err)
	}
	if audit.calls.Load() != 4 || audit.paths.Load() != 1 || audit.facts.Load() != 2 || independent.calls.Load() != 0 {
		t.Fatalf("unexpected reads %d paths %d dynamic %d independent %d", audit.calls.Load(), audit.paths.Load(), audit.facts.Load(), independent.calls.Load())
	}
	audit.expired.Store(true)
	if _, err := s.PreviewTransferFee(ctx, input); err != nil || audit.paths.Load() != 2 {
		t.Fatal("expired root was not refreshed", err)
	}
	for _, fail := range []*atomic.Bool{&audit.spent, &audit.malformed, &audit.badCode, &audit.reorg} {
		fail.Store(true)
		if _, err := s.PreviewTransferFee(ctx, input); err == nil || audit.paths.Load() != 2 {
			t.Fatal("invalid trusted evidence accepted or retried", err)
		}
		fail.Store(false)
	}
	independent.spent.Store(true)
	if _, err := s.PrepareTransfer(ctx, input); err == nil || independent.calls.Load() == 0 {
		t.Fatal("payment skipped independent check", err)
	}
	after, _ := s.fencedSnapshot(ctx)
	if !reflect.DeepEqual(before, after) {
		t.Fatal("preview or rejected payment modified wallet")
	}
}

func TestTrustedFeePreviewAuditAndWalletFence(t *testing.T) {
	s, input, audit, _ := previewFixture(t)
	ctx := context.Background()
	audit.changeWallet.Store(true)
	if _, err := s.PreviewTransferFee(ctx, input); err == nil || !strings.Contains(err.Error(), "wallet changed") {
		t.Fatal("wallet revision change not detected", err)
	}
	if err := s.options.Store.Update(ctx, s.scope, func(v *WalletState) error {
		v.Scan.Compact = true
		v.CheckedThrough = v.ObservedThrough
		v.Scan.Inventory = &CompactInventory{Audit: *v.ObservedThrough}
		for k, n := range v.Notes {
			n.CheckedThrough = v.CheckedThrough
			v.Notes[k] = n
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	audit.calls.Store(0)
	if _, err := s.PreviewTransferFee(ctx, input); err != nil {
		t.Fatal(err)
	}
	if audit.calls.Load() != 3 || audit.paths.Load() != 1 || audit.facts.Load() != 1 {
		t.Fatal("repeated audited note reads", audit.calls.Load(), audit.paths.Load(), audit.facts.Load())
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.PreviewTransferFee(cancelled, input); err == nil {
		t.Fatal("cancelled preview succeeded")
	}
	if err := s.options.Store.Update(ctx, s.scope, func(v *WalletState) error { v.Scan.Generation++; return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PreviewTransferFee(ctx, input); err == nil || audit.calls.Load() != 3 {
		t.Fatal("stale branch used for preview", err)
	}
}

func TestFeePreviewRecipientLookupScopedToOneEstimate(t *testing.T) {
	ctx := context.Background()
	s, token, _ := testSession(t)
	state, _ := s.fencedSnapshot(ctx)
	address, _ := s.wallet.GetAddress()
	decoded, err := primitives.DecodeAddress(address)
	if err != nil {
		t.Fatal(err)
	}
	d := s.protocol.Deployment()
	d.Registry = &protocolrpc.ContractDeployment{Address: common.HexToAddress("0x3333333333333333333333333333333333333333"), RuntimeCodeHash: d.Protocol.RuntimeCodeHash, FromBlock: 1}
	s.protocol, err = sdk.NewProtocol(d)
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			ID     uint64
			Method string
		}
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil || q.Method != "invisi_getReceivingAddress" {
			t.Error("unexpected request", q, err)
			return
		}
		var out any
		if calls.Add(1) <= 2 {
			out = map[string]any{"ownerAddress": s.scope.OwnerAddress, "viewingPublicKey": hexutil.Encode(decoded.ViewingPublicKey), "clueKey": hexutil.Encode(decoded.ClueKey), "nonce": 1, "block": state.ObservedThrough}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": q.ID, "result": out})
	}))
	t.Cleanup(server.Close)
	client, err := protocolrpc.NewProtocolRpcClient(server.URL+"/v1", protocolrpc.ClientOptions{Deployment: &d})
	if err != nil {
		t.Fatal(err)
	}
	s.rpc = client.WithProvider(s.options.Provider)
	to := s.scope.OwnerAddress.Hex()
	input := sdk.ShieldPreparation{TokenAddress: token, Outputs: testOutputs(s, []testPaymentOutput{{To: to, Amount: big.NewInt(15)}, {To: to, Amount: big.NewInt(25)}}), Funding: sdk.FundingSource{Payer: s.scope.OwnerAddress, Amount: big.NewInt(40)}}
	for want := int32(1); want <= 2; want++ {
		if _, err := s.PreviewShieldFee(ctx, input); err != nil || calls.Load() != want {
			t.Fatal("recipient lookup count", calls.Load(), err)
		}
	}
	if _, err := s.PrepareShield(ctx, input); err == nil || calls.Load() <= 2 {
		t.Fatal("payment reused preview credentials")
	}
}
