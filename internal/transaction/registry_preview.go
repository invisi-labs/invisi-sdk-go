package transaction

import (
	"bytes"
	"context"
	"errors"
	"math/big"
	"reflect"

	"github.com/invisi-labs/invisi-sdk-go/protocol"
	protocolrpc "github.com/invisi-labs/invisi-sdk-go/rpc"
)

// PreviewDirect prepares an unsigned first registration for gas simulation only.
// A pinned TrustedProvider needs just a header and the nonce at that height.
// Other providers retain the independent deployment and canonical block checks.
// Before signing, use RestoreAndExport with an independent registry.
func (r *AddressRegistry) PreviewDirect(ctx context.Context, wallet *Wallet) (preview *RegistrationOperation, call TransactionCall, failure error) {
	defer func() { failure = WrapPreparation("previewDirect", failure) }()
	trusted, fast := r.provider.(*protocolrpc.TrustedProvider)
	if fast && !reflect.DeepEqual(trusted.PinnedDeployment(), r.pins) {
		return nil, TransactionCall{}, errors.New("registration preview deployment mismatch")
	}
	op, err := r.prepareRegistration(ctx, RegistrationPreparation{Wallet: wallet}, fast)
	if err != nil {
		return nil, TransactionCall{}, err
	}
	estimate, err := protocol.BuildRegistrationCalldata(op.context, op.registration, nil, protocol.RegistrationOptions{})
	if err != nil {
		return nil, TransactionCall{}, err
	}
	if err = ctx.Err(); err != nil {
		return nil, TransactionCall{}, err
	}
	op.status = "preview"
	op.direct = true
	op.data = bytes.Clone(estimate.Data)
	return op, TransactionCall{To: estimate.To, Data: estimate.Data, Value: new(big.Int)}, nil
}

// RestoreAndExport consumes a successful direct preview exactly once. It checks
// the frozen intent against an independent chain before handing unsigned data
// to the caller. After external submission, track the hash on the returned handle.
func (o *RegistrationOperation) RestoreAndExport(ctx context.Context, independent *AddressRegistry) (*RegistrationOperation, TransactionCall, error) {
	if independent == nil || !reflect.DeepEqual(independent.pins, o.registry.pins) {
		return nil, TransactionCall{}, errors.New("registration deployment mismatch")
	}
	if _, trusted := independent.provider.(interface {
		PinnedDeployment() protocolrpc.ProtocolDeployment
	}); trusted {
		return nil, TransactionCall{}, errors.New("independent registration provider required")
	}
	exported, err := o.stage(ctx, func(next *RegistrationOperation) error {
		if next.status != "preview" || !next.direct || next.options.Update || next.registration.Nonce != 0 {
			return errors.New("direct registration preview required")
		}
		next.registry = independent
		current, err := next.currentContext(ctx)
		if err != nil {
			return err
		}
		verified, err := protocol.BuildRegistrationCalldata(current, next.registration, nil, protocol.RegistrationOptions{})
		if err != nil {
			return err
		}
		if !bytes.Equal(verified.Data, next.data) || verified.To != independent.deployment.Address || verified.Value.Sign() != 0 {
			return errors.New("registration preview changed")
		}
		next.status = "exported"
		return nil
	})
	if err != nil {
		return nil, TransactionCall{}, err
	}
	return exported, TransactionCall{To: independent.deployment.Address, Data: bytes.Clone(exported.data), Value: new(big.Int)}, nil
}
