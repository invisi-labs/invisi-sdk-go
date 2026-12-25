package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"math/big"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/invisi-labs/invisi-sdk-go/internal/transaction"
	"github.com/invisi-labs/invisi-sdk-go/protocol"
	"github.com/invisi-labs/invisi-sdk-go/session"
)

func TestPendingChangeSurvivesSQLiteReopenAndSpentArchive(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "wallet.sqlite")
	codec, err := session.NewEncryptedWalletCodec(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	scope := session.WalletScope{ChainID: 97}
	commitment, token := common.Hash{2}, common.Address{3}
	raw, err := json.Marshal(transaction.Plan{Kind: "transact", Context: protocol.TransactionContext{TokenAddress: token}, Outputs: []transaction.PreparedOutput{{Commitment: commitment, Amount: big.NewInt(90), Change: true}}})
	if err != nil {
		t.Fatal(err)
	}
	reopen := func(run func(*WalletStore)) {
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		store, err := NewWalletStore(ctx, db, codec, WalletStoreOptions{RecentRecords: 0})
		if err != nil {
			t.Fatal(err)
		}
		run(store)
	}
	reopen(func(store *WalletStore) {
		if err := store.Update(ctx, scope, func(v *session.WalletState) error {
			v.Operations["send"] = session.OperationRecord{ID: "send", Status: "confirmed", Inputs: []common.Hash{{1}}, Plan: raw}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
	reopen(func(store *WalletStore) {
		if err := store.Update(ctx, scope, func(v *session.WalletState) error {
			pending := v.PendingChanges["send"]
			if pending == nil || pending.Token != token || pending.Outputs[commitment].Cmp(big.NewInt(90)) != 0 || len(v.Operations) != 0 {
				t.Fatal("pending change lost when parent was archived")
			}
			v.Notes[commitment] = session.StoredNote{Commitment: commitment, Spent: true}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
	reopen(func(store *WalletStore) {
		v, err := store.ReadSnapshot(ctx, scope)
		if err != nil || v.PendingChanges["send"] != nil || len(v.Notes) != 0 || v.Records.Counts["notes"] != 1 {
			t.Fatal("spent change reappeared after reopening the archive", err)
		}
	})
}
