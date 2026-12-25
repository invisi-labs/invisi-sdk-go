package session

import (
	"context"
	"errors"
	"math/big"
	"reflect"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/invisi-labs/invisi-sdk-go/protocol"
	"github.com/invisi-labs/invisi-sdk-go/protocol/receipts"
	protocolrpc "github.com/invisi-labs/invisi-sdk-go/rpc"
)

// SpendIndex is private wallet metadata. A spent input may already be in
// cold storage when discovery reaches its consuming operation.
type SpendIndex struct {
	KnownSpent map[common.Hash]common.Hash
	Entries    map[common.Hash]IndexedSpend
}
type IndexedSpend struct {
	Block protocolrpc.CanonicalBlock
	Fact  receipts.NoteSpend
}

func fundedBy(f receipts.NoteSpend, owner common.Address) bool {
	return owner != (common.Address{}) && f.Payer == owner && f.Funding != nil && f.Funding.Sign() > 0
}

func (i *SpendIndex) owns(f receipts.NoteSpend, owner common.Address) bool {
	return fundedBy(f, owner) || i.ownsInputs(f)
}

func (i *SpendIndex) ownsInputs(f receipts.NoteSpend) bool {
	return slices.ContainsFunc(f.Inputs, func(nf common.Hash) bool { _, ok := i.KnownSpent[nf]; return ok })
}

func rewindSpends(v *WalletState, stable *protocolrpc.CanonicalBlock) {
	i := v.Scan.Spends
	if i == nil {
		return
	}
	known := map[common.Hash]common.Hash{}
	for id, op := range i.Entries {
		if !retainedAt(stable, &op.Block) {
			delete(i.Entries, id)
			continue
		}
		for _, nf := range op.Fact.Inputs {
			if c, ok := i.KnownSpent[nf]; ok {
				known[nf] = c
			}
		}
	}
	i.KnownSpent = known
}

// Re-decode retained pages (including pages written by older SDKs) with
// the same operation ID and aggregate checks as newly downloaded pages.
func (s *WalletSession) spendFacts(tx PublicTransaction) ([]receipts.NoteSpend, error) {
	b := tx.Batch
	if len(b.Spends) != 0 || len(b.Logs) == 0 && len(b.Nullifiers) == 0 {
		return b.Spends, nil
	}
	d, err := receipts.NewDecoder(protocol.TransactionContext{ChainID: new(big.Int).SetUint64(s.scope.ChainID), ProtocolAddress: s.scope.ProtocolAddress})
	if err != nil {
		return nil, err
	}
	decoded, err := d.Decode(b.Block, b.Logs)
	if err != nil {
		return nil, err
	}
	if !slices.Equal(decoded.Nullifiers, b.Nullifiers) {
		return nil, errors.New("retained spend input mismatch")
	}
	return decoded.Spends, nil
}

// Compare the numeric values, since a JSON round trip can change the
// representation of zero in a big.Int.
func sameSpendFact(a, b receipts.NoteSpend) bool {
	if a.Fee == nil || a.Withdrawal == nil || a.Funding == nil || b.Fee == nil || b.Withdrawal == nil || b.Funding == nil ||
		a.Fee.Cmp(b.Fee) != 0 || a.Withdrawal.Cmp(b.Withdrawal) != 0 || a.Funding.Cmp(b.Funding) != 0 {
		return false
	}
	a.Fee, a.Withdrawal, a.Funding = nil, nil, nil
	b.Fee, b.Withdrawal, b.Funding = nil, nil, nil
	return reflect.DeepEqual(a, b)
}

const maxReverseSpends = 4096

// retainSpentInputs runs before archival too. Confirmation or a state-only
// refresh can move an input to cold storage ahead of its discovery page.
func (v *WalletState) retainSpentInputs() (bool, error) {
	i := v.Scan.Spends
	if i != nil && (i.KnownSpent == nil || i.Entries == nil) {
		return false, errors.New("invalid spend index")
	}
	changed := false
	for id, n := range v.Notes {
		if !n.Spent || n.Nullifier == (common.Hash{}) {
			continue
		}
		if i == nil {
			i = &SpendIndex{KnownSpent: map[common.Hash]common.Hash{}, Entries: map[common.Hash]IndexedSpend{}}
			v.Scan.Spends = i
		}
		if prev, ok := i.KnownSpent[n.Nullifier]; ok {
			if prev != id {
				return false, errors.New("conflicting spent input")
			}
			continue
		}
		i.KnownSpent[n.Nullifier] = id
		changed = true
	}
	return changed, nil
}

func (s *WalletSession) indexSpends(ctx context.Context, v *WalletState, page PublicPage, scanning bool) (bool, error) {
	added, err := v.retainSpentInputs()
	if err != nil {
		return false, err
	}
	// Empty repair pages never write a revision just to remember input IDs.
	changed := scanning && added
	i := v.Scan.Spends
	if i == nil {
		i = &SpendIndex{KnownSpent: map[common.Hash]common.Hash{}, Entries: map[common.Hash]IndexedSpend{}}
	}
	trusted := s.trustedCompactProvider() != nil
	for _, tx := range page.Transactions {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		b := tx.block()
		gap := !retainedAt(v.DiscoveryThrough, &b)
		hint := trusted && scanning && gap && len(i.Entries) < maxReverseSpends
		if !hint && len(tx.Batch.Spends) == 0 && !i.ownsInputs(receipts.NoteSpend{Inputs: tx.Batch.Nullifiers}) &&
			!slices.ContainsFunc(tx.Batch.Events, func(e receipts.Event) bool { return e.Name == "PublicDeposit" }) && len(tx.Batch.Events) > 0 {
			continue
		}
		facts, err := s.spendFacts(tx)
		if err != nil {
			return false, err
		}
		var verified *PublicTransaction
		for _, fact := range facts {
			owned := i.owns(fact, s.scope.OwnerAddress)
			if !owned && (len(fact.Inputs) == 0 || !hint || len(i.Entries) >= maxReverseSpends) {
				continue
			}
			op := IndexedSpend{Block: b, Fact: fact}
			if old, ok := i.Entries[fact.OperationID]; ok {
				if old.Block != b || !sameSpendFact(old.Fact, fact) {
					return false, errors.New("conflicting recovered operation")
				}
				continue
			}
			if v.Scan.Compact && !trusted {
				if verified == nil {
					receipt, err := s.loadPublicTransaction(ctx, fact.TransactionHash, b)
					if err != nil {
						return false, err
					}
					verified = &receipt
				}
				if verified.block() != b || !slices.ContainsFunc(verified.Batch.Spends, func(candidate receipts.NoteSpend) bool { return sameSpendFact(candidate, fact) }) {
					return false, errors.New("compact spend disagrees with canonical receipt")
				}
			}
			i.Entries[fact.OperationID] = op
			changed = true
		}
	}
	if v.DiscoveryThrough != nil {
		for id, op := range i.Entries {
			if op.Block.Number <= v.DiscoveryThrough.Number && !i.owns(op.Fact, s.scope.OwnerAddress) {
				delete(i.Entries, id)
				changed = true
			}
		}
	}
	if changed {
		v.Scan.Spends = i
	}
	return changed, ctx.Err()
}
