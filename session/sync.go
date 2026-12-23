package session

import (
	"context"
	"errors"
	"github.com/ethereum/go-ethereum/common"
	protocolrpc "github.com/invisi-labs/invisi-sdk-go/rpc"
	creditsession "github.com/invisi-labs/invisi-sdk-go/session/credit"
)

func (s *WalletSession) invalidate(ctx context.Context) error {
	return s.options.Store.Update(ctx, s.scope, func(state *WalletState) error {
		state.Invalidated = true
		// Compact invalidation can also mean a transient header failure.
		// Block all use immediately, then let canonical verification decide
		// which leases and resolutions are affected, including archived ones.
		if state.Scan.hasCompactHistory() {
			return nil
		}
		for id, record := range state.Operations {
			if record.Status == "cancelled" {
				continue
			}
			if (record.Status == "failed" || record.Status == "expired") && !record.Externalized {
				continue
			}
			record.Status = "reorged"
			record.ResolvedAt = nil
			record.WorkerID = ""
			state.Operations[id] = record
		}
		for id, record := range state.PostpaidCredit.Operations {
			if record.Externalized {
				record.Status = "reorged"
				record.WorkerID = ""
				state.PostpaidCredit.Operations[id] = record
			}
		}
		return nil
	})
}

type RefreshOptions struct {
	FromBlock uint64
	ToBlock   *uint64
	Reset     bool
	PageSize  uint64
}

type RefreshResult struct {
	Block                    *protocolrpc.CanonicalBlock
	AddedNotes, AddedCredits int
}

// Restore in-flight authority before publishing any newly discovered inputs,
// including deliveries that could only be decrypted on a later retry.
func restorePaymentReservations(state *WalletState) error {
	if err := restoreReservations(state); err != nil {
		return err
	}
	return restoreCreditReservations(&state.PostpaidCredit)
}

// Replay unresolved Credit reservations after a reset without releasing externalized authority.
func restoreCreditReservations(state *creditsession.State) error {
	var claims []inputClaim
	for id, record := range state.Operations {
		switch record.Status {
		case "confirmed", "reverted", "failed", "cancelled", "expired", "rejected":
			continue
		}
		var inputs []common.Hash
		for _, input := range record.Intent.Inputs {
			c, e := input.State.Commitment()
			if e != nil {
				return e
			}
			inputs = append(inputs, common.Hash(c.Bytes()))
		}
		claims = append(claims, inputClaim{id, inputs, record.ReconcileOnly, record.Externalized || len(record.Calldata) != 0 || record.BroadcasterRequest != nil || record.BroadcasterRequestID != "" || record.TransactionHash != (common.Hash{})})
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
		state.Operations[id] = op
	}
	for key, g := range state.Grants {
		if abandoned[g.ReservedBy] {
			g.ReservedBy = ""
		}
		if id := owners[g.Commitment]; id != "" && (state.Operations[id].ReconcileOnly || !g.Consumed && g.GrantStatus == 1) {
			if prior := g.ReservedBy; prior != "" && prior != id && !(state.Operations[id].ReconcileOnly && state.Operations[prior].ReconcileOnly) {
				return errors.New("conflicting persisted Credit reservations")
			}
			g.ReservedBy = id
		}
		state.Grants[key] = g
	}
	return nil
}
