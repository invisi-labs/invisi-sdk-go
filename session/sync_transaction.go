package session

import (
	"context"
	"errors"
	"math/big"

	"github.com/invisi-labs/invisi-sdk-go/protocol"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/invisi-labs/invisi-sdk-go/credit"
	"github.com/invisi-labs/invisi-sdk-go/primitives"
	"github.com/invisi-labs/invisi-sdk-go/protocol/receipts"
	protocolrpc "github.com/invisi-labs/invisi-sdk-go/rpc"
	"github.com/invisi-labs/invisi-sdk-go/rpc/contracts"
	creditsession "github.com/invisi-labs/invisi-sdk-go/session/credit"
	"github.com/invisi-labs/invisi-sdk-go/wallet"
)

type authenticatedCreditDraw struct {
	*contracts.InvisiCoreCreditStateTransition
	Timestamp uint64
}

func (s *WalletSession) readTransaction(ctx context.Context, hash common.Hash, anchor protocolrpc.CanonicalBlock, resolver ...walletResolver) ([]StoredNote, []creditsession.StoredState, []*authenticatedCreditDraw, error) {
	tx, err := s.loadPublicTransaction(ctx, hash, anchor)
	if err != nil {
		return nil, nil, nil, err
	}
	return s.readPublicTransaction(ctx, tx, anchor, nil, resolver...)
}

func (s *WalletSession) loadPublicTransaction(ctx context.Context, hash common.Hash, anchor protocolrpc.CanonicalBlock) (PublicTransaction, error) {
	receipt, e := s.options.Provider.TransactionReceipt(ctx, hash)
	if e != nil {
		return PublicTransaction{}, e
	}
	if receipt == nil || receipt.Status != types.ReceiptStatusSuccessful || receipt.TxHash != hash || receipt.BlockNumber == nil || !receipt.BlockNumber.IsUint64() || receipt.BlockNumber.Uint64() > anchor.Number {
		return PublicTransaction{}, errors.New("invalid candidate receipt")
	}
	header, e := s.options.Provider.HeaderByNumber(ctx, receipt.BlockNumber)
	if e != nil {
		return PublicTransaction{}, e
	}
	if header == nil || header.Number == nil || header.Number.Cmp(receipt.BlockNumber) != 0 || header.Hash() != receipt.BlockHash {
		return PublicTransaction{}, errors.New("candidate receipt is not canonical")
	}
	logs := []types.Log{}
	for _, l := range receipt.Logs {
		if l == nil {
			return PublicTransaction{}, errors.New("nil receipt log")
		}
		if l.Address != s.scope.ProtocolAddress {
			continue
		}
		if l.Removed || l.TxHash != hash || l.BlockHash != receipt.BlockHash || l.BlockNumber != receipt.BlockNumber.Uint64() {
			return PublicTransaction{}, errors.New("invalid receipt log binding")
		}
		logs = append(logs, *l)
	}
	decoder, e := receipts.NewDecoder(protocol.TransactionContext{ChainID: new(big.Int).SetUint64(s.scope.ChainID), ProtocolAddress: s.scope.ProtocolAddress})
	if e != nil {
		return PublicTransaction{}, e
	}
	batch, e := decoder.Decode(receipts.Block{Number: receipt.BlockNumber.Uint64(), Hash: receipt.BlockHash, ParentHash: header.ParentHash, Timestamp: header.Time}, logs)
	if e != nil {
		return PublicTransaction{}, e
	}
	return PublicTransaction{Receipt: receipt, Header: header, Batch: batch}, nil
}

func (tx PublicTransaction) block() protocolrpc.CanonicalBlock {
	if h := tx.Header; h != nil {
		return protocolrpc.CanonicalBlock{Number: h.Number.Uint64(), Hash: h.Hash(), ParentHash: h.ParentHash, Timestamp: h.Time}
	}
	b := tx.Batch.Block
	return protocolrpc.CanonicalBlock{Number: b.Number, Hash: b.Hash, ParentHash: b.ParentHash, Timestamp: b.Timestamp}
}

func (tx PublicTransaction) logs() []types.Log {
	if tx.Receipt == nil {
		return tx.Batch.Logs
	}
	logs := make([]types.Log, 0, len(tx.Receipt.Logs))
	for _, l := range tx.Receipt.Logs {
		if l != nil {
			logs = append(logs, *l)
		}
	}
	return logs
}

// The retained roots may all postdate a historical page. Bind the delivery
// to its original source, but verify its path at the current chain observation.
// The caller advances discovery only through the separately checked page end.
func (s *WalletSession) compactMembership(ctx context.Context, input protocolrpc.MembershipInput, covered protocolrpc.CanonicalBlock, head *protocolrpc.CanonicalBlock) error {
	if head == nil {
		return ErrOnlineMembershipRequired
	}
	paths, err := s.rpc.GetEventMemberships(ctx, s.protocol.Context(), []protocolrpc.MembershipInput{input}, *head, covered.Number)
	if err != nil {
		return err
	}
	s.publicHistory.preparationCapture.record(paths[0])
	return nil
}

func (s *WalletSession) readPublicTransaction(ctx context.Context, tx PublicTransaction, anchor protocolrpc.CanonicalBlock, head *protocolrpc.CanonicalBlock, resolver ...walletResolver) ([]StoredNote, []creditsession.StoredState, []*authenticatedCreditDraw, error) {
	return s.readPageTransaction(ctx, tx, anchor, head, nil, resolver...)
}

func (s *WalletSession) readPageTransaction(ctx context.Context, tx PublicTransaction, anchor protocolrpc.CanonicalBlock, head *protocolrpc.CanonicalBlock, proofs *compactPageProofs, resolver ...walletResolver) ([]StoredNote, []creditsession.StoredState, []*authenticatedCreditDraw, error) {
	batch, block, logs := tx.Batch, tx.block(), tx.logs()
	var hash common.Hash
	if tx.Receipt != nil {
		hash = tx.Receipt.TxHash
	} else if len(logs) > 0 {
		hash = logs[0].TxHash
	}
	if hash == (common.Hash{}) || block.Number > anchor.Number {
		return nil, nil, nil, errors.New("invalid public transaction identity")
	}
	// Compact candidates reach this check only after successful local
	// decryption. Bind their source block, then verify the actual tree path.
	sourceChecked := false
	verify := func(input protocolrpc.MembershipInput) error {
		if tx.PositionValidated {
			return nil
		}
		if tx.Receipt == nil && proofs != nil {
			return proofs.add(block, hash, input)
		}
		if tx.Receipt == nil && !sourceChecked {
			if err := s.verifyCompactSource(ctx, block); err != nil {
				return err
			}
			sourceChecked = true
		}
		if tx.Receipt == nil {
			return s.compactMembership(ctx, input, anchor, head)
		}
		_, err := s.rpc.GetMembership(ctx, s.protocol.Context(), input, anchor)
		return err
	}
	var e error
	notes := []StoredNote{}
	credits := []creditsession.StoredState{}
	draws := []*authenticatedCreditDraw{}
	filter, e := contracts.NewInvisiCoreFilterer(s.scope.ProtocolAddress, nil)
	if e != nil {
		return nil, nil, nil, e
	}
	for _, l := range logs {
		if l.Address != s.scope.ProtocolAddress {
			continue
		}
		if draw, e := filter.ParseCreditStateTransition(l); e == nil {
			draws = append(draws, &authenticatedCreditDraw{draw, block.Timestamp})
		}
	}
	for _, output := range batch.Outputs {
		// Omitted Funds delivery keeps its tree position but has no envelope to decrypt.
		if len(output.Ciphertext) == 0 && len(output.Clue) == 0 {
			continue
		}
		context := primitives.NoteDecryptionContext{NoteEncryptionContext: primitives.NoteEncryptionContext{ProtocolContext: s.coreContext(), OutputCommitment: primitives.BigIntToElement(output.Commitment.Big())}, TokenAddress: primitives.BigIntToElement(output.Token.Big()), OwnerAddress: primitives.BigIntToElement(s.wallet.OwnerAddress().Big()), Clue: append([]byte(nil), output.Clue...)}
		note, e := resolveNote(resolver, output.Ciphertext, context)
		if e != nil && !errors.Is(e, wallet.ErrNotRecipient) {
			return nil, nil, nil, e
		}
		if e == nil {
			if e = verify(protocolrpc.MembershipInput{TreeID: output.TreeID, LeafIndex: output.LeafIndex, Commitment: output.Commitment}); e != nil {
				return nil, nil, nil, e
			}
			nf, e := s.wallet.ExportNullifier().ForNote(note)
			if e != nil {
				return nil, nil, nil, e
			}
			notes = append(notes, StoredNote{Note: note, Commitment: output.Commitment, Nullifier: nf, TreeID: output.TreeID, LeafIndex: output.LeafIndex, TransactionHash: hash, Block: &block})
			continue
		}
	}
	for _, output := range batch.CreditStates {
		context := credit.DeliveryContext{ProtocolContext: s.coreContext(), TokenAddress: primitives.BigIntToElement(output.Token.Big()), Commitment: primitives.BigIntToElement(output.Commitment.Big()), RecipientIdentity: primitives.BigIntToElement(s.wallet.OwnerAddress().Big())}
		for _, envelope := range output.Deliveries {
			for _, role := range []credit.Role{credit.Owner, credit.Spender} {
				context.Clue = append([]byte(nil), envelope.Clue...)
				state, e := resolveCredit(resolver, envelope.Ciphertext, context, role)
				if e != nil {
					if errors.Is(e, wallet.ErrNotRecipient) {
						continue
					}
					return nil, nil, nil, e
				}
				if e = verify(protocolrpc.MembershipInput{TreeID: output.TreeID, LeafIndex: output.LeafIndex, Commitment: output.Commitment}); e != nil {
					return nil, nil, nil, e
				}
				nf, e := state.State.Nullifier()
				if e != nil {
					return nil, nil, nil, e
				}
				credits = append(credits, creditsession.StoredState{SourceBlock: &block, GrantStatus: 1, GrantStatusBlock: &protocolrpc.CanonicalBlock{Number: output.Block.Number, Hash: output.Block.Hash, ParentHash: output.Block.ParentHash, Timestamp: output.Block.Timestamp}, Delivery: state, Commitment: output.Commitment, Nullifier: common.Hash(nf.Bytes()), TreeID: output.TreeID, LeafIndex: uint16(output.LeafIndex), Role: role})
			}
		}
	}

	return notes, credits, draws, nil
}
