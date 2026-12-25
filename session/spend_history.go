package session

import (
	"context"
	"errors"
	"math/big"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/invisi-labs/invisi-sdk-go/primitives"
	protocolrpc "github.com/invisi-labs/invisi-sdk-go/rpc"
)

type SpendInput struct {
	Commitment common.Hash
	Amount     *big.Int
}
type SpendWithdrawal struct {
	Recipient common.Address
	Amount    *big.Int
}
type SpendAmounts struct {
	Payment, Funding, Fee *big.Int
	FeeRecipients         []common.Address
	Withdrawals           []SpendWithdrawal
	Inputs                []SpendInput
}

// RecoveredSpend is a read-only projection for a transaction and asset.
// Amounts is nil if the available evidence cannot isolate the wallet's payment.
type RecoveredSpend struct {
	TransactionHash   common.Hash
	TokenAddress      common.Address
	Block             protocolrpc.CanonicalBlock
	Debited, Returned *big.Int
	OwnedOutputs      []common.Hash
	Amounts           *SpendAmounts
}

type SpendHistory struct {
	Revision        uint64
	RecoveredSpends []RecoveredSpend
	RepairFrom      *uint64
}

func (s *WalletSession) GetRecoveredSpends(ctx context.Context, o HistoryOptions) (SpendHistory, error) {
	var token common.Address
	if o.TokenAddress != nil {
		token = *o.TokenAddress
	}
	if s.options.Store == nil {
		return SpendHistory{}, errors.New("spend history requires a managed wallet store")
	}
	v, err := s.fullHistorySnapshot(ctx)
	if err != nil {
		return SpendHistory{}, err
	}
	return projectSpends(v, s.scope, o.TokenAddress != nil, token)
}

type spendKey struct {
	hash  common.Hash
	token common.Address
}

func projectSpends(v WalletState, scope WalletScope, filter bool, token common.Address) (SpendHistory, error) {
	h := SpendHistory{Revision: v.Revision, RecoveredSpends: []RecoveredSpend{}}
	if v.Invalidated || v.ObservedThrough == nil || len(v.Scan.PendingBranch) > 0 {
		return h, nil
	}
	inputs := map[common.Hash]StoredNote{}
	for _, n := range v.Notes {
		if !n.Spent || n.Nullifier == (common.Hash{}) {
			continue
		}
		if _, ok := inputs[n.Nullifier]; ok {
			return h, errors.New("duplicate spent input")
		}
		inputs[n.Nullifier] = n
	}
	uncertain := map[common.Hash]bool{}
	for _, u := range v.Scan.Unresolved {
		uncertain[common.HexToHash(u.Params.Context.OutputCommitment)] = true
	}
	rows := map[spendKey]*RecoveredSpend{}
	used := map[common.Hash]bool{}
	outputs := map[common.Hash]bool{}
	var entries map[common.Hash]IndexedSpend
	if v.Scan.Spends != nil {
		entries = v.Scan.Spends.Entries
	}
	// Stable ordering also fixes the order of inputs and withdrawals in an aggregate.
	ids := make([]common.Hash, 0, len(entries))
	for id := range entries {
		ids = append(ids, id)
	}
	slices.SortFunc(ids, common.Hash.Cmp)
	for _, id := range ids {
		op := entries[id]
		f := op.Fact
		if filter && token != f.Token {
			continue
		}
		var matched []SpendInput
		debit := new(big.Int)
		for _, nf := range f.Inputs {
			n, ok := inputs[nf]
			if !ok {
				continue
			}
			if used[nf] || f.Token.Big().Cmp(primitives.ElementToBigInt(n.Note.TokenAddress)) != 0 || id != f.OperationID {
				return h, errors.New("inconsistent recovered input")
			}
			used[nf] = true
			amount := primitives.ElementToBigInt(n.Note.Amount)
			debit.Add(debit, amount)
			matched = append(matched, SpendInput{n.Commitment, amount})
		}
		if len(matched) == 0 && (len(f.Inputs) > 0 || !fundedBy(f, scope.OwnerAddress)) {
			continue
		}
		if id != f.OperationID || f.TransactionHash == (common.Hash{}) {
			return h, errors.New("inconsistent recovered operation")
		}
		key := spendKey{f.TransactionHash, f.Token}
		row := rows[key]
		if row == nil {
			row = &RecoveredSpend{TransactionHash: f.TransactionHash, TokenAddress: f.Token, Block: op.Block, Debited: new(big.Int), Returned: new(big.Int),
				Amounts: &SpendAmounts{Payment: new(big.Int), Funding: new(big.Int), Fee: new(big.Int)}}
			rows[key] = row
		}
		if row.Block != op.Block {
			return h, errors.New("inconsistent recovered block")
		}
		row.Debited.Add(row.Debited, debit)
		returned := new(big.Int)
		// A shield delivers a new incoming note, not returned change.
		if len(f.Inputs) > 0 || f.PublicTransfer {
			for _, c := range f.Outputs {
				if uncertain[c] {
					row.Amounts = nil
				}
				n, ok := v.Notes[c]
				if !ok {
					continue
				}
				if outputs[c] || n.Commitment != c || n.TransactionHash != f.TransactionHash || n.Block == nil || n.Block.Number != op.Block.Number || n.Block.Hash != op.Block.Hash || f.Token.Big().Cmp(primitives.ElementToBigInt(n.Note.TokenAddress)) != 0 {
					row.Amounts = nil
					continue
				}
				outputs[c] = true
				returned.Add(returned, primitives.ElementToBigInt(n.Note.Amount))
				row.OwnedOutputs = append(row.OwnedOutputs, c)
			}
		}
		row.Returned.Add(row.Returned, returned)
		if row.Amounts == nil || len(matched) != len(f.Inputs) || f.Funding == nil || f.Fee == nil || f.Withdrawal == nil || (f.Funding.Sign() > 0 && f.Payer != scope.OwnerAddress) {
			row.Amounts = nil
			continue
		}
		payment := new(big.Int).Add(debit, f.Funding)
		payment.Sub(payment, returned).Sub(payment, f.Fee)
		if payment.Cmp(f.Withdrawal) < 0 {
			row.Amounts = nil
			continue
		}
		a := row.Amounts
		a.Payment.Add(a.Payment, payment)
		a.Funding.Add(a.Funding, f.Funding)
		a.Fee.Add(a.Fee, f.Fee)
		a.Inputs = append(a.Inputs, matched...)
		if f.Fee.Sign() > 0 && !slices.Contains(a.FeeRecipients, f.FeeRecipient) {
			a.FeeRecipients = append(a.FeeRecipients, f.FeeRecipient)
		}
		if f.Withdrawal.Sign() > 0 {
			a.Withdrawals = append(a.Withdrawals, SpendWithdrawal{f.Recipient, new(big.Int).Set(f.Withdrawal)})
		}
	}
	for _, r := range rows {
		if r.Debited.Sign() == 0 && r.Amounts == nil {
			continue
		}
		h.RecoveredSpends = append(h.RecoveredSpends, *r)
	}
	slices.SortFunc(h.RecoveredSpends, func(a, b RecoveredSpend) int {
		if a.Block.Number < b.Block.Number {
			return -1
		}
		if a.Block.Number > b.Block.Number {
			return 1
		}
		if cmp := a.TransactionHash.Cmp(b.TransactionHash); cmp != 0 {
			return cmp
		}
		return a.TokenAddress.Cmp(b.TokenAddress)
	})
	if v.DiscoveryThrough != nil && v.Scan.Compact {
		end := v.DiscoveryThrough.Number
		awaiting := map[common.Hash]bool{}
		for _, op := range v.Operations {
			if op.Status == "confirmed" && op.TransactionHash != (common.Hash{}) && op.ResolvedAt != nil && op.ResolvedAt.Number > end {
				for _, c := range op.Inputs {
					awaiting[c] = true
				}
			}
		}
		for nf, n := range inputs {
			if used[nf] || awaiting[n.Commitment] || n.TransactionHash == (common.Hash{}) || n.Block == nil || n.Block.Number > end || (filter && token.Big().Cmp(primitives.ElementToBigInt(n.Note.TokenAddress)) != 0) {
				continue
			}
			if h.RepairFrom == nil || n.Block.Number < *h.RepairFrom {
				from := n.Block.Number
				h.RepairFrom = &from
			}
		}
	}
	return h, nil
}

// RecoverSpendHistory repairs at most one compact page. A non-nil return
// value is the first uncovered height for the next call. No discovery
// cursor, inventory flag, or operation journal is advanced by this method.
func (s *WalletSession) RecoverSpendHistory(ctx context.Context, from *uint64) (*uint64, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.publicHistory == nil || s.options.Store == nil {
		return nil, errors.New("spend repair requires a managed session")
	}
	if s.publicHistory.options.Mode != CompactHistory {
		return nil, nil
	}
	var lo uint64
	if from != nil {
		lo = *from
	}
	v, err := s.fullHistorySnapshot(ctx)
	if err != nil {
		return nil, err
	}
	if v.Invalidated {
		return nil, errors.New("wallet requires resynchronization")
	}
	h, err := projectSpends(v, s.scope, false, common.Address{})
	if err != nil || h.RepairFrom == nil {
		return nil, err
	}
	lo = max(lo, *h.RepairFrom)
	tip := *v.DiscoveryThrough
	if lo > tip.Number {
		return nil, nil
	}
	hi := lo + min(tip.Number-lo, protocolrpc.MaxEventBlocks-1)
	if err = s.canonical(ctx, tip); err != nil {
		return nil, err
	}
	done := errors.New("spend repair page processed")
	var next *uint64
	err = s.publicHistory.walkPages(ctx, BlockRange{lo, hi}, false, "forward", 100, func(p PublicPage) error {
		if p.Range.FromBlock != lo || p.Block.Number < lo || p.Block.Number > hi || p.Range.ToBlock != p.Block.Number {
			return errors.New("unexpected spend repair coverage")
		}
		changed, e := s.indexSpends(ctx, &v, p, false)
		if e != nil {
			return e
		}
		if e = s.canonical(ctx, tip); e != nil {
			return e
		}
		current, e := s.fencedSnapshot(ctx)
		if e != nil {
			return e
		}
		if current.Invalidated || current.Revision != v.Revision {
			return errors.New("wallet changed during spend repair")
		}
		if changed {
			current.Scan.Spends = v.Scan.Spends
			if e = s.commitPrivateBatch(ctx, v.Scan.Generation, v.Revision, current); e != nil {
				return e
			}
		}
		if p.Block.Number < tip.Number {
			height := p.Block.Number + 1
			next = &height
		}
		return done
	})
	if errors.Is(err, done) {
		return next, nil
	}
	if err == nil {
		err = ErrCompactHistoryPending
	}
	return nil, err
}
