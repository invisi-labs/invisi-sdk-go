// Managed handles delegate transaction algorithms to one shared implementation.
// Persistence, leases and recovery remain owned by this package.
package session

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/signer/core/apitypes"

	transaction "github.com/invisi-labs/invisi-sdk-go/internal/transaction"
	"github.com/invisi-labs/invisi-sdk-go/primitives"
	"github.com/invisi-labs/invisi-sdk-go/protocol"
	"github.com/invisi-labs/invisi-sdk-go/rpc/broadcaster"
	sdk "github.com/invisi-labs/invisi-sdk-go/sdk"
)

func (o *Operation) ExportAggregateMember(ctx context.Context) (sdk.OperationAggregateMember, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	execution := o.execution()
	result0, result1 := execution.ExportAggregateMember(ctx)
	return result0, result1
}
func (o *Operation) matchesTransactionData(data []byte) bool {
	execution := o.execution()
	result0 := execution.MatchesTransactionData(data)
	return result0
}
func (o *Operation) broadcasterIntent() ([]byte, error) {
	execution := o.execution()
	result0, result1 := execution.BroadcasterIntent()
	return result0, result1
}
func (o *Operation) applyBroadcasterFee(ctx context.Context, base transaction.Plan, recipient common.Address, fee *big.Int, opt sdk.BroadcasterQuoteOptions) error {
	execution := o.execution()
	result0 := execution.ApplyBroadcasterFee(ctx, base, recipient, fee, opt)
	o.apply(execution)
	return result0
}
func (o *Operation) quoteBroadcaster(ctx context.Context, c *broadcaster.Client, opt sdk.BroadcasterQuoteOptions) error {
	execution := o.execution()
	result0 := execution.QuoteBroadcaster(ctx, c, opt)
	o.apply(execution)
	return result0
}

func (o *Operation) exportBroadcasterQuote() (broadcaster.SignedQuote, error) {
	execution := o.execution()
	result0, result1 := execution.ExportBroadcasterQuoteInternal()
	return result0, result1
}
func (o *Operation) ExportBroadcasterQuote(ctx context.Context) (broadcaster.SignedQuote, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	execution := o.execution()
	result0, result1 := execution.ExportBroadcasterQuote(ctx)
	return result0, result1
}
func (o *Operation) ExportBroadcasterIntent(ctx context.Context) ([]byte, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	execution := o.execution()
	result0, result1 := execution.ExportBroadcasterIntent(ctx)
	return result0, result1
}
func (o *Operation) submitBroadcaster(ctx context.Context, c *broadcaster.Client) (broadcaster.Status, error) {
	execution := o.execution()
	state, err := o.session.fencedSnapshot(ctx)
	if err != nil {
		return broadcaster.Status{}, err
	}
	record, ok := state.Operations[o.plan.ID]
	if !ok || state.Invalidated || record.WorkerID != o.workerID {
		return broadcaster.Status{}, errors.New("stale operation worker")
	}
	// A stale handle may have missed the acknowledgement already stored
	// by another call. The durable request ID always wins over a replay.
	if record.Externalized && (o.plan.Broadcaster == nil || o.plan.Broadcaster.RequestID == "") {
		var persisted struct{ Broadcaster *transaction.BroadcasterPlan }
		if err := json.Unmarshal(record.Plan, &persisted); err != nil {
			return broadcaster.Status{}, err
		}
		if saved := persisted.Broadcaster; saved != nil && saved.RequestID != "" {
			if c == nil || saved.Configuration != c.Configuration() {
				return broadcaster.Status{}, errors.New("use the originally selected broadcaster")
			}
			return c.Status(ctx, saved.RequestID)
		}
	}
	if record.ReconcileOnly || record.TransactionHash != (common.Hash{}) {
		saved := o.plan.Broadcaster
		if c != nil && saved != nil && saved.Configuration == c.Configuration() && saved.RequestID != "" {
			return c.Status(ctx, saved.RequestID)
		}
		return broadcaster.Status{}, errors.New("payment requires reconciliation")
	}
	execution.PriorExternalized = record.Externalized
	result0, result1 := execution.SubmitViaBroadcaster(ctx, c)
	o.apply(execution)
	return result0, result1
}
func (o *Operation) validateBroadcasterPlan() error {
	execution := o.execution()
	result0 := execution.ValidateBroadcasterPlan()
	return result0
}

func (o *Operation) walletRequest(ctx context.Context) (primitives.WalletAuthorizationRequest, error) {
	execution := o.execution()
	result0, result1 := execution.WalletRequest(ctx)
	return result0, result1
}
func (o *Operation) ExportWalletAuthorization(ctx context.Context) (primitives.SigningRequest, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	execution := o.execution()
	result0, result1 := execution.ExportWalletAuthorization(ctx)
	return result0, result1
}
func (o *Operation) attachWallet(ctx context.Context, signature []byte) error {
	execution := o.execution()
	result0 := execution.AttachWallet(ctx, signature)
	o.apply(execution)
	return result0
}
func (o *Operation) fundingRequest(ctx context.Context) (apitypes.TypedData, error) {
	execution := o.execution()
	result0, result1 := execution.FundingRequest(ctx)
	return result0, result1
}
func (o *Operation) ExportFundingAuthorization(ctx context.Context) (primitives.SigningRequest, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	execution := o.execution()
	result0, result1 := execution.ExportFundingAuthorization(ctx)
	return result0, result1
}
func (o *Operation) attachFunding(ctx context.Context, signature []byte) error {
	execution := o.execution()
	result0 := execution.AttachFunding(ctx, signature)
	o.apply(execution)
	return result0
}

func (o *Operation) ID() string {
	o.metadataMu.RLock()
	defer o.metadataMu.RUnlock()
	return o.plan.ID
}
func (o *Operation) String() string {
	return "Operation(" + o.ID() + ",[private plan redacted])"
}
func (o *Operation) GoString() string { return o.String() }
func (o *Operation) MarshalJSON() ([]byte, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	execution := o.execution()
	result0, result1 := execution.MarshalJSON()
	return result0, result1
}
func (o *Operation) deliveries() []protocol.Delivery {
	execution := o.execution()
	result0 := execution.Deliveries()
	return result0
}
func (o *Operation) words() ([][32]byte, error) {
	execution := o.execution()
	result0, result1 := execution.Words()
	return result0, result1
}
func (o *Operation) privateInputs() (map[string]any, error) {
	execution := o.execution()
	result0, result1 := execution.PrivateInputs()
	return result0, result1
}
func (o *Operation) circuitName() string {
	execution := o.execution()
	result0 := execution.CircuitName()
	return result0
}
func (o *Operation) proveInternal(ctx context.Context, options ...sdk.TransactionProveOptions) (*Operation, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	execution := o.execution()
	_, err := execution.ProveInternal(ctx, options...)
	o.apply(execution)
	return o, err
}
func (o *Operation) readyInternal(ctx context.Context) (*Operation, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	execution := o.execution()
	_, err := execution.ReadyInternal(ctx)
	o.apply(execution)
	return o, err
}
func (o *Operation) fundingTypedData() (apitypes.TypedData, error) {
	execution := o.execution()
	result0, result1 := execution.FundingTypedData()
	return result0, result1
}
func (o *Operation) authorizeFundingInternal(ctx context.Context) (*Operation, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	execution := o.execution()
	_, err := execution.AuthorizeFundingInternal(ctx)
	o.apply(execution)
	return o, err
}
func (o *Operation) shieldParams() protocol.BuildShieldCalldataParams {
	execution := o.execution()
	result0 := execution.ShieldParams()
	return result0
}
func (o *Operation) encode() error {
	execution := o.execution()
	result0 := execution.Encode()
	o.apply(execution)
	return result0
}
func (o *Operation) sources() []protocol.InputSource {
	execution := o.execution()
	result0 := execution.Sources()
	return result0
}
func (o *Operation) validateExport(ctx context.Context) error {
	execution := o.execution()
	result0 := execution.ValidateExport(ctx)
	return result0
}
func (o *Operation) Kind() string {
	o.metadataMu.RLock()
	defer o.metadataMu.RUnlock()
	return transaction.PublicOperationKind(o.plan)
}
func (o *Operation) Preview() sdk.OperationPreview {
	o.mu.Lock()
	defer o.mu.Unlock()
	execution := o.execution()
	result0 := execution.Preview()
	return result0
}
func (o *Operation) validateRecovered() error {
	execution := o.execution()
	result0 := execution.ValidateRecovered()
	o.apply(execution)
	return result0
}

// GetOutputs returns detached final Note outputs, including change, without exporting Credit openings.
func (o *Operation) GetOutputs() []sdk.TransactionOutput {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.execution().GetOutputs()
}
