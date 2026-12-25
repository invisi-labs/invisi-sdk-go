package session

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"reflect"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/invisi-labs/invisi-sdk-go/internal/transaction"
	"github.com/invisi-labs/invisi-sdk-go/primitives"
	"github.com/invisi-labs/invisi-sdk-go/protocol"
	"github.com/invisi-labs/invisi-sdk-go/protocol/receipts"
	protocolrpc "github.com/invisi-labs/invisi-sdk-go/rpc"
)

func spendFixture(t *testing.T) (*WalletSession, WalletState, PublicPage, receipts.NoteSpend) {
	t.Helper()
	s, n, page := publicNoteFixture(t)
	b := page.Block
	token := page.Transactions[0].Batch.Outputs[0].Token
	c := common.HexToHash("0x4567")
	to := common.HexToAddress("0x4444")
	tx := page.Transactions[0].Receipt.TxHash
	f := receipts.NoteSpend{OperationID: common.HexToHash("0x101"), TransactionHash: tx, Token: token, Inputs: []common.Hash{n.Nullifier}, Outputs: []common.Hash{c}, Funding: new(big.Int), Fee: big.NewInt(2), FeeRecipient: to, Withdrawal: new(big.Int)}
	n.Block = &protocolrpc.CanonicalBlock{Number: 9, Hash: b.ParentHash}
	n.TransactionHash = common.HexToHash("0x987")
	n.Spent = true
	change := n
	change.Block = &b
	change.TransactionHash = tx
	change.Nullifier = common.HexToHash("0x888")
	change.Commitment = c
	change.Note.Amount = primitives.ElementFromUint64(86)
	change.CheckedThrough = &b
	change.Spent = false
	v := emptyState()
	v.Notes[n.Commitment] = n
	v.Notes[c] = change
	v.ObservedThrough = &b
	v.CheckedThrough = &b
	v.DiscoveryThrough = &b
	v.Scan.Coverage = []CoverageRange{{1, b}}
	page.Transactions[0].Batch = receipts.Batch{Spends: []receipts.NoteSpend{f}, Nullifiers: f.Inputs, Block: receipts.Block{Number: b.Number, Hash: b.Hash, Timestamp: b.Timestamp, ParentHash: b.ParentHash}}
	return s, v, page, f
}

func TestRecoveredSpendHistoryArchivedChangeReplayAndRewind(t *testing.T) {
	ctx := t.Context()
	s, v, page, f := spendFixture(t)
	store := NewMemoryWalletStore(MemoryWalletStoreOptions{RecentRecords: 0})
	s.options.Store = store
	if changed, e := s.indexSpends(ctx, &v, page, true); e != nil || !changed {
		t.Fatal(changed, e)
	}
	if err := store.Update(ctx, s.scope, func(dst *WalletState) error { *dst = v; return nil }); err != nil {
		t.Fatal(err)
	}
	hot, e := store.ReadSnapshot(ctx, s.scope)
	if e != nil || len(hot.Notes) != 1 {
		t.Fatal("spent input should be archived", e)
	}
	if changed, e := s.indexSpends(ctx, &hot, page, true); e != nil || changed {
		t.Fatal("duplicate scan", e)
	}
	before, err := s.Balance(ctx, f.Token)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		h, err := s.GetHistory(ctx, HistoryOptions{})
		if err != nil || len(h.RecoveredSpends) != 1 || len(h.Incoming) != 1 || !h.Incoming[0].Spent || len(h.Outgoing) != 0 {
			t.Fatal("duplicate or missing transaction", h, err)
		}
		row := h.RecoveredSpends[0]
		if row.Debited.Int64() != 100 || row.Returned.Int64() != 86 || row.Amounts == nil || row.Amounts.Payment.Int64() != 12 || row.Amounts.Fee.Int64() != 2 || len(row.Amounts.Inputs) != 1 {
			t.Fatal(row)
		}
		row.Amounts.Payment.SetInt64(0)
		history, err := s.GetHistoryPage(ctx, HistoryPageOptions{Direction: "incoming", Limit: 10})
		if err != nil || len(history.Items) != 1 {
			t.Fatal("paged change", history, err)
		}
	}
	after, err := s.Balance(ctx, f.Token)
	if err != nil || !reflect.DeepEqual(before, after) || after.AvailableKnown.Int64() != 86 {
		t.Fatal("balance changed", err)
	}
	if err = store.Update(ctx, s.scope, func(v *WalletState) error {
		plan, err := json.Marshal(transaction.Plan{Context: protocol.TransactionContext{TokenAddress: f.Token}, Kind: "transfer", Funding: protocol.FundingParams{Amount: new(big.Int)}, Outputs: []transaction.PreparedOutput{{Change: true, Commitment: f.Outputs[0], Amount: big.NewInt(86)}}})
		if err != nil {
			return err
		}
		v.Operations["local"] = OperationRecord{ID: "local", Plan: plan, Status: "confirmed", TransactionHash: f.TransactionHash}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	h, err := s.GetHistory(ctx, HistoryOptions{})
	if err != nil || len(h.Outgoing) != 1 || len(h.RecoveredSpends) != 0 || len(h.Incoming) != 1 {
		t.Fatal("local overlap", h, err)
	}
	if err = rewindCompactWallet(&v, &protocolrpc.CanonicalBlock{Number: 9, Hash: page.Block.ParentHash}, PublicHistoryState{}, 1); err != nil {
		t.Fatal(err)
	}
	if len(v.Scan.Spends.Entries) != 0 || len(v.Scan.Spends.KnownSpent) != 0 {
		t.Fatal("orphan survived rewind")
	}
}

func TestRecoveredSpendAggregateOwnershipAndUnknownTerms(t *testing.T) {
	s, v, p, f := spendFixture(t)
	g := f
	g.OperationID = common.HexToHash("0x999")
	g.Inputs = []common.Hash{common.HexToHash("0x9876")}
	g.Outputs = nil
	g.Funding = big.NewInt(5)
	g.Payer = s.scope.OwnerAddress
	g.Recipient = common.HexToAddress("0x777")
	g.Withdrawal = big.NewInt(8)
	p.Transactions[0].Batch.Spends = append(p.Transactions[0].Batch.Spends, g)
	p.Transactions[0].Batch.Nullifiers = append(p.Transactions[0].Batch.Nullifiers, g.Inputs...)
	var second StoredNote
	for _, n := range v.Notes {
		if n.Spent {
			second = n
		}
	}
	second.Commitment = common.HexToHash("0xabc")
	second.Nullifier = g.Inputs[0]
	second.Note.Amount = primitives.ElementFromUint64(5)
	v.Notes[second.Commitment] = second
	if _, e := s.indexSpends(t.Context(), &v, p, true); e != nil {
		t.Fatal(e)
	}
	get := func() RecoveredSpend {
		h, e := projectSpends(v, s.scope, false, common.Address{})
		if e != nil || len(h.RecoveredSpends) != 1 {
			t.Fatal(h, e)
		}
		return h.RecoveredSpends[0]
	}
	r := get()
	if r.Amounts == nil || r.Amounts.Payment.Int64() != 20 || r.Amounts.Fee.Int64() != 4 || r.Amounts.Funding.Int64() != 5 || len(r.Amounts.Inputs) != 2 || len(r.Amounts.Withdrawals) != 1 {
		t.Fatal(r)
	}
	delete(v.Notes, second.Commitment)
	if get().Amounts.Payment.Int64() != 12 {
		t.Fatal("unrelated member counted")
	}
	v.Notes[second.Commitment] = second
	g.Payer = common.HexToAddress("0x111")
	if _, e := s.indexSpends(t.Context(), &v, p, true); e != nil {
		t.Fatal(e)
	}
	v.Scan.Spends.Entries[g.OperationID] = IndexedSpend{p.Block, g}
	if get().Amounts != nil {
		t.Fatal("unknown funding was assigned to wallet")
	}
	g.Payer = s.scope.OwnerAddress
	g.Inputs = f.Inputs
	v.Scan.Spends.Entries[g.OperationID] = IndexedSpend{p.Block, g}
	if _, e := projectSpends(v, s.scope, false, common.Address{}); e == nil {
		t.Fatal("same input counted twice")
	}
	delete(v.Scan.Spends.Entries, g.OperationID)
	var u UnresolvedDelivery
	u.Params.Context.OutputCommitment = f.Outputs[0].Hex()
	v.Scan.Unresolved = map[string]UnresolvedDelivery{"u": u}
	if get().Amounts != nil {
		t.Fatal("unresolved output treated as payment")
	}
}

func TestRecoveredSpendsReverseGap(t *testing.T) {
	s, v, page, f := spendFixture(t)
	pins := s.protocol.Deployment()
	c, e := protocolrpc.NewProtocolRpcClient("https://example.invalid/v1", protocolrpc.ClientOptions{Deployment: &pins})
	if e != nil {
		t.Fatal(e)
	}
	p, e := protocolrpc.NewTrustedProvider(c, s.protocol.Context())
	if e != nil {
		t.Fatal(e)
	}
	s.options.Provider = p
	s.rpc = c.WithProvider(p)
	s.publicHistory = &PublicHistory{options: PublicHistoryOptions{Mode: CompactHistory, Provider: p, ProtocolRPC: c}}
	v.Scan.Compact = true
	v.DiscoveryThrough = nil
	all := v.Notes
	v.Notes = map[common.Hash]StoredNote{}
	if _, e = s.indexSpends(t.Context(), &v, page, true); e != nil {
		t.Fatal(e)
	}
	if v.Scan.Spends == nil || len(v.Scan.Spends.Entries) != 1 {
		t.Fatal("missing reverse hint")
	}
	h, e := projectSpends(v, s.scope, false, common.Address{})
	if e != nil || len(h.RecoveredSpends) != 0 {
		t.Fatal("unmatched hint became payment")
	}
	v.Notes = all
	v.DiscoveryThrough = &page.Block
	if _, e = s.indexSpends(t.Context(), &v, PublicPage{}, true); e != nil {
		t.Fatal(e)
	}
	h, e = projectSpends(v, s.scope, true, f.Token)
	if e != nil || len(h.RecoveredSpends) != 1 || h.RepairFrom != nil {
		t.Fatal(h, e)
	}
}

func TestSpendNetworkFeePayer(t *testing.T) {
	s, v, _, _ := spendFixture(t)
	base := s.options.Provider.(sessionProvider)
	for _, self := range []bool{true, false} {
		key, err := crypto.GenerateKey()
		if err != nil {
			t.Fatal(err)
		}
		if self {
			s.scope.OwnerAddress = crypto.PubkeyToAddress(key.PublicKey)
		}
		tx, err := types.SignNewTx(key, types.LatestSignerForChainID(big.NewInt(31337)), &types.LegacyTx{To: &s.scope.ProtocolAddress, Gas: 45000, GasPrice: big.NewInt(3)})
		if err != nil {
			t.Fatal(err)
		}
		r := &types.Receipt{Status: 1, TxHash: tx.Hash(), BlockNumber: base.head.Number, BlockHash: base.head.Hash(), GasUsed: 40000, EffectiveGasPrice: big.NewInt(3)}
		s.options.Provider = creditReceiptProvider{base, tx, r}
		fee, err := s.GetSpendNetworkFee(t.Context(), tx.Hash(), *v.ObservedThrough)
		if err != nil || fee.SelfPaid != self || fee.Amount.Int64() != 120000 {
			t.Fatal(fee, err)
		}
		r.BlockHash = common.Hash{}
		if _, err = s.GetSpendNetworkFee(t.Context(), tx.Hash(), *v.ObservedThrough); err == nil {
			t.Fatal("accepted stale gas receipt")
		}
	}
}

// A fully withdrawn input has no output to decrypt. Exercise the ABI decoder,
// retained page path and independent receipt check with no local journal.
func TestRecoverSpendHistoryRepairsArchivedWithdrawal(t *testing.T) {
	ctx := t.Context()
	s, v, page, f := spendFixture(t)
	b := page.Block
	delete(v.Notes, f.Outputs[0])
	v.Scan.Compact = true
	base := s.options.Provider.(sessionProvider)
	receipt := page.Transactions[0].Receipt
	receipt.TxHash = f.TransactionHash
	provider := countingReceiptProvider{base, receipt, new(atomic.Int32)}
	s.options.Provider = provider
	var err error
	s.publicHistory, err = NewPublicHistory(PublicHistoryOptions{Mode: CompactHistory, Provider: provider, ProtocolRPC: s.rpc, Protocol: s.protocol})
	if err != nil {
		t.Fatal(err)
	}
	to := common.HexToAddress("0xabc")
	params := protocol.CrossTreeTransactParams{Token: f.Token, Sources: []protocol.InputSource{{TreeId: big.NewInt(1), MerkleRoot: common.HexToHash("0x77")}}, Nullifiers: [][32]byte{f.Inputs[0]}, NoteCommitments: [][32]byte{}, WithdrawalAmount: big.NewInt(98), WithdrawalAddress: to, Deadline: big.NewInt(400), FeeRecipient: f.FeeRecipient, FeeAmount: f.Fee}
	scope := protocol.TransactionContext{ChainID: new(big.Int).SetUint64(s.scope.ChainID), ProtocolAddress: s.scope.ProtocolAddress}
	id, err := protocol.NoteOperationID(scope, 1, params, nil, protocol.FundingParams{})
	if err != nil {
		t.Fatal(err)
	}
	abi, err := protocol.ProtocolABI()
	if err != nil {
		t.Fatal(err)
	}
	var logs []types.Log
	add := func(name string, topics []common.Hash, args ...any) {
		event := abi.Events[name]
		data, e := event.Inputs.NonIndexed().Pack(args...)
		if e != nil {
			t.Fatal(e)
		}
		l := types.Log{Address: scope.ProtocolAddress, Topics: append([]common.Hash{event.ID}, topics...), Data: data, BlockNumber: b.Number, BlockHash: b.Hash, TxHash: f.TransactionHash, Index: uint(len(logs))}
		logs = append(logs, l)
		receipt.Logs = append(receipt.Logs, &l)
	}
	add("NoteOperation", []common.Hash{id, common.BytesToHash(f.Token.Bytes())}, uint8(1), big.NewInt(0), params.Deadline, f.FeeRecipient, f.Fee)
	add("NoteStateTransition", []common.Hash{id}, params.Sources, params.Nullifiers)
	add("PublicWithdrawal", []common.Hash{id, common.BytesToHash(f.Token.Bytes()), common.BytesToHash(to.Bytes())}, params.WithdrawalAmount)
	decoder, err := receipts.NewDecoder(scope)
	if err != nil {
		t.Fatal(err)
	}
	batch, err := decoder.Decode(page.Transactions[0].Batch.Block, logs)
	if err != nil {
		t.Fatal(err)
	}
	if len(batch.Spends) != 1 || batch.Spends[0].OperationID != id {
		t.Fatal("no decoded spend")
	}
	prev := protocolrpc.CanonicalBlock{Number: 9, Hash: b.ParentHash, ParentHash: fixtureHeader(9, b.Timestamp).ParentHash, Timestamp: b.Timestamp}
	page.Transactions = []PublicTransaction{{Batch: batch}}
	for _, p := range []PublicPage{{Block: prev, Range: BlockRange{9, 9}}, page} {
		if err = putPublicPage(ctx, s.publicHistory.Store(), s.publicHistory.Key(), p, 0, true); err != nil {
			t.Fatal(err)
		}
	}
	store := NewMemoryWalletStore(MemoryWalletStoreOptions{RecentRecords: 0})
	s.options.Store = store
	if err = store.Update(ctx, s.scope, func(dst *WalletState) error { *dst = v; return nil }); err != nil {
		t.Fatal(err)
	}
	before, err := store.ReadSnapshot(ctx, s.scope)
	if err != nil || len(before.Notes) != 0 {
		t.Fatal(err)
	}
	h, err := s.GetRecoveredSpends(ctx, HistoryOptions{})
	if err != nil || h.RepairFrom == nil || *h.RepairFrom != 9 {
		t.Fatal(h, err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err = s.RecoverSpendHistory(cancelled, nil); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	cursor, err := s.RecoverSpendHistory(ctx, nil)
	if err != nil || cursor == nil || *cursor != 10 {
		t.Fatal("empty page", cursor, err)
	}
	receipt.BlockHash = common.HexToHash("0xbbbb")
	if _, err = s.RecoverSpendHistory(ctx, cursor); err == nil {
		t.Fatal("accepted incorrect receipt")
	}
	current, _ := store.ReadSnapshot(ctx, s.scope)
	if !reflect.DeepEqual(current, before) {
		t.Fatal("failure changed state")
	}
	receipt.BlockHash = b.Hash
	if next, e := s.RecoverSpendHistory(ctx, cursor); e != nil || next != nil {
		t.Fatal(next, e)
	}
	if next, e := s.RecoverSpendHistory(ctx, nil); e != nil || next != nil {
		t.Fatal(next, e)
	}
	after, err := store.ReadSnapshot(ctx, s.scope)
	if err != nil || after.Revision != before.Revision+1 || len(after.Operations) != 0 || !reflect.DeepEqual(after.Notes, before.Notes) || !reflect.DeepEqual(after.Scan.Coverage, before.Scan.Coverage) || *after.DiscoveryThrough != b {
		t.Fatal("repair mutated inventory or coverage", err)
	}
	h, err = s.GetRecoveredSpends(ctx, HistoryOptions{})
	if err != nil || h.RepairFrom != nil || len(h.RecoveredSpends) != 1 {
		t.Fatal(h, err)
	}
	amounts := h.RecoveredSpends[0].Amounts
	if amounts == nil || amounts.Payment.Int64() != 98 || amounts.Fee.Int64() != 2 || len(amounts.Withdrawals) != 1 || amounts.Withdrawals[0].Recipient != to {
		t.Fatal(amounts)
	}

	// A broadcaster may have accepted this operation before the app lost
	// its response. Match only the display row and keep the journal frozen.
	scope.TokenAddress = f.Token
	plan, err := json.Marshal(transaction.Plan{Context: scope, Params: params, Kind: "transfer", Funding: protocol.FundingParams{Amount: new(big.Int)}})
	if err != nil {
		t.Fatal(err)
	}
	if err = store.Update(ctx, s.scope, func(v *WalletState) error {
		v.Operations["lost"] = OperationRecord{ID: "lost", Externalized: true, Status: "uncertain", Plan: plan}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	display, err := s.GetHistory(ctx, HistoryOptions{})
	if err != nil || len(display.Outgoing) != 1 || display.Outgoing[0].TransactionHash != f.TransactionHash || len(display.RecoveredSpends) != 0 {
		t.Fatal("lost response created a duplicate", display, err)
	}
	unchanged, err := store.ReadSnapshot(ctx, s.scope)
	if err != nil || unchanged.Operations["lost"].Status != "uncertain" || unchanged.Operations["lost"].TransactionHash != (common.Hash{}) {
		t.Fatal("projection altered payment state", err)
	}
}
