package session

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/json"
	"errors"
	"reflect"
	"sync"

	"github.com/ethereum/go-ethereum/common"

	"github.com/invisi-labs/invisi-sdk-go/internal/storewatch"
	transaction "github.com/invisi-labs/invisi-sdk-go/internal/transaction"
	protocolrpc "github.com/invisi-labs/invisi-sdk-go/rpc"
	creditsession "github.com/invisi-labs/invisi-sdk-go/session/credit"
)

type OperationRecord struct {
	ResolvedAt       *protocolrpc.CanonicalBlock
	ID, Kind, Status string
	TransactionHash  common.Hash
	Inputs           []common.Hash
	CallData         []byte
	Deadline         uint64
	Plan             json.RawMessage
	Proof            json.RawMessage
	WorkerID         string
	Externalized     bool
	ReconcileOnly    bool `json:",omitempty"`
}

type WalletState struct {
	// PendingChanges keeps display-only change through journal archival.
	// A nil index denotes an older snapshot without delivery tracking.
	PendingChanges map[string]*pendingChange
	// ReversibleResults indexes journal outcomes above the wallet's own
	// finalized checkpoint, including outcomes in cold storage. A nil slice
	// denotes a legacy snapshot whose archives have not been indexed yet.
	ReversibleResults   []protocolrpc.CanonicalBlock
	PreparationSnapshot *transaction.PreparationSnapshot `json:",omitempty"`
	Scan                PrivateScanState
	Records             RecordMetadata
	FormatVersion       int
	PostpaidCredit      creditsession.State
	Revision            uint64
	DiscoveryThrough    *protocolrpc.CanonicalBlock
	Notes               map[common.Hash]StoredNote
	Operations          map[string]OperationRecord
	ObservedThrough     *protocolrpc.CanonicalBlock
	Invalidated         bool
	CheckedThrough      *protocolrpc.CanonicalBlock
}

func emptyState() WalletState {
	return WalletState{FormatVersion: 2, PostpaidCredit: creditsession.EmptyState(), Notes: map[common.Hash]StoredNote{}, Operations: map[string]OperationRecord{}}
}

func CloneState(s WalletState) (WalletState, error) {
	raw, e := json.Marshal(s)
	if e != nil {
		return WalletState{}, e
	}
	var result WalletState
	e = json.Unmarshal(raw, &result)
	return result, e
}

type WalletStore interface {
	ReadSnapshot(context.Context, WalletScope) (WalletState, error)
	Update(context.Context, WalletScope, func(*WalletState) error) error
}

type MemoryWalletStore struct {
	mu            sync.Mutex
	states        map[string]WalletState
	archives      map[string]map[string]WalletRecord
	recentRecords int
	recordCodec   *EncryptedWalletCodec
}

func NewMemoryWalletStore(options ...MemoryWalletStoreOptions) *MemoryWalletStore {
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	codec, _ := NewEncryptedWalletCodec(key)
	clear(key)
	recent := 128
	if len(options) > 0 {
		recent = options[0].RecentRecords
	}
	return &MemoryWalletStore{states: map[string]WalletState{}, archives: map[string]map[string]WalletRecord{}, recentRecords: recent, recordCodec: codec}
}

func (m *MemoryWalletStore) ReadSnapshot(ctx context.Context, scope WalletScope) (WalletState, error) {
	if e := ctx.Err(); e != nil {
		return WalletState{}, e
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.states[scope.Key()]
	if !ok {
		s = emptyState()
	}
	return CloneState(s)
}

func (m *MemoryWalletStore) ObserveScopeWrites(scope string) func() bool {
	return storewatch.Observe(m, scope)
}

func (m *MemoryWalletStore) Update(ctx context.Context, scope WalletScope, update func(*WalletState) error) error {
	defer storewatch.Write(m, scope.Key())()
	if e := ctx.Err(); e != nil {
		return e
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.states[scope.Key()]
	if !ok {
		s = emptyState()
	}
	clone, e := CloneState(s)
	if e != nil {
		return e
	}
	if e = update(&clone); e != nil {
		return e
	}
	if s.Records.Version != 0 && !reflect.DeepEqual(clone.Records, s.Records) {
		return errors.New("wallet storage metadata must be preserved")
	}
	if s.Revision >= 1<<63-1 {
		return errors.New("wallet revision exhausted")
	}
	clone.Revision = s.Revision + 1
	if e := ctx.Err(); e != nil {
		return e
	}
	saved, e := CloneState(clone)
	if e != nil {
		return e
	}
	if m.archives != nil {
		archive, e := m.retainRecords(scope, &saved)
		if e != nil {
			return e
		}
		existing := m.archives[scope.Key()]
		if existing == nil {
			existing = map[string]WalletRecord{}
		}
		// A compact rewind stages all retained records before the atomic write.
		// Also drop orphaned outputs which had already fallen out of the active set.
		if saved.Scan.RewindRevision == saved.Revision {
			keep := make(map[string]bool, len(archive))
			for _, r := range archive {
				keep[RecordLocator(saved.Records.IndexSecret, r.Kind, r.Key)] = true
			}
			for locator, r := range existing {
				if _, active := saved.Records.Active[locator]; !active && !keep[locator] && (r.Kind == "notes" || r.Kind == "credits") {
					delete(existing, locator)
					saved.Records.Counts[r.Kind]--
				}
			}
		}
		for locator := range saved.Records.Active {
			delete(existing, locator)
		}
		for _, r := range archive {
			existing[RecordLocator(saved.Records.IndexSecret, r.Kind, r.Key)] = r
		}
		m.archives[scope.Key()] = existing
	}
	m.states[scope.Key()] = saved
	return nil
}

type EncryptedWalletCodec struct{ aead cipher.AEAD }

func NewEncryptedWalletCodec(key []byte) (*EncryptedWalletCodec, error) {
	if len(key) != 32 {
		return nil, errors.New("wallet storage key must contain 32 bytes")
	}
	block, e := aes.NewCipher(key)
	if e != nil {
		return nil, e
	}
	aead, e := cipher.NewGCM(block)
	if e != nil {
		return nil, e
	}
	return &EncryptedWalletCodec{aead}, nil
}

func (c *EncryptedWalletCodec) Seal(scope WalletScope, state WalletState) ([]byte, error) {
	state.FormatVersion = 2
	if state.PostpaidCredit.Version == 0 {
		state.PostpaidCredit = creditsession.EmptyState()
	}
	raw, e := json.Marshal(state)
	if e != nil {
		return nil, e
	}
	defer clear(raw)
	nonce := make([]byte, c.aead.NonceSize())
	if _, e = rand.Read(nonce); e != nil {
		return nil, e
	}
	return c.aead.Seal(nonce, nonce, raw, []byte("Invisi.WalletStore.v1:"+scope.Key())), nil
}

func (c *EncryptedWalletCodec) decode(scope WalletScope, data []byte) (WalletState, error) {
	if len(data) < c.aead.NonceSize()+c.aead.Overhead() {
		return WalletState{}, errors.New("invalid encrypted wallet state")
	}
	nonce := data[:c.aead.NonceSize()]
	plain, e := c.aead.Open(nil, nonce, data[len(nonce):], []byte("Invisi.WalletStore.v1:"+scope.Key()))
	if e != nil {
		return WalletState{}, errors.New("wallet state authentication failed")
	}
	defer clear(plain)
	s := emptyState()
	e = json.Unmarshal(plain, &s)
	if e != nil {
		return WalletState{}, e
	}

	return s, nil
}

func normalizeWalletVersion(s WalletState) (WalletState, error) {
	if s.FormatVersion != 0 && s.FormatVersion != 2 {
		return WalletState{}, errors.New("unsupported wallet storage version")
	}
	if s.PostpaidCredit.Version == 0 {
		s.PostpaidCredit = creditsession.EmptyState()
	}
	if s.PostpaidCredit.Version != 2 {
		return WalletState{}, errors.New("unsupported Credit storage schema")
	}
	s.FormatVersion = 2
	return s, nil
}
func (c *EncryptedWalletCodec) Open(scope WalletScope, data []byte) (WalletState, error) {
	state, err := c.decode(scope, data)
	if err != nil {
		return WalletState{}, err
	}
	return normalizeWalletVersion(state)
}

// Several operations can regain a claim to the same input after a fork.
// ReservedBy is a single display owner. All unresolved operations remain in
// the journal and a later resolution recomputes the remaining claims.
type inputClaim struct {
	id                          string
	inputs                      []common.Hash
	reconcileOnly, externalized bool
}

func reservationOwners(claims []inputClaim) (map[common.Hash]string, map[string]bool, error) {
	owners := map[common.Hash]string{}
	abandoned := map[string]bool{}
	// Process all affected external payments before considering local work.
	// The order in which a store returns journals must not affect ownership.
	for _, c := range claims {
		if !c.reconcileOnly {
			continue
		}
		for _, h := range c.inputs {
			if prior := owners[h]; prior == "" || c.id < prior {
				owners[h] = c.id
			}
		}
	}
	for _, c := range claims {
		if c.externalized || c.reconcileOnly {
			continue
		}
		for _, h := range c.inputs {
			if owners[h] != "" {
				abandoned[c.id] = true
				break
			}
		}
	}
	for _, c := range claims {
		if c.reconcileOnly || abandoned[c.id] {
			continue
		}
		for _, h := range c.inputs {
			if prior := owners[h]; prior != "" && prior != c.id {
				return nil, nil, errors.New("conflicting persisted input reservations")
			}
			owners[h] = c.id
		}
	}
	return owners, abandoned, nil
}

func restoreReservations(state *WalletState) error {
	var claims []inputClaim
	for id, record := range state.Operations {
		if record.Status == "confirmed" || record.Status == "expired" || record.Status == "reverted" && record.ResolvedAt != nil || record.Status == "cancelled" && record.ResolvedAt != nil || record.Status == "failed" && (!record.Externalized || record.ResolvedAt != nil) {
			continue
		}
		inputs := record.Inputs
		if len(inputs) == 0 {
			var plan transaction.Plan
			if err := json.Unmarshal(record.Plan, &plan); err != nil {
				return err
			}
			for _, input := range plan.Inputs {
				inputs = append(inputs, input.Commitment)
			}
		}
		claims = append(claims, inputClaim{id, inputs, record.ReconcileOnly, record.Externalized || record.TransactionHash != (common.Hash{})})
	}
	owners, abandoned, err := reservationOwners(claims)
	if err != nil {
		return err
	}
	for id := range abandoned {
		op := state.Operations[id]
		op.Status = "failed"
		op.WorkerID = ""
		op.Proof = nil
		op.CallData = nil
		state.Operations[id] = op
	}
	for key, n := range state.Notes {
		if abandoned[n.ReservedBy] {
			n.ReservedBy = ""
		}
		if id := owners[key]; id != "" && (!n.Spent || state.Operations[id].ReconcileOnly) {
			if prior := n.ReservedBy; prior != "" && prior != id && !(state.Operations[id].ReconcileOnly && state.Operations[prior].ReconcileOnly) {
				return errors.New("conflicting persisted note reservations")
			}
			n.ReservedBy = id
		}
		state.Notes[key] = n
	}
	return nil
}

type WalletScope = transaction.WalletScope
type StoredNote = transaction.NoteRecord
