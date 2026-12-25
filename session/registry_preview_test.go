package session

import (
	"bytes"
	"context"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/invisi-labs/invisi-sdk-go/protocol/contracts"
	"github.com/invisi-labs/invisi-sdk-go/rpc"
	"github.com/invisi-labs/invisi-sdk-go/sdk"
)

type registrationAudit struct {
	sdk.Provider
	reads []string
	reorg bool
}

func (p *registrationAudit) ChainID(ctx context.Context) (*big.Int, error) {
	p.reads = append(p.reads, "chain")
	return p.Provider.ChainID(ctx)
}
func (p *registrationAudit) HeaderByNumber(ctx context.Context, n *big.Int) (*types.Header, error) {
	p.reads = append(p.reads, "header")
	h, err := p.Provider.HeaderByNumber(ctx, n)
	if p.reorg && n != nil {
		h = types.CopyHeader(h)
		h.Extra = []byte{1}
	}
	return h, err
}
func (p *registrationAudit) CodeAt(ctx context.Context, a common.Address, n *big.Int) ([]byte, error) {
	p.reads = append(p.reads, "code:"+hexutil.EncodeBig(n))
	return p.Provider.CodeAt(ctx, a, n)
}
func (p *registrationAudit) CallContract(ctx context.Context, m ethereum.CallMsg, n *big.Int) ([]byte, error) {
	parsed, _ := contracts.InvisiAddressRegistryMetaData.GetAbi()
	method, e := parsed.MethodById(m.Data)
	name := "binding"
	if e == nil {
		name = method.Name
	}
	p.reads = append(p.reads, name+":"+hexutil.EncodeBig(n))
	return p.Provider.CallContract(ctx, m, n)
}

func TestRegistrationPreviewTrustedReadsAndIndependentExport(t *testing.T) {
	ctx := context.Background()
	s, _, _ := testSession(t)
	independent := testRegistry(t, s, false)
	harness := registryProvider(independent)
	audit := &registrationAudit{Provider: harness.Provider}
	harness.Provider = audit
	d := s.protocol.Deployment()
	d.Registry = &harness.deployment
	var count atomic.Int32
	var nonce atomic.Uint64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			ID     uint64
			Method string
			Params []struct {
				Kind, Block string
				Address     common.Address
				Data        hexutil.Bytes
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil || q.Method != "invisi_readChainState" || len(q.Params) != 1 {
			t.Error("unexpected registration RPC", err)
			return
		}
		req := q.Params[0]
		count.Add(1)
		result := map[string]any{"apiVersion": "v1", "protocolVersion": "1", "deployment": d}
		switch req.Kind {
		case "header":
			if req.Block != "latest" {
				t.Error("unexpected trusted header", req.Block)
			}
			h := fixtureHeader(10, 100)
			result["header"], result["headerHash"] = h, h.Hash()
		case "call":
			abi, _ := contracts.InvisiAddressRegistryMetaData.GetAbi()
			data, _ := abi.Pack("nonceOf", common.BytesToHash(s.wallet.OwnerAddress().Bytes()))
			if req.Block != "0xa" || req.Address != d.Registry.Address || !bytes.Equal(req.Data, data) {
				t.Error("expected pinned nonce lookup")
			}
			result["data"] = common.BigToHash(new(big.Int).SetUint64(nonce.Load())).Hex()
		default:
			t.Error("unexpected trusted read", req.Kind)
		}
		json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": q.ID, "result": result})
	}))
	defer server.Close()
	client, err := rpc.NewProtocolRpcClient(server.URL+"/v1", rpc.ClientOptions{Deployment: &d})
	if err != nil {
		t.Fatal(err)
	}
	trusted, err := rpc.NewTrustedProvider(client, s.protocol.Context())
	if err != nil {
		t.Fatal(err)
	}
	pool, err := sdk.NewProtocol(d)
	if err != nil {
		t.Fatal(err)
	}
	registry, err := sdk.NewAddressRegistry(pool, trusted)
	if err != nil {
		t.Fatal(err)
	}
	preview, estimate, err := registry.PreviewDirect(ctx, s.wallet)
	if err != nil {
		t.Fatal(err)
	}
	if count.Load() != 2 || preview.Status() != "preview" || preview.Preview().Deadline != 400 || estimate.To != d.Registry.Address || estimate.Value.Sign() != 0 {
		t.Fatal("unexpected estimate", count.Load())
	}
	if _, err = preview.ExportTransaction(ctx); err == nil {
		t.Fatal("unverified preview exported")
	}
	if _, _, err = preview.RestoreAndExport(ctx, registry); err == nil {
		t.Fatal("trusted provider accepted for export")
	}
	original := bytes.Clone(estimate.Data)
	estimate.Data[0] ^= 1
	estimate.Value.SetUint64(1)
	exported, call, err := preview.RestoreAndExport(ctx, independent)
	if err != nil || !bytes.Equal(call.Data, original) || call.To != estimate.To || call.Value.Sign() != 0 {
		t.Fatal("independent call mismatch", err)
	}
	if count.Load() != 2 || !reflect.DeepEqual(audit.reads, []string{"header", "chain", "code:0xa", "binding:0xa", "nonceOf:0xa", "header"}) {
		t.Fatal("unexpected independent reads", audit.reads)
	}
	if _, _, err = preview.RestoreAndExport(ctx, independent); err == nil {
		t.Fatal("preview reused")
	}
	if _, err = exported.ExportTransaction(ctx); err == nil {
		t.Fatal("second export accepted")
	}
	tracked, err := exported.TrackTransaction(ctx, common.HexToHash("1"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tracked.TrackTransaction(ctx, common.HexToHash("2")); err == nil {
		t.Fatal("replaced tracked transaction")
	}
	nonce.Store(1)
	if _, _, err = registry.PreviewDirect(ctx, s.wallet); err == nil {
		t.Fatal("registered wallet accepted")
	}
	other := trusted.PinnedDeployment()
	other.Registry.RuntimeCodeHash = common.HexToHash("2")
	otherPool, _ := sdk.NewProtocol(other)
	mismatched, _ := sdk.NewAddressRegistry(otherPool, trusted)
	if _, _, err = mismatched.PreviewDirect(ctx, s.wallet); err == nil || count.Load() != 4 {
		t.Fatal("mismatched trusted pins were read")
	}
}

func TestRegistrationPreviewIndependentFreshness(t *testing.T) {
	ctx := context.Background()
	s, _, _ := testSession(t)
	registry := testRegistry(t, s, false)
	harness := registryProvider(registry)
	audit := &registrationAudit{Provider: harness.Provider}
	harness.Provider = audit
	preview, _, err := registry.PreviewDirect(ctx, s.wallet)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(audit.reads, []string{"header", "chain", "code:0xa", "binding:0xa", "isRegistered:0xa", "nonceOf:0xa", "header"}) {
		t.Fatal("unexpected independent preview reads", audit.reads)
	}
	audit.reorg = true
	if _, _, err = registry.PreviewDirect(ctx, s.wallet); err == nil {
		t.Fatal("reorg during preview accepted")
	}
	if _, _, err = preview.RestoreAndExport(ctx, registry); err == nil {
		t.Fatal("reorg during export accepted")
	}
	audit.reorg = false
	harness.Provider = registryNonceProvider{Provider: audit, nonce: 1}
	if _, _, err = preview.RestoreAndExport(ctx, registry); err == nil {
		t.Fatal("stale nonce accepted")
	}
	harness.Provider = registryBindingProvider{Provider: audit, selected: common.HexToAddress("0x9999")}
	if _, _, err = preview.RestoreAndExport(ctx, registry); err == nil {
		t.Fatal("changed registry accepted")
	}
	harness.Provider = audit
	audit.Provider.(fundingProvider).head.Time = 401
	if _, _, err = preview.RestoreAndExport(ctx, registry); err == nil {
		t.Fatal("expired preview exported")
	}
}

func TestRegistrationPreviewConcurrentExport(t *testing.T) {
	ctx := context.Background()
	s, _, _ := testSession(t)
	registry := testRegistry(t, s, false)
	preview, _, err := registry.PreviewDirect(ctx, s.wallet)
	if err != nil {
		t.Fatal(err)
	}
	results := make(chan error, 8)
	for range cap(results) {
		go func() { _, _, err := preview.RestoreAndExport(ctx, registry); results <- err }()
	}
	successes := 0
	for range cap(results) {
		if <-results == nil {
			successes++
		}
	}
	if successes != 1 {
		t.Fatal("expected one export, got", successes)
	}
}
