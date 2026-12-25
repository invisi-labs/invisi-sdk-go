package session

import (
	"context"
	"math/big"

	"github.com/ethereum/go-ethereum/common"

	"github.com/invisi-labs/invisi-sdk-go/primitives"
	protocolrpc "github.com/invisi-labs/invisi-sdk-go/rpc"
)

type BalanceSnapshot struct {
	// DisplayKnown includes checked, unreserved notes and PendingChange.
	// It can be partial while syncing. Use AvailableKnown for payments.
	DisplayKnown, PendingChange              *big.Int
	AvailableKnown, ConfirmedKnown, Reserved *big.Int
	TokenAddress                             common.Address
	Scope                                    WalletScope
	Invalidated                              bool
	CheckedThrough                           *protocolrpc.CanonicalBlock
	NoteCount                                int
}

func (s *WalletSession) Balance(ctx context.Context, token common.Address) (BalanceSnapshot, error) {
	state, e := s.fencedSnapshot(ctx)
	if e != nil {
		return BalanceSnapshot{}, e
	}
	checked := state.CheckedThrough

	result := BalanceSnapshot{AvailableKnown: new(big.Int), ConfirmedKnown: new(big.Int), Reserved: new(big.Int), CheckedThrough: checked, TokenAddress: token, Scope: s.scope, Invalidated: state.Invalidated}
	display := new(big.Int)
	for _, n := range state.Notes {
		if n.Spent || primitives.ElementToBigInt(n.Note.TokenAddress).Cmp(token.Big()) != 0 {
			continue
		}
		amount := primitives.ElementToBigInt(n.Note.Amount)
		result.ConfirmedKnown.Add(result.ConfirmedKnown, amount)
		if n.CheckedThrough == nil || checked == nil || *n.CheckedThrough != *checked {
			result.AvailableKnown = nil
		}
		if n.ReservedBy == "" {
			if n.CheckedThrough != nil {
				display.Add(display, amount)
			}
			if result.AvailableKnown != nil {
				result.AvailableKnown.Add(result.AvailableKnown, amount)
			}
			result.NoteCount++
		} else {
			result.Reserved.Add(result.Reserved, amount)
		}
	}
	if state.Invalidated || checked == nil || len(state.Scan.Unresolved) > 0 {
		result.AvailableKnown = nil
	}
	if state.Invalidated {
		result.CheckedThrough = nil
	}
	result.PendingChange = new(big.Int)
	if !state.Invalidated && len(state.Scan.PendingBranch) == 0 {
		result.PendingChange = state.pendingChangeFor(token)
		display.Add(display, result.PendingChange)
		if result.AvailableKnown != nil || display.Sign() > 0 {
			result.DisplayKnown = display
		}
	}
	return result, nil
}
