package transaction

import (
	"context"
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"

	"github.com/invisi-labs/invisi-sdk-go/primitives"
	"github.com/invisi-labs/invisi-sdk-go/protocol"
	"github.com/invisi-labs/invisi-sdk-go/rpc/contracts"
)

func (o *RegistrationOperation) Preview() RegistrationPreview {
	o.mu.Lock()
	defer o.mu.Unlock()
	preview := RegistrationPreview{RegistryAddress: o.registry.deployment.Address, OwnerAddress: o.wallet.ownerAddress, Update: o.options.Update, Nonce: o.registration.Nonce, Deadline: o.registration.Deadline, Status: o.status, ReceivingKeys: primitives.ReceivingKeys{ViewingPublicKey: append([]byte(nil), o.registration.Keys.ViewingPublicKey...), ClueKey: append([]byte(nil), o.registration.Keys.ClueKey[:]...)}}
	if o.receiptBlock != nil {
		block := *o.receiptBlock
		preview.ReceiptBlock = &block
	}
	return preview
}

func (o *RegistrationOperation) ExportTransaction(ctx context.Context) (TransactionCall, error) {
	if err := ctx.Err(); err != nil {
		return TransactionCall{}, err
	}
	o.lifecycle.mu.Lock()
	defer o.lifecycle.mu.Unlock()
	if o.lifecycle.busy || o.lifecycle.generation != o.generation {
		return TransactionCall{}, errors.New("registration handle is busy or stale")
	}

	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.data) == 0 || o.status != "ready" {
		return TransactionCall{}, errors.New("authorized registration required")
	}
	if _, err := o.currentContext(ctx); err != nil {
		return TransactionCall{}, err
	}
	return TransactionCall{To: o.registry.deployment.Address, Data: append([]byte(nil), o.data...), Value: new(big.Int)}, nil
}

// currentContext rejects a stale signature before signing or exporting it.
func (o *RegistrationOperation) currentContext(ctx context.Context) (protocol.RegistryContext, error) {
	current := o.context
	head, err := o.registry.registrationHead(ctx, true)
	if err != nil {
		return current, err
	}
	if head.Time > o.registration.Deadline {
		return current, errors.New("registration expired")
	}
	caller, err := contracts.NewInvisiAddressRegistryCaller(o.registry.deployment.Address, o.registry.provider)
	if err != nil {
		return current, err
	}
	nonce, err := caller.NonceOf(&bind.CallOpts{Context: ctx, BlockNumber: head.Number}, o.registration.OwnerAddress)
	if err != nil {
		return current, err
	}
	if nonce != o.registration.Nonce {
		return current, errors.New("registry nonce changed; prepare again")
	}
	if err := o.registry.checkCanonical(ctx, head); err != nil {
		return current, err
	}
	current.Now = new(big.Int).SetUint64(head.Time)
	return current, nil
}
