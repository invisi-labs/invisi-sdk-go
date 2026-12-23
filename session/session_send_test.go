package session

import (
	"context"
	"errors"
	"math/big"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/event"

	protocolrpc "github.com/invisi-labs/invisi-sdk-go/rpc"
	sdk "github.com/invisi-labs/invisi-sdk-go/sdk"
)

type sendingProvider struct {
	sessionProvider
	mu      sync.Mutex
	sent    []*types.Transaction
	sendErr error
	entered chan struct{}
	release chan struct{}
}

func (p *sendingProvider) PendingCodeAt(ctx context.Context, address common.Address) ([]byte, error) {
	return p.CodeAt(ctx, address, nil)
}
func (p *sendingProvider) PendingNonceAt(context.Context, common.Address) (uint64, error) {
	return 7, nil
}
func (p *sendingProvider) SuggestGasPrice(context.Context) (*big.Int, error) {
	return big.NewInt(100), nil
}
func (p *sendingProvider) SuggestGasTipCap(context.Context) (*big.Int, error) {
	return big.NewInt(1), nil
}

func (p *sendingProvider) EstimateGas(context.Context, ethereum.CallMsg) (uint64, error) {
	panic("SDK must not request transaction gas simulation")
}
func (p *sendingProvider) SendTransaction(_ context.Context, tx *types.Transaction) error {
	if p.entered != nil {
		close(p.entered)
		<-p.release
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sent = append(p.sent, tx)
	return p.sendErr
}
func (p *sendingProvider) FilterLogs(context.Context, ethereum.FilterQuery) ([]types.Log, error) {
	return nil, nil
}
func (p *sendingProvider) SubscribeFilterLogs(context.Context, ethereum.FilterQuery, chan<- types.Log) (ethereum.Subscription, error) {
	return event.NewSubscription(func(quit <-chan struct{}) error { <-quit; return nil }), nil
}
func readySendingOperation(t *testing.T) (*WalletSession, *Operation, *sendingProvider) {
	t.Helper()
	ctx := context.Background()
	session, token, _ := testSession(t)
	provider := &sendingProvider{sessionProvider: session.options.Provider.(sessionProvider)}
	session.options.Provider = provider
	key, _ := crypto.HexToECDSA(strings.Repeat("0", 63) + "1")
	session.options.Signer, _ = bind.NewKeyedTransactorWithChainID(key, big.NewInt(31337))
	session.options.Signer.GasLimit = 123456
	address, _ := session.wallet.GetAddress()
	operation, err := session.PrepareTransfer(ctx, sdk.TransferPreparation{TokenAddress: token, Outputs: testOutputs(session, []testPaymentOutput{{To: address, Amount: big.NewInt(30)}})})
	if err != nil {
		t.Fatal(err)
	}
	operation, err = authorizeForTest(operation, ctx)
	if err != nil {
		t.Fatal(err)
	}
	operation, err = operation.Prove(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return session, operation, provider
}
func TestSessionSendDelegatesToGethAndTracksHash(t *testing.T) {
	session, ready, provider := readySendingOperation(t)
	transaction, err := session.SendTransaction(context.Background(), ready)
	if err != nil {
		t.Fatal(err)
	}
	if len(provider.sent) != 1 || provider.sent[0] != transaction || transaction.Nonce() != 7 || transaction.Gas() != 123456 {
		t.Fatal("geth transaction was not returned unchanged")
	}
	state, _ := session.options.Store.ReadSnapshot(context.Background(), session.scope)
	record := state.Operations[ready.ID()]
	if !record.Externalized || record.TransactionHash != transaction.Hash() || record.Status != "uncertain" {
		t.Fatalf("hash not tracked: %+v", record)
	}
	if _, err = session.SendTransaction(context.Background(), ready); err == nil {
		t.Fatal("stale handle sent twice")
	}
}
func TestSessionPlainCallLeavesOperationAssociationToApplication(t *testing.T) {
	session, ready, _ := readySendingOperation(t)
	call, err := ready.ExportTransaction(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	transaction, err := session.SendTransaction(context.Background(), call, TransactionOptions{GasLimit: 200000, Nonce: big.NewInt(12)})
	if err != nil {
		t.Fatal(err)
	}
	if transaction.Nonce() != 12 || transaction.Gas() != 200000 {
		t.Fatal("geth overrides ignored")
	}
	state, _ := session.options.Store.ReadSnapshot(context.Background(), session.scope)
	if state.Operations[ready.ID()].TransactionHash != (common.Hash{}) {
		t.Fatal("plain call inferred operation association")
	}
	call.To = common.Address{1}
	if _, err = session.SendTransaction(context.Background(), call); err == nil {
		t.Fatal("wrong protocol accepted")
	}
}
func TestSessionRejectsOverlappingManagedSend(t *testing.T) {
	session, ready, provider := readySendingOperation(t)
	provider.entered = make(chan struct{})
	provider.release = make(chan struct{})
	done := make(chan error, 1)
	go func() { _, err := session.SendTransaction(context.Background(), ready); done <- err }()
	<-provider.entered
	if _, err := session.SendTransaction(context.Background(), ready); err == nil {
		t.Fatal("overlapping send accepted")
	}
	close(provider.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

type rejectingAssociationStore struct{ WalletStore }

func (s rejectingAssociationStore) Update(ctx context.Context, scope WalletScope, apply func(*WalletState) error) error {
	return s.WalletStore.Update(ctx, scope, func(state *WalletState) error {
		if err := apply(state); err != nil {
			return err
		}
		for _, record := range state.Operations {
			if record.TransactionHash != (common.Hash{}) {
				return errors.New("storage association failed")
			}
		}
		return nil
	})
}
func TestManagedSendWithholdsTransactionWhenTrackingFails(t *testing.T) {
	session, ready, provider := readySendingOperation(t)
	store := rejectingAssociationStore{session.options.Store}
	session.options.Store = store
	ready.session.options.Store = store
	transaction, err := session.SendTransaction(context.Background(), ready)
	if transaction == nil || err == nil || !strings.Contains(err.Error(), transaction.Hash().Hex()) || len(provider.sent) != 0 {
		t.Fatalf("untracked transaction sent or hash missing: %v %v", transaction, err)
	}
	state, _ := store.ReadSnapshot(context.Background(), session.scope)
	if !state.Operations[ready.ID()].Externalized {
		t.Fatal("tracking failure released exposure guard")
	}
	for _, note := range state.Notes {
		if note.ReservedBy == "" {
			t.Fatal("broadcast input released")
		}
	}
}
func TestManagedExportRejectsExpiredOperation(t *testing.T) {
	_, ready, provider := readySendingOperation(t)
	provider.head.Time = ready.plan.Deadline + 1
	if _, err := ready.ExportTransaction(context.Background()); err == nil {
		t.Fatal("expired operation exported")
	}
}

func TestSendRejectsMissingGasLimitBeforeExport(t *testing.T) {
	s, op, provider := readySendingOperation(t)
	s.options.Signer.GasLimit = 0
	before, _ := s.options.Store.ReadSnapshot(context.Background(), s.scope)
	_, err := s.SendTransaction(context.Background(), op)
	after, _ := s.options.Store.ReadSnapshot(context.Background(), s.scope)
	if err == nil || err.Error() != "transaction gas limit must be supplied by the caller" || provider.sent != nil || !reflect.DeepEqual(before, after) {
		t.Fatal(err, "missing budget caused side effects")
	}
}

func TestManagedSendLostAcknowledgementKeepsOriginalHashAndReservation(t *testing.T) {
	ctx := t.Context()
	s, op, p := readySendingOperation(t)
	p.sendErr = errors.New("acknowledgement lost")
	tx, err := s.SendTransaction(ctx, op)
	if !errors.Is(err, p.sendErr) || tx == nil || len(p.sent) != 1 || p.sent[0] != tx {
		t.Fatal("expected one uncertain dispatch", err)
	}
	resumed, err := s.Resume(ctx, op.ID())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.SendTransaction(ctx, resumed); err == nil || len(p.sent) != 1 {
		t.Fatal("recovery resubmitted the signed transaction", err)
	}
	if _, err = resumed.TrackTransaction(ctx, common.Hash{1}); err == nil {
		t.Fatal("replaced a known transaction hash")
	}
	if _, err = resumed.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	state, err := s.options.Store.ReadSnapshot(ctx, s.scope)
	if err != nil {
		t.Fatal(err)
	}
	record := state.Operations[op.ID()]
	if !record.Externalized || record.Status != "uncertain" || record.TransactionHash != tx.Hash() || len(state.Notes) != 1 {
		t.Fatal("lost original tracking identity after reopening")
	}
	for _, n := range state.Notes {
		if n.ReservedBy != op.ID() {
			t.Fatal("uncertain send released its input")
		}
	}
}

func TestManagedSendRechecksRevisionAndNativeBranchAfterSigning(t *testing.T) {
	for _, change := range []string{"revision", "worker", "branch"} {
		t.Run(change, func(t *testing.T) {
			ctx := t.Context()
			s, op, p := readySendingOperation(t)
			sign := s.options.Signer.Signer
			signed := false
			s.options.Signer.Signer = func(a common.Address, tx *types.Transaction) (*types.Transaction, error) {
				out, err := sign(a, tx)
				if err != nil {
					t.Fatal(err)
				}
				signed = true
				switch change {
				case "revision":
					err = s.options.Store.Update(ctx, s.scope, func(*WalletState) error { return nil })
				case "worker":
					_, err = s.Resume(ctx, op.ID())
				case "branch":
					p.head = types.CopyHeader(p.head)
					p.head.Extra = []byte{42}
				}
				if err != nil {
					t.Fatal(err)
				}
				return out, nil
			}
			if tx, err := s.SendTransaction(ctx, op); !signed || err == nil || tx != nil || len(p.sent) != 0 {
				t.Fatal("dispatched a transaction after authority changed", err)
			}
		})
	}
}

func TestManagedSendRejectsForkDuringSigning(t *testing.T) {
	ctx := t.Context()
	s, op, p := readySendingOperation(t)
	h, err := NewPublicHistory(PublicHistoryOptions{Mode: CompactHistory, Provider: p, Protocol: s.protocol, ProtocolRPC: s.rpc})
	if err != nil {
		t.Fatal(err)
	}
	s.publicHistory = h
	op.session.publicHistory = h
	head := protocolrpc.CanonicalBlock{Number: 10, Hash: p.head.Hash(), ParentHash: p.head.ParentHash, Timestamp: p.head.Time}
	if err = PutPublicPage(ctx, h.Store(), h.Key(), PublicPage{Range: BlockRange{1, 10}, Block: head}, 0); err != nil {
		t.Fatal(err)
	}
	if err = s.options.Store.Update(ctx, s.scope, func(v *WalletState) error {
		v.Scan = PrivateScanState{Compact: true, Coverage: []CoverageRange{{1, head}}, IndexedHead: &head}
		v.DiscoveryThrough = &head
		v.ObservedThrough = &head
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	sign := s.options.Signer.Signer
	changed := false
	s.options.Signer.Signer = func(a common.Address, tx *types.Transaction) (*types.Transaction, error) {
		signed, err := sign(a, tx)
		if err != nil {
			return nil, err
		}
		p.head = types.CopyHeader(p.head)
		p.head.Extra = []byte{99}
		if e := s.RefreshStateWithOptions(ctx, StateRefreshOptions{InventoryOnly: true}); e != ErrPublicHistoryReorg {
			t.Fatalf("expected reorg, got %v", e)
		}
		changed = compactStatus(t, s).Invalidated
		return signed, nil
	}
	tx, err := s.SendTransaction(ctx, op)
	if !changed {
		t.Fatal("wallet not invalidated", err)
	}
	if err == nil || tx != nil || len(p.sent) != 0 {
		t.Errorf("wallet invalidated before dispatch, mock backend sends=%d, tx!=nil=%v err=%v", len(p.sent), tx != nil, err)
	}
}

func TestManagedSendRetainsSignedHashIfBranchChangesAfterJournalWrite(t *testing.T) {
	ctx := t.Context()
	s, op, p := readySendingOperation(t)
	original := s.options.Store
	changed := false
	s.options.Store = afterFrozenStore{WalletStore: original, onFrozen: func() {
		changed = true
		p.head = types.CopyHeader(p.head)
		p.head.Extra = []byte{77}
	}}
	tx, err := s.SendTransaction(ctx, op)
	if !changed || tx != nil || !errors.Is(err, ErrPublicHistoryReorg) || len(p.sent) != 0 {
		t.Fatal("failed to stop dispatch after the journal write", err)
	}
	s.options.Store = original
	state, err := original.ReadSnapshot(ctx, s.scope)
	if err != nil {
		t.Fatal(err)
	}
	record := state.Operations[op.ID()]
	if !record.Externalized || record.Status != "uncertain" || record.TransactionHash == (common.Hash{}) || len(state.Notes) != 1 {
		t.Fatal("lost the signed hash before reconciliation")
	}
	for _, n := range state.Notes {
		if n.ReservedBy != op.ID() {
			t.Fatal("released original reservation after signer received the call")
		}
	}
	resumed, err := s.Resume(ctx, op.ID())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SendTransaction(ctx, resumed); err == nil || len(p.sent) != 0 {
		t.Fatal("restored send authority for an externally signed payment")
	}
}
