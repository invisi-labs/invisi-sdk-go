package transaction

import (
	"context"
	"errors"
	"math/big"
	"sync"

	"github.com/consensys/gnark-crypto/ecc/bn254/fr"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/signer/core/apitypes"

	"github.com/invisi-labs/invisi-sdk-go/primitives"
	"github.com/invisi-labs/invisi-sdk-go/protocol"
	protocolrpc "github.com/invisi-labs/invisi-sdk-go/rpc"
	"github.com/invisi-labs/invisi-sdk-go/rpc/contracts"
)

type AddressRegistry struct {
	context         protocol.RegistryContext
	deployment      protocolrpc.ContractDeployment
	provider        Provider
	protocolAddress common.Address
	pins            protocolrpc.ProtocolDeployment
}

func NewAddressRegistry(pool *Protocol, provider Provider) (*AddressRegistry, error) {
	if pool == nil || provider == nil || pool.Deployment().Registry == nil {
		return nil, errors.New("registry deployment and Chain RPC provider required")
	}
	d := pool.Deployment()
	chain, _ := d.ChainNumber()
	return &AddressRegistry{context: protocol.RegistryContext{ChainID: chain, RegistryAddress: d.Registry.Address}, deployment: *d.Registry, provider: provider, protocolAddress: d.Protocol.Address, pins: d}, nil
}

func (r *AddressRegistry) ValidateDeployment(ctx context.Context) error {
	return r.validateDeploymentAt(ctx, nil)
}

func (r *AddressRegistry) validateDeploymentAt(ctx context.Context, block *big.Int) error {
	chain, e := r.provider.ChainID(ctx)
	if e != nil {
		return e
	}
	if chain == nil || chain.Cmp(r.context.ChainID) != 0 {
		return errors.New("registry chain mismatch")
	}
	code, e := r.provider.CodeAt(ctx, r.deployment.Address, block)
	if e != nil {
		return e
	}
	if len(code) == 0 || HashCode(code) != r.deployment.RuntimeCodeHash {
		return errors.New("registry runtime code mismatch")
	}
	caller, e := contracts.NewInvisiCoreCaller(r.protocolAddress, r.provider)
	if e != nil {
		return e
	}
	selected, e := caller.AddressRegistry(&bind.CallOpts{Context: ctx, BlockNumber: block})
	if e != nil {
		return e
	}
	if selected != r.deployment.Address {
		return errors.New("registry differs from immutable protocol binding")
	}
	return nil
}

// registrationHead fixes all reads for this check to one height.
func (r *AddressRegistry) registrationHead(ctx context.Context, independent bool) (*types.Header, error) {
	head, err := r.provider.HeaderByNumber(ctx, nil)
	if err != nil {
		return nil, err
	}
	if head == nil || head.Number == nil || !head.Number.IsUint64() {
		return nil, errors.New("latest block unavailable")
	}
	head = types.CopyHeader(head)
	if head.Number.Uint64() < r.deployment.FromBlock || head.Number.Uint64() < r.pins.Protocol.FromBlock {
		return nil, errors.New("registry before deployment")
	}
	if independent {
		if err := r.validateDeploymentAt(ctx, head.Number); err != nil {
			return nil, err
		}
	}
	return head, nil
}

func (r *AddressRegistry) checkCanonical(ctx context.Context, head *types.Header) error {
	canonical, err := r.provider.HeaderByNumber(ctx, head.Number)
	if err != nil {
		return err
	}
	if canonical == nil || canonical.Number == nil || canonical.Number.Cmp(head.Number) != 0 || canonical.Hash() != head.Hash() {
		return errors.New("registration read block is not canonical")
	}
	return ctx.Err()
}

func (r *AddressRegistry) Resolve(ctx context.Context, address string) (string, error) {
	recipient, e := primitives.ResolveAddress(address, func(identity fr.Element) (*primitives.ReceivingKeys, error) {
		if e := r.ValidateDeployment(ctx); e != nil {
			return nil, e
		}
		caller, e := contracts.NewInvisiAddressRegistryCaller(r.deployment.Address, r.provider)
		if e != nil {
			return nil, e
		}
		return protocolrpc.CreateRegistryReceivingKeyLookup(caller, &bind.CallOpts{Context: ctx})(identity)
	})
	if e != nil {
		return "", e
	}
	return primitives.EncodeLongAddress(recipient)
}

type RegistrationPreparation struct {
	Wallet   *Wallet
	Update   bool
	Deadline uint64
}

type RegistrationPreview struct {
	RegistryAddress, OwnerAddress common.Address
	Update                        bool
	Nonce, Deadline               uint64
	Status                        string
	ReceivingKeys                 primitives.ReceivingKeys
	ReceiptBlock                  *protocolrpc.CanonicalBlock
}

type RegistrationOperation struct {
	lifecycle       *TransactionLifecycle
	generation      uint64
	mu              sync.Mutex
	registry        *AddressRegistry
	wallet          *Wallet
	options         RegistrationPreparation
	registration    protocol.AddressRegistration
	context         protocol.RegistryContext
	status          string
	data            []byte
	transactionHash common.Hash
	direct          bool
	receiptBlock    *protocolrpc.CanonicalBlock
}

func (r *AddressRegistry) PrepareRegistration(ctx context.Context, options RegistrationPreparation) (operation *RegistrationOperation, failure error) {
	defer func() { failure = WrapPreparation("prepareRegistration", failure) }()
	return r.prepareRegistration(ctx, options, false)
}

func (r *AddressRegistry) prepareRegistration(ctx context.Context, options RegistrationPreparation, trustedPreview bool) (*RegistrationOperation, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if options.Wallet == nil {
		return nil, errors.New("wallet required")
	}
	if options.Wallet.receivingKeys == nil || len(options.Wallet.receivingKeys.ViewingPublicKey) != 33 || len(options.Wallet.receivingKeys.ClueKey) != 32 {
		return nil, errors.New("complete receiving keys required")
	}
	head, e := r.registrationHead(ctx, !trustedPreview)
	if e != nil {
		return nil, e
	}
	deadline := options.Deadline
	if deadline == 0 {
		if head.Time > ^uint64(0)-300 {
			return nil, errors.New("registration deadline exceeds uint64")
		}
		deadline = head.Time + 300
	}
	if deadline < head.Time {
		return nil, errors.New("registration deadline has expired")
	}
	caller, e := contracts.NewInvisiAddressRegistryCaller(r.deployment.Address, r.provider)
	if e != nil {
		return nil, e
	}
	identityField := primitives.BigIntToElement(options.Wallet.ownerAddress.Big())
	identity := identityField.Bytes()
	opts := &bind.CallOpts{Context: ctx, BlockNumber: head.Number}
	if !trustedPreview {
		registered, e := caller.IsRegistered(opts, identity)
		if e != nil {
			return nil, e
		}
		if registered != options.Update {
			if options.Update {
				return nil, errors.New("wallet is not registered")
			}
			return nil, errors.New("wallet is already registered; prepare an update")
		}
	}
	nonce, e := caller.NonceOf(opts, identity)
	if e != nil {
		return nil, e
	}
	if !options.Update && nonce != 0 {
		return nil, errors.New("wallet is already registered; prepare an update")
	}
	if options.Update && nonce == 0 {
		return nil, errors.New("wallet is not registered")
	}
	var clue [32]byte
	copy(clue[:], options.Wallet.receivingKeys.ClueKey)
	registration := protocol.AddressRegistration{OwnerAddress: identity, Keys: contracts.IAddressRegistryReceivingKeys{ViewingPublicKey: append([]byte(nil), options.Wallet.receivingKeys.ViewingPublicKey...), ClueKey: clue}, Nonce: nonce, Deadline: deadline}
	context := r.context
	context.Now = new(big.Int).SetUint64(head.Time)
	if _, e = protocol.RegistrationTypedData(context, registration, protocol.RegistrationOptions{Update: options.Update}); e != nil {
		return nil, e
	}
	operation := &RegistrationOperation{lifecycle: &TransactionLifecycle{}, registry: r, wallet: options.Wallet, options: options, registration: registration, context: context, status: "prepared"}
	if !trustedPreview {
		if err := r.checkCanonical(ctx, head); err != nil {
			return nil, err
		}
	}
	return operation, nil
}

func (o *RegistrationOperation) String() string {
	return "RegistrationOperation([authorization redacted])"
}

func (o *RegistrationOperation) GoString() string { return o.String() }

// TypedData returns a fresh copy of the exact registration for external signing.
func (o *RegistrationOperation) TypedData() (apitypes.TypedData, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return protocol.RegistrationTypedData(o.context, o.registration, protocol.RegistrationOptions{Update: o.options.Update})
}

func (o *RegistrationOperation) withSignatureInternal(ctx context.Context, suppliedSignature []byte) (*RegistrationOperation, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.status != "prepared" {
		return nil, errors.New("registration must be prepared")
	}
	current, err := o.currentContext(ctx)
	if err != nil {
		return nil, err
	}
	data, err := protocol.RegistrationTypedData(current, o.registration, protocol.RegistrationOptions{Update: o.options.Update})
	if err != nil {
		return nil, err
	}
	signature := append([]byte(nil), suppliedSignature...)
	if len(signature) == 0 {
		return nil, errors.New("registration signature required; use AuthorizeDirect for an owner-submitted call")
	}
	// Normalize geth recovery IDs only after recovering this exact owner.
	// Other contract signatures are opaque and remain byte-for-byte unchanged.
	if len(signature) == 65 && signature[64] <= 1 {
		digest, _, err := apitypes.TypedDataAndHash(data)
		if err != nil {
			return nil, err
		}
		if owner, valid := RecoverTypedDataSigner(digest, signature); valid && owner == o.wallet.ownerAddress {
			signature[64] += 27
		}
	}
	valid, err := VerifyTypedData(ctx, o.registry.provider, o.wallet.ownerAddress, data, signature, "registration")
	if err != nil {
		return nil, err
	}
	if !valid {
		return nil, errors.New("invalid registration signature")
	}
	// Signing can take time (for example, a hardware-wallet confirmation).
	// Do not mark an operation ready after its nonce or deadline changes.
	current, err = o.currentContext(ctx)
	if err != nil {
		return nil, err
	}
	call, err := protocol.BuildRegistrationCalldata(current, o.registration, signature, protocol.RegistrationOptions{Update: o.options.Update})
	if err != nil {
		return nil, err
	}
	o.data = append([]byte(nil), call.Data...)
	o.status = "ready"
	return o, nil
}
