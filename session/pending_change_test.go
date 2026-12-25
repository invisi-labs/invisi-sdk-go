package session

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/invisi-labs/invisi-sdk-go/internal/transaction"
	"github.com/invisi-labs/invisi-sdk-go/primitives"
	"github.com/invisi-labs/invisi-sdk-go/protocol"
	protocolrpc "github.com/invisi-labs/invisi-sdk-go/rpc"
	"github.com/invisi-labs/invisi-sdk-go/sdk"
)

func TestPendingChangeConcurrentSendAndLostReply(t *testing.T) {
	s, op, provider := readySendingOperation(t)
	ctx := context.Background()
	token := op.plan.Context.TokenAddress
	before, err := s.Balance(ctx, token)
	if err != nil || before.PendingChange.Sign() != 0 {
		t.Fatal("a proof alone must not add change", before, err)
	}
	provider.entered, provider.release = make(chan struct{}), make(chan struct{})
	provider.sendErr = errors.New("lost reply")
	done := make(chan error, 1)
	go func() { _, err := s.SendTransaction(ctx, op); done <- err }()
	select {
	case <-provider.entered:
	case err := <-done:
		t.Fatal("send failed before dispatch", err)
	}
	_, second := s.SendTransaction(ctx, op)
	during, readErr := s.Balance(ctx, token)
	close(provider.release)
	if err := <-done; err == nil || second == nil || len(provider.sent) != 1 {
		t.Fatal("lost reply or overlapping send was not fenced", err, second, len(provider.sent))
	}
	if readErr != nil || during.PendingChange.Cmp(big.NewInt(70)) != 0 || during.DisplayKnown.Cmp(big.NewInt(70)) != 0 {
		t.Fatal("did not project the in-flight change", during, readErr)
	}
	during.DisplayKnown.SetInt64(0)
	after, err := s.Balance(ctx, token)
	if err != nil || after.DisplayKnown.Cmp(big.NewInt(70)) != 0 || after.Reserved.Cmp(big.NewInt(100)) != 0 ||
		after.NoteCount != 0 || after.AvailableKnown != nil && after.AvailableKnown.Sign() != 0 {
		t.Fatal("change modified spendable inventory", after, err)
	}
	if _, err = s.PrepareTransfer(ctx, sdk.TransferPreparation{TokenAddress: token, Withdrawal: &sdk.Withdrawal{To: s.wallet.OwnerAddress(), Amount: big.NewInt(1)}}); err == nil {
		t.Fatal("pending change selected as an input")
	}
	if _, err = s.SendTransaction(ctx, op); err == nil || len(provider.sent) != 1 {
		t.Fatal("lost response caused a second send")
	}
}

func TestPendingChangeBroadcasterBatch(t *testing.T) {
	ctx := context.Background()
	s, token, _ := testSession(t, uint64(time.Now().Unix()))
	address, _ := s.wallet.GetAddress()
	op, err := s.PrepareTransfer(ctx, sdk.TransferPreparation{TokenAddress: token, Outputs: testOutputs(s, []testPaymentOutput{{To: address, Amount: big.NewInt(20)}, {To: address, Amount: big.NewInt(10)}})})
	if err != nil {
		t.Fatal(err)
	}
	c, _ := testBroadcaster(t, op, []int64{5}, false)
	if err = c.Quote(ctx, op, sdk.BroadcasterQuoteOptions{MaxFeeAmount: big.NewInt(10)}); err != nil {
		t.Fatal(err)
	}
	op, err = authorizeForTest(op, ctx)
	if err != nil {
		t.Fatal(err)
	}
	op, err = op.Prove(ctx)
	if err != nil {
		t.Fatal(err)
	}
	before, err := s.Balance(ctx, token)
	if err != nil || before.PendingChange.Sign() != 0 {
		t.Fatal("quote became change", before, err)
	}
	if _, err = c.Submit(ctx, op); err != nil {
		t.Fatal(err)
	}
	after, err := s.Balance(ctx, token)
	if err != nil || after.PendingChange.Cmp(big.NewInt(65)) != 0 || after.DisplayKnown.Cmp(big.NewInt(65)) != 0 {
		t.Fatal("expected only the post-fee change of the batch", after, err)
	}
}

func TestPendingChangeArchiveAndReconciliation(t *testing.T) {
	ctx := context.Background()
	token := common.Address{1}
	parent, change := common.Hash{1}, common.Hash{2}
	point := &protocolrpc.CanonicalBlock{Number: 10}
	note := func(h common.Hash, amount uint64) StoredNote {
		return StoredNote{Note: primitives.Note{TokenAddress: primitives.BigIntToElement(token.Big()), Amount: primitives.ElementFromUint64(amount)}, Commitment: h, CheckedThrough: point}
	}
	raw, err := json.Marshal(transaction.Plan{Kind: "transact", Context: protocol.TransactionContext{TokenAddress: token}, Outputs: []transaction.PreparedOutput{{Commitment: change, Change: true, Amount: big.NewInt(99990)}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"failed", "expired", "cancelled", "reverted", "confirmed"} {
		t.Run(target, func(t *testing.T) {
			store := NewMemoryWalletStore(MemoryWalletStoreOptions{RecentRecords: 0})
			s := &WalletSession{options: sessionOptions{Store: store}}
			write := func(fn func(*WalletState)) {
				t.Helper()
				if err := store.Update(ctx, s.scope, func(v *WalletState) error { fn(v); return nil }); err != nil {
					t.Fatal(err)
				}
			}
			check := func(display, pending, available int64) {
				t.Helper()
				b, err := s.Balance(ctx, token)
				if err != nil || b.DisplayKnown == nil || b.DisplayKnown.Cmp(big.NewInt(display)) != 0 ||
					b.PendingChange.Cmp(big.NewInt(pending)) != 0 || b.AvailableKnown == nil || b.AvailableKnown.Cmp(big.NewInt(available)) != 0 {
					t.Fatal("display, pending, available", b.DisplayKnown, b.PendingChange, b.AvailableKnown, err)
				}
			}
			write(func(v *WalletState) {
				n := note(parent, 100000)
				n.ReservedBy = "send"
				v.Notes[parent] = n
				v.CheckedThrough = point
				v.Operations["send"] = OperationRecord{ID: "send", Status: "submitted", TransactionHash: common.Hash{3}, Externalized: true, Inputs: []common.Hash{parent}, Plan: raw}
			})
			check(99990, 99990, 0)
			other, err := s.Balance(ctx, common.Address{4})
			if err != nil || other.PendingChange.Sign() != 0 {
				t.Fatal("cross-token projection", other, err)
			}
			write(func(v *WalletState) {
				op := v.Operations["send"]
				op.Status, op.ResolvedAt = target, point
				v.Operations["send"] = op
				n := v.Notes[parent]
				n.Spent, n.ReservedBy = target == "confirmed", ""
				v.Notes[parent] = n
			})
			if target != "confirmed" {
				check(100000, 0, 100000)
				return
			}
			write(func(v *WalletState) {
				if len(v.Operations) != 0 || len(v.Notes) != 0 {
					t.Fatal("expected both journal and spent input to be archived")
				}
			})
			check(99990, 99990, 0)
			for range 2 {
				write(func(v *WalletState) { v.Notes[change] = note(change, 99990) })
				check(99990, 0, 99990)
			}
			write(func(v *WalletState) {
				n := v.Notes[change]
				n.Spent = true
				v.Notes[change] = n
			})
			check(0, 0, 0)
		})
	}
}

func TestPendingChangeLegacyReplayAndReset(t *testing.T) {
	id, input, key, token := "op", common.Hash{1}, common.Hash{2}, common.Address{3}
	raw, err := json.Marshal(transaction.Plan{Kind: "transact", Context: protocol.TransactionContext{TokenAddress: token}, Outputs: []transaction.PreparedOutput{{Commitment: key, Change: true, Amount: big.NewInt(70)}}})
	if err != nil {
		t.Fatal(err)
	}
	op := OperationRecord{ID: id, Status: "uncertain", Externalized: true, Inputs: []common.Hash{input}, Plan: raw}
	v := emptyState()
	check := func(want int64) {
		t.Helper()
		if got := v.pendingChangeFor(token); got.Cmp(big.NewInt(want)) != 0 {
			t.Fatalf("pending %v, want %d", got, want)
		}
	}
	v.Operations[id] = op
	check(0) // export without any submission evidence
	op.TransactionHash = common.Hash{7}
	v.Operations[id] = op
	v.Notes[input] = StoredNote{ReservedBy: "another"}
	check(0)
	v.Notes[input] = StoredNote{ReservedBy: id}
	check(70)
	v.Notes[input] = StoredNote{Spent: true}
	v.Operations["mirror"] = op
	v.indexPendingChange()
	check(70)
	v.Notes[key] = StoredNote{Commitment: key}
	v.indexPendingChange()
	check(70)
	v.Notes[key] = StoredNote{Commitment: key, Spent: true}
	v.indexPendingChange()
	check(0)
	delete(v.Notes, key)
	v.indexPendingChange()
	check(0) // parent is active, spent change archived
	clear(v.Operations)
	v.indexPendingChange()
	op.Status = "confirmed"
	v.Operations[id] = op
	clear(v.Notes)
	v.Revision, v.Scan.RewindRevision = 10, 10
	v.indexPendingChange()
	check(0) // reset staged an old journal ahead of its note
	v.PendingChanges = nil
	v.Records.Counts = map[string]uint64{"notes": 2}
	v.Scan.RewindRevision = 0
	check(0) // old stores cannot prove that a cold note is still pending
}
