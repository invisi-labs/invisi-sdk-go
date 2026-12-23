package sqlite

import (
	"context"
	"database/sql"
	"github.com/ethereum/go-ethereum/common"
	protocolrpc "github.com/invisi-labs/invisi-sdk-go/rpc"
	"github.com/invisi-labs/invisi-sdk-go/session"
	"math/big"
	"path/filepath"
	"testing"
)

func TestPersistentPublicPagesEvictPayloadsKeepCoverageAndReopen(t *testing.T) {
	ctx := context.Background()
	db, e := sql.Open("sqlite", ":memory:")
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	store, e := NewPublicHistoryStore(ctx, db, session.PublicRetention{MaxPages: 1})
	if e != nil {
		t.Fatal(e)
	}
	for _, n := range []uint64{200, 100} {
		b := protocolrpc.CanonicalBlock{Number: n, Hash: common.BigToHash(new(big.Int).SetUint64(n))}
		if e = session.PutPublicPage(ctx, store, "deployment", session.PublicPage{Range: session.BlockRange{FromBlock: n, ToBlock: n}, Block: b, Headers: []protocolrpc.CanonicalBlock{b}}, 0); e != nil {
			t.Fatal(e)
		}
	}
	reopened, e := NewPublicHistoryStore(ctx, db, session.PublicRetention{MaxPages: 1})
	if e != nil {
		t.Fatal(e)
	}
	v, e := reopened.Read(ctx, "deployment")
	if e != nil {
		t.Fatal(e)
	}
	if len(v.Coverage) != 2 || len(v.Pages) != 1 || v.Pages[0].Range.FromBlock != 200 || len(v.Pages[0].Data) != 0 {
		t.Fatal("metadata/payload retention incorrect")
	}
	if _, e = reopened.ReadPayload(ctx, "deployment", v.Pages[0]); e != nil {
		t.Fatal(e)
	}
	var count int
	if e = db.QueryRow("SELECT COUNT(*) FROM invisi_public_history_pages").Scan(&count); e != nil || count != 1 {
		t.Fatal("orphan payload row", count, e)
	}
	if e = reopened.Update(ctx, "deployment", func(v *session.PublicHistoryState) error { v.Pages = nil; return nil }); e != nil {
		t.Fatal(e)
	}
	if e = db.QueryRow("SELECT COUNT(*) FROM invisi_public_history_pages").Scan(&count); e != nil || count != 0 {
		t.Fatal("physical payload pruning failed")
	}
}

func TestCompactFinalizedCheckpointSurvivesSQLiteReopen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "history.sqlite")
	open := func() (*sql.DB, *PublicHistoryStore) {
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		store, err := NewPublicHistoryStore(ctx, db, session.PublicRetention{})
		if err != nil {
			db.Close()
			t.Fatal(err)
		}
		return db, store
	}
	db, store := open()
	const key = "deployment:compact-v1:test"
	tip := protocolrpc.CanonicalBlock{Number: 8, Hash: common.Hash{8}}
	indexed := protocolrpc.CanonicalBlock{Number: 9, Hash: common.Hash{9}}
	coverage := []session.CoverageRange{{FromBlock: 1, Block: tip}}
	if err := store.Update(ctx, key, func(v *session.PublicHistoryState) error {
		v.KnownHead = &protocolrpc.CanonicalBlock{Number: 10, Hash: common.Hash{10}}
		v.IndexedHead = &indexed
		v.FinalizedHead = &tip
		v.Coverage = coverage
		return nil
	}); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, store = open()
	defer db.Close()
	account := session.WalletState{Scan: session.PrivateScanState{Compact: true, Coverage: coverage}}
	read := func() session.WalletScanStatus {
		saved, err := store.Read(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		return session.BuildScanStatus(1, account, saved)
	}
	if got := read(); got.IsSynced || got.FinalizedHeight == nil || *got.FinalizedHeight != 8 {
		t.Fatalf("checkpoint lost %+v", got)
	}
	if err := session.PutPublicPage(ctx, store, key, session.PublicPage{Range: session.BlockRange{FromBlock: 9, ToBlock: 9}, Block: indexed}, 0); err != nil {
		t.Fatal(err)
	}
	if got := read(); got.IsSynced || got.FinalizedHeight == nil || *got.FinalizedHeight != 8 || got.NextAction != "update-head" || *got.FullyScannedHeight != 8 {
		t.Fatalf("new page hid a private gap %+v", got)
	}
}

func TestCompactRewindPrunesArchivedOrphanButKeepsJournalAndStableNote(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "wallet.sqlite")
	codec, err := session.NewEncryptedWalletCodec(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	open := func() (*sql.DB, *WalletStore) {
		db, e := sql.Open("sqlite", path)
		if e != nil {
			t.Fatal(e)
		}
		store, e := NewWalletStore(ctx, db, codec, WalletStoreOptions{RecentRecords: 0})
		if e != nil {
			db.Close()
			t.Fatal(e)
		}
		return db, store
	}
	db, store := open()
	scope := session.WalletScope{ChainID: 97}
	known, orphan := common.Hash{1}, common.Hash{2}
	tip := protocolrpc.CanonicalBlock{Number: 7, Hash: common.Hash{7}}
	tx := common.Hash{9}
	if err = store.Update(ctx, scope, func(v *session.WalletState) error {
		v.Scan.Compact = true
		v.Scan.VerifiedFinalizedHead = &tip
		v.Notes[known] = session.StoredNote{Commitment: known, Spent: true}
		v.Notes[orphan] = session.StoredNote{Commitment: orphan, Spent: true}
		v.Operations["keep"] = session.OperationRecord{ID: "keep", Status: "confirmed", Externalized: true, TransactionHash: tx}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if r, e := store.ReadRecords(ctx, scope, session.RecordQuery{Kind: "notes"}); e != nil || len(r.Items) != 2 || !r.Items[0].Archived {
		t.Fatal("bad archive fixture", e)
	}
	if err = store.Update(ctx, scope, func(v *session.WalletState) error {
		v.Scan.RewindRevision = v.Revision + 1
		v.Scan.Generation++
		v.Notes[known] = session.StoredNote{Commitment: known, ReservedBy: "keep"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	db, store = open()
	defer db.Close()
	v, e := store.ReadSnapshot(ctx, scope)
	if e != nil || v.Scan.VerifiedFinalizedHead == nil || *v.Scan.VerifiedFinalizedHead != tip || v.Notes[known].ReservedBy != "keep" || v.Records.Counts["notes"] != 1 {
		t.Fatal("reopen lost retained record", e)
	}
	if r, e := store.ReadRecords(ctx, scope, session.RecordQuery{Kind: "notes"}); e != nil || len(r.Items) != 1 || r.Items[0].Key != known.Hex() {
		t.Fatal("orphan survived", e)
	}
	if r, e := store.ReadRecords(ctx, scope, session.RecordQuery{Kind: "operations"}); e != nil || len(r.Items) != 1 || r.Items[0].Key != "keep" {
		t.Fatal("journal lost", e)
	}
}

func TestCompactRewindUpdatesUnchangedOperationGeneration(t *testing.T) {
	ctx := t.Context()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	codec, err := session.NewEncryptedWalletCodec(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	store, err := NewWalletStore(ctx, db, codec)
	if err != nil {
		t.Fatal(err)
	}
	scope := session.WalletScope{ChainID: 97}
	stable := protocolrpc.CanonicalBlock{Number: 7, Hash: common.Hash{7}}
	if err = store.Update(ctx, scope, func(v *session.WalletState) error {
		v.Scan.Compact = true
		v.Scan.VerifiedFinalizedHead = &stable
		v.Operations["confirmed"] = session.OperationRecord{ID: "confirmed", Status: "confirmed", ResolvedAt: &stable, Externalized: true}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err = store.Update(ctx, scope, func(v *session.WalletState) error {
		v.Scan.Generation++
		v.Scan.RewindRevision = v.Revision + 1
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	v, err := store.ReadSnapshot(ctx, scope)
	if err != nil {
		t.Fatal(err)
	}
	rec, err := store.ReadRecords(ctx, scope, session.RecordQuery{Kind: "operations"})
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.Items) != 1 {
		t.Fatal("missing stable operation")
	}
	if rec.Items[0].Generation != v.Scan.Generation {
		t.Fatalf("unchanged stable op generation=%d wallet generation=%d", rec.Items[0].Generation, v.Scan.Generation)
	}
}

func TestArchivedResultIndexPersistsAcrossSQLiteReopen(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "archive.sqlite")
	codec, err := session.NewEncryptedWalletCodec(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	open := func() (*sql.DB, *WalletStore) {
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		store, err := NewWalletStore(ctx, db, codec, WalletStoreOptions{RecentRecords: 0})
		if err != nil {
			db.Close()
			t.Fatal(err)
		}
		return db, store
	}
	db, store := open()
	scope := session.WalletScope{ChainID: 97}
	result := protocolrpc.CanonicalBlock{Number: 9, Hash: common.Hash{9}}
	if err = store.Update(ctx, scope, func(v *session.WalletState) error {
		v.Scan.Compact = true
		v.Scan.VerifiedFinalizedHead = &protocolrpc.CanonicalBlock{Number: 7, Hash: common.Hash{7}}
		for _, id := range []string{"a", "z"} {
			v.Operations[id] = session.OperationRecord{ID: id, Status: "expired", Externalized: true, ResolvedAt: &result}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	db, store = open()
	defer db.Close()
	v, err := store.ReadSnapshot(ctx, scope)
	if err != nil || len(v.Operations) != 0 || len(v.ReversibleResults) != 1 || v.ReversibleResults[0] != result {
		t.Fatal("missing or duplicate archived result", err)
	}
	if err = store.Update(ctx, scope, func(v *session.WalletState) error {
		v.Scan.VerifiedFinalizedHead = &result
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	v, err = store.ReadSnapshot(ctx, scope)
	if err != nil || v.ReversibleResults == nil || len(v.ReversibleResults) != 0 || v.Records.Counts["operations"] != 2 {
		t.Fatal("finality should prune the result index and preserve both journals", err)
	}
}
