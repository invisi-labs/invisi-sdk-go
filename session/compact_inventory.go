package session

import (
	"context"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	protocolrpc "github.com/invisi-labs/invisi-sdk-go/rpc"
	creditsession "github.com/invisi-labs/invisi-sdk-go/session/credit"
)

const inventoryAuditSeconds = 300
const maxSpendHints = 4096

// Stored with the private scan, never in the shared public cache. A projection
// advances CheckedThrough but must not move the independent audit deadline.
type CompactInventory struct {
	Audit     protocolrpc.CanonicalBlock
	Unmatched map[common.Hash]uint64 `json:",omitempty"`
}

func inventoryQuiet(v WalletState) bool {
	for _, op := range v.Operations {
		switch op.Status {
		case "confirmed", "reverted":
		case "expired", "failed", "cancelled":
			if op.Externalized && op.ResolvedAt == nil {
				return false
			}
		default:
			return false
		}
	}
	for _, op := range v.PostpaidCredit.Operations {
		switch op.Status {
		case "confirmed", "reverted":
		case "failed":
			if op.Externalized && op.ResolvedAt == nil {
				return false
			}
		default:
			return false
		}
	}
	for _, n := range v.Notes {
		if n.ReservedBy != "" {
			return false
		}
	}
	for _, g := range v.PostpaidCredit.Grants {
		if g.ReservedBy != "" {
			return false
		}
	}
	return true
}

func canProject(v WalletState, page PublicPage, head protocolrpc.CanonicalBlock) bool {
	index, prev := v.Scan.Inventory, v.CheckedThrough
	if index == nil || prev == nil || !v.Scan.Compact || v.Invalidated || len(v.Scan.PendingBranch) > 0 ||
		v.Scan.CreditReplayTarget != 0 || v.ObservedThrough == nil || *v.ObservedThrough != *prev ||
		index.Audit.Number > prev.Number || index.Audit.Number == prev.Number && index.Audit.Hash != prev.Hash ||
		head.Timestamp < prev.Timestamp || prev.Timestamp < index.Audit.Timestamp ||
		head.Timestamp-index.Audit.Timestamp >= inventoryAuditSeconds || !inventoryQuiet(v) {
		return false
	}
	if head.Number == prev.Number {
		return head == *prev
	}
	// A clipped page cannot certify the gap between its end and the live head.
	return head.Number > prev.Number && page.Block == head && page.Range.ToBlock == head.Number && page.Range.FromBlock <= prev.Number+1
}

// Project only unchanged inputs. A newly discovered output is always checked
// independently, even if an earlier reverse scan evicted its spend hint.
func (s *WalletSession) checkCompactInventory(ctx context.Context, before WalletState, next *WalletState, page PublicPage, head protocolrpc.CanonicalBlock) error {
	index := next.Scan.Inventory
	extend := index != nil && before.Scan.Generation == next.Scan.Generation && canProject(before, page, head)
	if index == nil {
		index = &CompactInventory{}
	}
	hints := index.Unmatched
	if hints == nil {
		hints = make(map[common.Hash]uint64)
	}
	changed := make(map[common.Hash]uint64)
	creditChange := false
	for _, tx := range page.Transactions {
		b := tx.Batch
		for _, nf := range b.Nullifiers {
			changed[nf] = b.Block.Number
		}
		for _, nf := range b.CreditNullifiers {
			changed[nf] = b.Block.Number
		}
		if len(b.CreditNullifiers) > 0 || len(b.CreditStates) > 0 {
			creditChange = true
		}
		for _, event := range b.Events {
			switch event.Name {
			case "NoteStateTransition", "NoteOperation", "NoteOutputs", "TreeCreated", "CommitmentsInserted", "PublicDeposit", "PublicWithdrawal", "BroadcasterFee", "TransactAggregated":
			case "CreditCreated", "CreditUpdated", "CreditRevoked", "CreditDrawn":
				creditChange = true
			default:
				extend = false
			}
		}
	}
	matched := make(map[common.Hash]bool)
	match := func(nf common.Hash) bool {
		_, old := hints[nf]
		_, current := changed[nf]
		if old || current {
			matched[nf] = true
		}
		return old || current
	}
	reads := WalletState{Notes: make(map[common.Hash]StoredNote), PostpaidCredit: creditsession.EmptyState()}
	for k, n := range next.Notes {
		old, ok := before.Notes[k]
		if match(n.Nullifier) || !extend || !ok || old.Nullifier != n.Nullifier || old.CheckedThrough == nil || *old.CheckedThrough != *before.CheckedThrough {
			reads.Notes[k] = n
		}
	}
	for k, g := range next.PostpaidCredit.Grants {
		old, ok := before.PostpaidCredit.Grants[k]
		if match(g.Nullifier) || !extend || creditChange || !ok || old.Nullifier != g.Nullifier || old.GrantStatusBlock == nil || *old.GrantStatusBlock != *before.CheckedThrough {
			reads.PostpaidCredit.Grants[k] = g
		}
	}
	if !extend {
		if trusted := s.trustedCompactProvider(); trusted != nil {
			if err := trusted.ValidateCompactDeployment(ctx, s.protocol.Deployment(), head); err != nil {
				return err
			}
		} else if err := s.protocol.ValidateDeployment(ctx, s.options.Provider); err != nil {
			return err
		}
	}
	if err := s.checkKnownState(ctx, &reads, head); err != nil {
		return err
	}
	// Recheck the previous private anchor after the reads. A page can
	// arrive while another worker observes a fork.
	if before.Scan.ResetRevision == next.Scan.ResetRevision {
		for i, anchor := range []*protocolrpc.CanonicalBlock{before.ObservedThrough, before.CheckedThrough} {
			if anchor == nil || *anchor == head || (i == 1 && before.ObservedThrough != nil && *anchor == *before.ObservedThrough) {
				continue
			}
			if err := s.canonical(ctx, *anchor); err != nil {
				return err
			}
		}
	}
	if err := s.protocol.ValidateNetwork(ctx, s.options.Provider); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	for k, n := range next.Notes {
		if checked, ok := reads.Notes[k]; ok {
			n = checked
		} else {
			n.Spent = before.Notes[k].Spent
			n.CheckedThrough = &head
		}
		if matched[n.Nullifier] && !n.Spent {
			return errors.New("compact spend conflicts with live note state")
		}
		next.Notes[k] = n
	}
	for k, g := range next.PostpaidCredit.Grants {
		if checked, ok := reads.PostpaidCredit.Grants[k]; ok {
			g = checked
		} else {
			g = before.PostpaidCredit.Grants[k]
			g.GrantStatusBlock = &head
		}
		if matched[g.Nullifier] && !g.Consumed {
			return errors.New("compact spend conflicts with live credit state")
		}
		next.PostpaidCredit.Grants[k] = g
	}
	for nf := range matched {
		delete(hints, nf)
		delete(changed, nf)
	}
	for nf, height := range changed {
		if len(hints) >= maxSpendHints {
			break
		}
		hints[nf] = height
	}
	index.Unmatched = hints
	if !extend {
		index.Audit = head
	}
	next.Scan.Inventory = index
	next.Scan.ChainHead = &head
	next.CheckedThrough = &head
	next.PreparationSnapshot = nil
	return nil
}
