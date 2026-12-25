package session

import (
	"context"
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	protocolrpc "github.com/invisi-labs/invisi-sdk-go/rpc"
)

// SpendNetworkFee is the transaction-wide gas cost in native base units.
// For an aggregate it must not be charged separately to each token or operation.
type SpendNetworkFee struct {
	Payer    common.Address
	SelfPaid bool
	Amount   *big.Int
}

// GetSpendNetworkFee is an optional, read-only detail lookup. A token fee
// alone cannot establish who paid for gas. Refuse missing or stale evidence.
func (s *WalletSession) GetSpendNetworkFee(ctx context.Context, hash common.Hash, block protocolrpc.CanonicalBlock) (SpendNetworkFee, error) {
	var out SpendNetworkFee
	reader, ok := s.options.Provider.(interface {
		TransactionByHash(context.Context, common.Hash) (*types.Transaction, bool, error)
	})
	if !ok {
		return out, errors.New("transaction lookup unavailable")
	}
	tx, pending, err := reader.TransactionByHash(ctx, hash)
	if err != nil {
		return out, err
	}
	chain := new(big.Int).SetUint64(s.scope.ChainID)
	if tx == nil || pending || tx.Hash() != hash || tx.ChainId().Cmp(chain) != 0 {
		return out, errors.New("unconfirmed or mismatched fee transaction")
	}
	payer, err := types.Sender(types.LatestSignerForChainID(chain), tx)
	if err != nil {
		return out, err
	}
	receipt, err := s.options.Provider.TransactionReceipt(ctx, hash)
	if err != nil {
		return out, err
	}
	if receipt == nil || receipt.TxHash != hash || receipt.Status != types.ReceiptStatusSuccessful || receipt.BlockHash != block.Hash || receipt.BlockNumber == nil || !receipt.BlockNumber.IsUint64() || receipt.BlockNumber.Uint64() != block.Number || receipt.EffectiveGasPrice == nil || receipt.EffectiveGasPrice.Sign() < 0 || receipt.GasUsed == 0 || receipt.GasUsed > tx.Gas() {
		return out, errors.New("missing or inconsistent gas receipt")
	}
	if err = s.canonical(ctx, block); err != nil {
		return out, err
	}
	return SpendNetworkFee{Payer: payer, SelfPaid: payer == s.scope.OwnerAddress, Amount: new(big.Int).Mul(new(big.Int).SetUint64(receipt.GasUsed), receipt.EffectiveGasPrice)}, nil
}
