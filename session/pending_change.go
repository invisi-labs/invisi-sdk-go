package session

import (
	"encoding/json"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
)

// Only the fields needed after a confirmed operation moves to cold storage.
// These values never enter Notes, the reservation table or coin selection.
type pendingChange struct {
	Token     common.Address
	Inputs    []common.Hash
	Outputs   map[common.Hash]*big.Int
	Confirmed bool
}

// Decode only the parts of the frozen plan used for display. A local export,
// proof or quote alone does not establish that a payment was submitted.
func expectedChange(op OperationRecord) *pendingChange {
	var plan struct {
		ChangeAddress string
		Context       struct{ TokenAddress common.Address }
		Inputs        []struct{ Commitment common.Hash }
		Outputs       []struct {
			Change     bool
			Commitment common.Hash
			Amount     *big.Int
		}
		Broadcaster *struct {
			Request               *struct{}
			RequestID             string
			CancellationConfirmed bool
			SubmissionRefusal     string
		}
	}
	if json.Unmarshal(op.Plan, &plan) != nil || plan.ChangeAddress != "" {
		return nil
	}
	b := plan.Broadcaster
	if b != nil && (b.CancellationConfirmed || b.SubmissionRefusal != "") {
		return nil
	}
	if op.Status == "uncertain" || op.Status == "ready" {
		attempted := op.Externalized && b != nil && (b.Request != nil || b.RequestID != "")
		if !attempted && (op.Status == "ready" || op.TransactionHash == (common.Hash{})) {
			return nil
		}
	}
	c := &pendingChange{Token: plan.Context.TokenAddress, Inputs: op.Inputs, Outputs: make(map[common.Hash]*big.Int)}
	if len(c.Inputs) == 0 {
		for _, in := range plan.Inputs {
			c.Inputs = append(c.Inputs, in.Commitment)
		}
	}
	for _, out := range plan.Outputs {
		if out.Change && out.Commitment != (common.Hash{}) && out.Amount != nil && out.Amount.Sign() > 0 {
			c.Outputs[out.Commitment] = out.Amount
		}
	}
	if len(c.Outputs) == 0 {
		return nil
	}
	return c
}

// Called before archiving spent notes and confirmed journals. A nil entry is
// a delivery marker for an active operation. Drop the marker when that
// journal leaves the active set, so index size does not grow with history.
func (v *WalletState) indexPendingChange() {
	index := v.PendingChanges
	legacyArchive := index == nil && v.Records.Counts["notes"] > uint64(len(v.Notes))
	rewind := v.Revision != 0 && v.Scan.RewindRevision == v.Revision
	if index == nil {
		index = make(map[string]*pendingChange)
	}
	delivered := make(map[common.Hash]bool)
	for id, op := range v.Operations {
		for _, input := range op.Inputs {
			delivered[input] = true
		}
		switch op.Status {
		case "confirmed", "submitted", "uncertain", "ready":
			if op.ReconcileOnly && op.Status != "confirmed" || op.Status == "ready" && !op.Externalized {
				delete(index, id)
				continue
			}
		default:
			delete(index, id)
			continue
		}
		c, indexed := index[id]
		if indexed && (c == nil || c.Confirmed) {
			continue
		}
		// During a reset, cold journals can be staged before their notes.
		// Respect prior delivery even when discovery restarts with no notes.
		if !indexed && rewind && op.Status == "confirmed" {
			index[id] = nil
			continue
		}
		// Re-evaluate active submissions in case the broadcaster refused or
		// acknowledged cancellation of an earlier frozen request.
		c = expectedChange(op)
		if c == nil && op.Status != "confirmed" {
			delete(index, id)
			continue
		}
		if c != nil {
			c.Confirmed = op.Status == "confirmed"
		}
		// An old spent output may already be in cold storage. Never infer
		// pending funds from its absence in a pre-index active set.
		if legacyArchive {
			c = nil
		}
		index[id] = c
	}
	for id, c := range index {
		_, active := v.Operations[id]
		if !active && (c == nil || !c.Confirmed) {
			delete(index, id)
			continue
		}
		if c == nil {
			continue
		}
		for key := range c.Outputs {
			if delivered[key] || v.changeDelivered(key) {
				delete(c.Outputs, key)
			}
		}
		if len(c.Outputs) == 0 {
			index[id] = nil
		}
	}
	v.PendingChanges = index
}

// An offline discovery can identify change before the first spend check.
// Keep it in the projection until a checked note takes its place.
func (v WalletState) changeDelivered(key common.Hash) bool {
	n, found := v.Notes[key]
	return found && (n.Spent || n.ReservedBy != "" || n.CheckedThrough != nil)
}

func (v WalletState) pendingChangeFor(token common.Address) *big.Int {
	if v.PendingChanges == nil {
		// Legacy snapshots and stores without record retention.
		v.indexPendingChange()
	}
	seen := make(map[common.Hash]bool)
	sum := new(big.Int)
operations:
	for id, c := range v.PendingChanges {
		if c == nil || c.Token != token {
			continue
		}
		for _, input := range c.Inputs {
			if n, found := v.Notes[input]; found && !n.Spent && n.ReservedBy != id {
				continue operations
			}
		}
		for key, amount := range c.Outputs {
			if !seen[key] && !v.changeDelivered(key) && amount != nil && amount.Sign() > 0 {
				sum.Add(sum, amount)
				seen[key] = true
			}
		}
	}
	return sum
}
