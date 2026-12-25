package session

import (
	"context"
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/invisi-labs/invisi-sdk-go/internal/transaction"
	"github.com/invisi-labs/invisi-sdk-go/protocol"
	protocolrpc "github.com/invisi-labs/invisi-sdk-go/rpc"
)

func (s *WalletSession) trustedCompactProvider() *protocolrpc.TrustedProvider {
	provider := s.options.Provider
	if capture, ok := provider.(*transaction.SnapshotRecorder); ok {
		provider = capture.Provider
	}
	p, _ := provider.(*protocolrpc.TrustedProvider)
	if s.publicHistory == nil || s.publicHistory.options.Mode != CompactHistory ||
		!p.TrustsCompactEvents(s.rpc) || !p.TrustsCompactEvents(s.publicHistory.options.ProtocolRPC) {
		return nil
	}
	return p
}

// A full refresh records the same contract calls as individual ABI reads
// so the snapshot can still be used for offline preparation.
func (s *WalletSession) captureCompactSpent(ids []common.Hash, flags []bool) error {
	r, ok := s.options.Provider.(*transaction.SnapshotRecorder)
	if !ok {
		return nil
	}
	abi, err := protocol.ProtocolABI()
	if err != nil {
		return err
	}
	for i, nf := range ids {
		data, err := abi.Pack("isNullifierSpent", nf)
		if err != nil {
			return err
		}
		value, err := abi.Methods["isNullifierSpent"].Outputs.Pack(flags[i])
		if err != nil {
			return err
		}
		r.RecordCall(ethereum.CallMsg{To: &s.scope.ProtocolAddress, Data: data}, value)
	}
	return nil
}

// Only the uncommitted private page may contain these candidates. Verify every
// source and proof before advancing coverage or publishing any wallet changes.
type compactPageProofs struct {
	blocks map[uint64]protocolrpc.CanonicalBlock
	seen   map[common.Hash]compactSource
	inputs []protocolrpc.MembershipInput
}

type compactSource struct {
	tx    common.Hash
	block uint64
	tree  uint64
	index uint32
}

func (s *WalletSession) pageProofs() *compactPageProofs {
	if s.trustedCompactProvider() == nil {
		return nil
	}
	return &compactPageProofs{
		blocks: map[uint64]protocolrpc.CanonicalBlock{},
		seen:   map[common.Hash]compactSource{},
	}
}

func (p *compactPageProofs) add(block protocolrpc.CanonicalBlock, tx common.Hash, input protocolrpc.MembershipInput) error {
	if old, ok := p.blocks[block.Number]; ok && old != block {
		return errors.New("conflicting compact delivery source")
	}
	p.blocks[block.Number] = block
	source := compactSource{tx, block.Number, input.TreeID, input.LeafIndex}
	if prior, ok := p.seen[input.Commitment]; ok {
		if prior != source {
			return errors.New("conflicting compact delivery position")
		}
		// The same output can be decrypted by more than one credit role.
		return nil
	}
	p.seen[input.Commitment] = source
	p.inputs = append(p.inputs, input)
	return nil
}

func (p *compactPageProofs) verify(ctx context.Context, s *WalletSession, covered protocolrpc.CanonicalBlock, head *protocolrpc.CanonicalBlock) error {
	if p == nil || len(p.inputs) == 0 {
		return nil
	}
	if head == nil {
		return ErrOnlineMembershipRequired
	}
	numbers := make([]*big.Int, 0, len(p.blocks))
	for n := range p.blocks {
		numbers = append(numbers, new(big.Int).SetUint64(n))
	}
	if len(numbers) == 1 {
		if err := s.verifyCompactSource(ctx, p.blocks[numbers[0].Uint64()]); err != nil {
			return err
		}
	} else {
		headers, err := readCanonicalHeaders(ctx, s.options.Provider, numbers)
		if err != nil {
			return err
		}
		if len(headers) != len(numbers) {
			return errors.New("incomplete compact delivery sources")
		}
		for i, header := range headers {
			b := p.blocks[numbers[i].Uint64()]
			if header == nil || header.Number == nil || header.Number.Cmp(numbers[i]) != 0 ||
				header.Hash() != b.Hash || header.ParentHash != b.ParentHash || header.Time != b.Timestamp {
				return errors.New("compact delivery source block mismatch")
			}
		}
	}
	verified := make([]protocolrpc.Membership, 0, len(p.inputs))
	for start := 0; start < len(p.inputs); start += protocolrpc.MaxMembershipBatch {
		end := min(start+protocolrpc.MaxMembershipBatch, len(p.inputs))
		paths, err := s.rpc.GetEventMemberships(ctx, s.protocol.Context(), p.inputs[start:end], *head, covered.Number)
		if err != nil {
			return err
		}
		verified = append(verified, paths...)
	}
	for _, path := range verified {
		s.publicHistory.preparationCapture.record(path)
	}
	return nil
}
