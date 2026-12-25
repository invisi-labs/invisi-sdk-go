package session

import (
	"context"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/invisi-labs/invisi-sdk-go/internal/transaction"
	"github.com/invisi-labs/invisi-sdk-go/primitives"
	"github.com/invisi-labs/invisi-sdk-go/protocol"
	protocolrpc "github.com/invisi-labs/invisi-sdk-go/rpc"
	"github.com/invisi-labs/invisi-sdk-go/sdk"
)

// FeePreview contains an unsigned broadcaster intent and a local gas estimate.
// It is not a signed quote or an operation. ProofCapacity is zero for Shield.
type FeePreview struct {
	Gas           protocol.GasEstimate
	Intent        []byte
	Deadline      uint64
	ProofCapacity int
}

// PreviewTransferFee estimates a transfer or withdrawal without reserving any
// notes, authorizing funding, proving, or submitting a transaction.
func (s *WalletSession) PreviewTransferFee(ctx context.Context, p sdk.TransferPreparation) (FeePreview, error) {
	return s.previewFee(ctx, p.TokenAddress, func(r *transaction.Runtime) (*transaction.Execution, error) { return r.PrepareTransfer(ctx, p) })
}

// PreviewShieldFee estimates a Shield with the same read-only guarantees.
func (s *WalletSession) PreviewShieldFee(ctx context.Context, p sdk.ShieldPreparation) (FeePreview, error) {
	return s.previewFee(ctx, p.TokenAddress, func(r *transaction.Runtime) (*transaction.Execution, error) { return r.PrepareShield(ctx, p) })
}

func (s *WalletSession) previewFee(ctx context.Context, token common.Address, prepare func(*transaction.Runtime) (*transaction.Execution, error)) (FeePreview, error) {
	state, err := s.fencedSnapshot(ctx)
	if err != nil {
		return FeePreview{}, err
	}
	if state.Invalidated || len(state.Scan.PendingBranch) > 0 {
		return FeePreview{}, errors.New("wallet requires canonical resync")
	}

	// Construct an isolated runtime with no signing, sending or persistence
	// hooks. Even a changed checkpoint cannot invalidate the backing store.
	r := &transaction.Runtime{
		Wallet: s.wallet, Protocol: s.protocol, Scope: s.scope, RPC: s.rpc,
		Options: transaction.RuntimeOptions{InvisiOptions: transaction.InvisiOptions{Provider: s.options.Provider, ProtocolRPC: s.rpc}},
		InventoryReader: func(ctx context.Context) (transaction.Inventory, error) {
			return transaction.Inventory{Notes: state.Notes, ObservedThrough: state.ObservedThrough, CheckedThrough: state.CheckedThrough}, ctx.Err()
		},
		FeePreview: &transaction.FeePreviewReads{},
	}
	if h := s.publicHistory; h != nil && h.options.Mode == CompactHistory {
		p, _ := h.options.Provider.(*protocolrpc.TrustedProvider)
		if p.TrustsCompactEvents(h.options.ProtocolRPC) {
			block, e := p.PreviewFeeFrame(ctx, s.protocol.Deployment(), token, state.ObservedThrough, state.CheckedThrough)
			if e != nil {
				return FeePreview{}, e
			}
			r.Options.Provider = p
			r.RPC = h.options.ProtocolRPC
			r.Options.ProtocolRPC = r.RPC
			r.FeePreview.Anchor = &block
			r.FeePreview.Memberships = func(ctx context.Context, inputs []transaction.NoteRecord, at protocolrpc.CanonicalBlock) ([]protocolrpc.Membership, error) {
				return s.previewMemberships(ctx, p, state, inputs, at)
			}
		}
	}
	exec, err := prepare(r)
	if err != nil {
		return FeePreview{}, err
	}
	gas, err := transaction.EstimatePlanGasChecked(exec.Plan)
	if err != nil {
		return FeePreview{}, err
	}
	intent, err := exec.BroadcasterIntent()
	if err != nil {
		return FeePreview{}, err
	}
	current, err := s.metadataSnapshot(ctx)
	if err != nil {
		return FeePreview{}, err
	}
	if current.Invalidated || current.Revision != state.Revision || current.Scan.Generation != state.Scan.Generation {
		return FeePreview{}, errors.New("wallet changed during fee preview")
	}
	if s.publicHistory != nil {
		public, err := s.publicHistory.Snapshot(ctx)
		if err != nil {
			return FeePreview{}, err
		}
		if !s.publicHistory.acceptsScan(state.Scan, public) {
			return FeePreview{}, errors.New("public history changed during fee preview")
		}
	}
	if err = ctx.Err(); err != nil {
		return FeePreview{}, err
	}
	return FeePreview{Gas: gas, Intent: intent, Deadline: exec.Plan.Deadline, ProofCapacity: exec.Plan.Capacity}, nil
}

func (s *WalletSession) previewMemberships(ctx context.Context, p *protocolrpc.TrustedProvider, state WalletState, inputs []transaction.NoteRecord, block protocolrpc.CanonicalBlock) ([]protocolrpc.Membership, error) {
	if len(inputs) == 0 {
		return nil, ctx.Err()
	}
	if len(inputs) > protocolrpc.MaxMembershipBatch {
		return nil, errors.New("too many preview inputs")
	}
	local := canProject(state, PublicPage{}, block)
	snap := matchingSnapshot(state)
	if snap != nil && !snap.Match(s.scope, s.protocol.Deployment()) {
		return nil, errors.New("preview preparation deployment mismatch")
	}
	ids := make([]common.Hash, len(inputs))
	seen := map[common.Hash]bool{}
	roots := map[uint64]common.Hash{}
	requests := make([]protocolrpc.MembershipInput, len(inputs))
	retained := make([]protocolrpc.Membership, len(inputs))
	all := true
	for i, n := range inputs {
		if n.ReservedBy != "" || n.Spent || n.TreeID == 0 || n.TreeID >= 1<<53 || n.LeafIndex >= 1<<primitives.TreeDepth ||
			seen[n.Nullifier] || state.Notes[n.Commitment].Commitment != n.Commitment || n.Block != nil && n.Block.Number > block.Number {
			return nil, errors.New("unavailable or duplicate preview input")
		}
		ids[i] = n.Nullifier
		seen[n.Nullifier] = true
		req := protocolrpc.MembershipInput{TreeID: n.TreeID, LeafIndex: n.LeafIndex, Commitment: n.Commitment}
		requests[i] = req
		m, ok := s.publicHistory.preparationCapture.get(n.Commitment)
		if !ok && snap != nil {
			m, ok = snap.Memberships[n.Commitment]
		}
		// A refreshed preview path supersedes expired captured roots. A newer
		// sync capture supersedes that estimate on the next block.
		if fresh, found := s.previewPaths.get(n.Commitment); found && (!ok || fresh.Block.Number >= m.Block.Number) {
			m, ok = fresh, true
		}
		prior, pinned := roots[n.TreeID]
		if !ok || m.TreeID != n.TreeID || m.LeafIndex != n.LeafIndex || pinned && prior != m.Root {
			all = false
			continue
		}
		local = local && m.Block == block && n.CheckedThrough != nil && *n.CheckedThrough == block
		// Recompute the full path even for an audited, same-block input.
		cache := transaction.PreparationSnapshot{Memberships: map[common.Hash]protocolrpc.Membership{n.Commitment: m}}
		verified, err := cache.Membership(req, m.Block)
		if err != nil {
			return nil, err
		}
		verified.Block = block
		retained[i] = verified
		roots[n.TreeID] = m.Root
	}
	if all && local {
		return retained, ctx.Err()
	}
	if !all {
		roots = nil
	}
	known, err := p.PreviewNoteFacts(ctx, block, roots, ids)
	if err != nil {
		return nil, err
	}
	if all && known {
		return retained, nil
	}
	proofs, err := s.publicHistory.options.ProtocolRPC.GetEventMemberships(ctx, s.protocol.Context(), requests, block, s.protocol.Deployment().Protocol.FromBlock)
	if err != nil {
		return nil, err
	}
	// Only paths cross previews, never root/spent decisions or execution data.
	for _, m := range proofs {
		if s.previewPaths != nil {
			s.previewPaths.record(m)
		}
	}
	return proofs, nil
}
