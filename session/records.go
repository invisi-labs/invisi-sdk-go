package session

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"github.com/ethereum/go-ethereum/common"
	protocolrpc "github.com/invisi-labs/invisi-sdk-go/rpc"
	creditsession "github.com/invisi-labs/invisi-sdk-go/session/credit"
	"sort"
)

type RecordManifestEntry struct {
	Kind     string
	Sequence uint64
	Digest   [32]byte
}
type RecordMetadata struct {
	Version      int
	IndexSecret  []byte
	NextSequence uint64
	Active       map[string]RecordManifestEntry
	Counts       map[string]uint64
}
type WalletRecord struct {
	Key, Kind            string
	Value                json.RawMessage
	Sequence, Generation uint64
	Archived             bool
}
type RecordQuery struct {
	Kind   string
	Limit  int
	Cursor string
}
type RecordPage struct {
	Items      []WalletRecord
	NextCursor string
	Revision   uint64
}
type RecordWalletStore interface {
	WalletStore
	ReadRecords(context.Context, WalletScope, RecordQuery) (RecordPage, error)
	ReadMetadata(context.Context, WalletScope) (WalletState, error)
}

func (c *EncryptedWalletCodec) SealRecord(scope WalletScope, locator string, value []byte) ([]byte, error) {
	nonce := make([]byte, c.aead.NonceSize())
	if _, e := rand.Read(nonce); e != nil {
		return nil, e
	}
	return c.aead.Seal(nonce, nonce, value, []byte("Invisi.WalletRecord.v1:"+scope.Key()+":"+locator)), nil
}
func (c *EncryptedWalletCodec) OpenRecord(scope WalletScope, locator string, value []byte) ([]byte, error) {
	n := c.aead.NonceSize()
	if len(value) < n+c.aead.Overhead() {
		return nil, errors.New("invalid encrypted wallet record")
	}
	return c.aead.Open(nil, value[:n], value[n:], []byte("Invisi.WalletRecord.v1:"+scope.Key()+":"+locator))
}
func RecordLocator(secret []byte, kind, key string) string {
	h := hmac.New(sha256.New, secret)
	h.Write([]byte(kind + ":" + key))
	return hex.EncodeToString(h.Sum(nil))
}
func WalletRecords(v WalletState) ([]WalletRecord, error) {
	records := []WalletRecord{}
	add := func(kind, key string, val any) error {
		raw, e := json.Marshal(val)
		if e != nil {
			return e
		}
		records = append(records, WalletRecord{Key: key, Kind: kind, Value: raw, Generation: v.Scan.Generation})
		return nil
	}
	for k, n := range v.Notes {
		if e := add("notes", k.Hex(), n); e != nil {
			return nil, e
		}
	}
	for k, c := range v.PostpaidCredit.Grants {
		if e := add("credits", k, c); e != nil {
			return nil, e
		}
	}
	for k, o := range v.Operations {
		if e := add("operations", k, o); e != nil {
			return nil, e
		}
	}
	for k, o := range v.PostpaidCredit.Operations {
		if e := add("credit-operations", k, o); e != nil {
			return nil, e
		}
	}
	for k, u := range v.Scan.Unresolved {
		if e := add("unresolved", k, u); e != nil {
			return nil, e
		}
	}
	sort.Slice(records, func(i, j int) bool {
		if records[i].Kind != records[j].Kind {
			return records[i].Kind < records[j].Kind
		}
		return records[i].Key < records[j].Key
	})
	return records, nil
}
func ApplyWalletRecord(v *WalletState, r WalletRecord) error {
	switch r.Kind {
	case "notes":
		var n StoredNote
		if e := json.Unmarshal(r.Value, &n); e != nil {
			return e
		}
		v.Notes[common.HexToHash(r.Key)] = n
	case "credits":
		var c creditsession.StoredState
		if e := json.Unmarshal(r.Value, &c); e != nil {
			return e
		}
		v.PostpaidCredit.Grants[r.Key] = c
	case "operations":
		var o OperationRecord
		if e := json.Unmarshal(r.Value, &o); e != nil {
			return e
		}
		v.Operations[r.Key] = o
	case "credit-operations":
		var o creditsession.Journal
		if e := json.Unmarshal(r.Value, &o); e != nil {
			return e
		}
		v.PostpaidCredit.Operations[r.Key] = o
	case "unresolved":
		var u UnresolvedDelivery
		if e := json.Unmarshal(r.Value, &u); e != nil {
			return e
		}
		if v.Scan.Unresolved == nil {
			v.Scan.Unresolved = map[string]UnresolvedDelivery{}
		}
		v.Scan.Unresolved[r.Key] = u
	default:
		return errors.New("unknown wallet record kind")
	}
	return nil
}
func ClearWalletRecords(v *WalletState) {
	v.Notes = map[common.Hash]StoredNote{}
	v.Operations = map[string]OperationRecord{}
	v.PostpaidCredit.Grants = map[string]creditsession.StoredState{}
	v.PostpaidCredit.Operations = map[string]creditsession.Journal{}
	v.Scan.Unresolved = map[string]UnresolvedDelivery{}
}

// PinCreditParents keeps spent parents available to chronological replay
// when native consumption is visible before discovery reaches that height.
// A high indexed target or a later disjoint interval is not coverage.
func (v WalletState) PinCreditParents() bool {
	return v.Scan.CreditReplayTarget != 0 || v.CheckedThrough != nil && (v.DiscoveryThrough == nil || v.DiscoveryThrough.Number < v.CheckedThrough.Number)
}

func (v WalletState) hasArchivedJournals() bool {
	// The manifest describes the previous committed inventory. New local
	// journals may already be present in the maps during a store update.
	var active uint64
	for _, item := range v.Records.Active {
		if item.Kind == "operations" || item.Kind == "credit-operations" {
			active++
		}
	}
	return v.Records.Counts["operations"]+v.Records.Counts["credit-operations"] > active
}

// IndexJournalResults must run before a record store archives terminal
// operations. Rewinds stage all journals, so their replacement index is
// complete. Other writes may prune only at the wallet's own finality.
func (v *WalletState) IndexJournalResults() {
	v.indexPendingChange()
	rewinding := v.Revision != 0 && v.Scan.RewindRevision == v.Revision
	if !rewinding && v.ReversibleResults == nil && v.hasArchivedJournals() {
		// A legacy archive needs a revision-checked read before it can be
		// marked complete. Keep the marker across unrelated writes.
		return
	}
	seen := make(map[blockIdentity]bool)
	results := make([]protocolrpc.CanonicalBlock, 0, len(v.ReversibleResults))
	add := func(b *protocolrpc.CanonicalBlock) {
		if b == nil || retainedAt(v.Scan.VerifiedFinalizedHead, b) {
			return
		}
		k := blockIdentity{b.Number, b.Hash}
		if !seen[k] {
			results = append(results, protocolrpc.CanonicalBlock{Number: b.Number, Hash: b.Hash})
			seen[k] = true
		}
	}
	if !rewinding {
		for i := range v.ReversibleResults {
			add(&v.ReversibleResults[i])
		}
	}
	for _, op := range v.Operations {
		add(op.ResolvedAt)
	}
	for _, op := range v.PostpaidCredit.Operations {
		add(op.ResolvedAt)
	}
	sort.Slice(results, func(i, j int) bool {
		if results[i].Number == results[j].Number {
			return bytes.Compare(results[i].Hash[:], results[j].Hash[:]) < 0
		}
		return results[i].Number < results[j].Number
	})
	v.ReversibleResults = results
}

func IsTerminalRecord(r WalletRecord, pinCredits bool) bool {
	switch r.Kind {
	case "notes":
		var n StoredNote
		if json.Unmarshal(r.Value, &n) != nil {
			return false
		}
		return n.Spent && n.ReservedBy == ""
	case "credits":
		if pinCredits {
			return false
		}
		var c creditsession.StoredState
		if json.Unmarshal(r.Value, &c) != nil {
			return false
		}
		return (c.Consumed || c.GrantStatus == 2) && c.ReservedBy == ""
	case "operations":
		var o OperationRecord
		if json.Unmarshal(r.Value, &o) != nil {
			return false
		}
		if o.Externalized && (o.Status == "failed" || o.Status == "expired" || o.Status == "cancelled") && o.ResolvedAt == nil {
			return false
		}
		return o.Status == "confirmed" || o.Status == "reverted" || o.Status == "expired" || o.Status == "failed" || o.Status == "cancelled"
	case "credit-operations":
		var o creditsession.Journal
		if json.Unmarshal(r.Value, &o) != nil {
			return false
		}
		return o.Status == "confirmed" || o.Status == "reverted" || o.Status == "failed"
	}
	return false
}
func PrepareRecordMetadata(v *WalletState) error {
	if v.Records.Version == 0 {
		v.Records.Version = 1
		v.Records.IndexSecret = make([]byte, 32)
		if _, e := rand.Read(v.Records.IndexSecret); e != nil {
			return e
		}
		v.Records.Active = map[string]RecordManifestEntry{}
		v.Records.Counts = map[string]uint64{}
	}
	if v.Records.Version != 1 || len(v.Records.IndexSecret) != 32 || v.Records.Active == nil || v.Records.Counts == nil {
		return errors.New("invalid wallet record metadata")
	}
	_, err := v.retainSpentInputs()
	return err
}

type JournalRestorer interface {
	RestoreExternalizedOperations(context.Context, WalletScope) error
}
