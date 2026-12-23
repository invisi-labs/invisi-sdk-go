package session

import (
	"context"
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/invisi-labs/invisi-sdk-go/credit"
	"github.com/invisi-labs/invisi-sdk-go/internal/storewatch"
	"github.com/invisi-labs/invisi-sdk-go/primitives"
	"github.com/invisi-labs/invisi-sdk-go/rpc/broadcaster"
)

func (o *Operation) quoteBroadcaster(ctx context.Context, client *broadcaster.Client, options credit.BroadcasterQuoteOptions) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if err := o.checkPreparation(ctx, false); err != nil {
		return err
	}
	before, err := o.prepared.ExportIntent()
	if err != nil {
		return err
	}
	if err = client.Quote(ctx, o.prepared, options); err != nil {
		return err
	}
	quoted, err := o.prepared.ExportIntent()
	if err == nil {
		err = o.update(ctx, func(record *Journal) error {
			if record.Externalized || record.Proof != nil || record.Status != "prepared" {
				return fmt.Errorf("select broadcaster before proving or externalization")
			}
			record.Intent = quoted
			return nil
		})
	}
	if err != nil {
		restored, restoreErr := credit.Restore(ctx, before, nil, nil)
		if restoreErr != nil {
			return restoreErr
		}
		o.prepared = restored
	}
	return err
}

// submitViaBroadcaster records uncertainty and exact calldata before making the submission call.
func (o *Operation) submitViaBroadcaster(ctx context.Context, client *broadcaster.Client) (broadcaster.Status, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	snapshot, err := o.session.store.ReadSnapshot(ctx)
	if err != nil {
		return broadcaster.Status{}, err
	}
	record, ok := snapshot.Operations[o.id]
	if !ok || record.WorkerID != o.worker {
		return broadcaster.Status{}, fmt.Errorf("Credit operation lease changed")
	}
	if record.Externalized {
		binding := record.Intent.Broadcaster
		if client == nil || binding == nil || binding.Configuration != client.Configuration() {
			return broadcaster.Status{}, fmt.Errorf("use the originally selected broadcaster")
		}
		if record.TerminalAcknowledgement != nil {
			return o.finishTerminalBroadcaster(ctx, *record.TerminalAcknowledgement)
		}
		if record.BroadcasterRequestID != "" {
			status, e := client.Status(ctx, record.BroadcasterRequestID)
			if e != nil {
				return status, e
			}
			if status.TransactionHash != "" {
				e = o.update(ctx, func(r *Journal) error {
					hash := common.HexToHash(status.TransactionHash)
					if r.TransactionHash != (common.Hash{}) && r.TransactionHash != hash {
						return fmt.Errorf("conflicting Credit submission hash")
					}
					r.TransactionHash = hash
					return nil
				})
				return status, e
			}
			return o.finishTerminalBroadcaster(ctx, status)
		}
		if record.ReconcileOnly || record.TransactionHash != (common.Hash{}) {
			return broadcaster.Status{}, errors.New("Credit payment requires reconciliation")
		}
		request := record.BroadcasterRequest
		if request == nil {
			return broadcaster.Status{}, errors.New("frozen Credit broadcaster request unavailable")
		}
		// The composed store fences both the public cache and the private
		// journal. Re-read them immediately before replaying the frozen request.
		err = storewatch.Check(storewatch.ObserveStore(o.session.store, ""), func() error {
			latest, err := o.session.store.ReadSnapshot(ctx)
			if err != nil {
				return err
			}
			r, ok := latest.Operations[o.id]
			if !ok || r.WorkerID != o.worker || !r.Externalized || r.ReconcileOnly || r.Status != record.Status || r.BroadcasterRequestID != "" || r.TransactionHash != record.TransactionHash || r.TerminalAcknowledgement != nil {
				return errors.New("Credit submission authority changed before retry")
			}
			if composed, ok := o.session.store.(interface {
				CheckCompactRetry(context.Context, string) error
			}); ok {
				return composed.CheckCompactRetry(ctx, o.id)
			}
			return ctx.Err()
		})
		if err != nil {
			return broadcaster.Status{}, err
		}
		status, e := client.SubmitPrepared(ctx, *request)
		if e != nil {
			return status, e
		}
		e = o.update(ctx, func(r *Journal) error {
			r.BroadcasterRequestID = status.ID
			if status.TransactionHash != "" {
				r.TransactionHash = common.HexToHash(status.TransactionHash)
			}
			return nil
		})
		if e != nil {
			return status, e
		}
		return o.finishTerminalBroadcaster(ctx, status)
	}
	if client == nil {
		return broadcaster.Status{}, errors.New("selected broadcaster required")
	}
	policyGuard := client.SubmissionPolicyGuard()
	var sessionGuard func(context.Context) error
	if o.session.captureSendGuard != nil {
		sessionGuard, err = o.session.captureSendGuard(ctx, o.id, o.worker)
		if err != nil {
			return broadcaster.Status{}, err
		}
	}
	if err := o.validateSubmission(ctx); err != nil {
		return broadcaster.Status{}, err
	}
	data, quote, err := o.prepared.ExportBroadcasterSubmission(client)
	if err != nil {
		return broadcaster.Status{}, err
	}
	if _, err = client.SubmissionRequirements(ctx, quote); err != nil {
		return broadcaster.Status{}, err
	}
	request, err := client.PrepareSubmission(data, quote, nil, nil)
	if err != nil {
		return broadcaster.Status{}, err
	}
	if err = o.prepared.CheckCurrentTimestamp(ctx); err != nil {
		return broadcaster.Status{}, err
	}
	if err = o.update(ctx, func(record *Journal) error {
		record.BroadcasterRequest = &request
		if len(record.Calldata) > 0 && string(record.Calldata) != string(data) {
			return fmt.Errorf("Credit calldata changed after externalization")
		}
		record.Calldata = append([]byte(nil), data...)
		record.Externalized = true
		record.Status = "uncertain"
		return nil
	}); err != nil {
		return broadcaster.Status{}, err
	}
	finish := storewatch.ObserveStore(o.session.store, "")
	err = storewatch.Check(finish, func() error {
		return policyGuard(ctx, func(ctx context.Context) error {
			if err := o.check(ctx); err != nil {
				return err
			}
			if sessionGuard != nil {
				return sessionGuard(ctx)
			}
			return ctx.Err()
		})
	})
	if err != nil {
		return broadcaster.Status{}, err
	}
	status, err := client.SubmitPrepared(ctx, request)
	var refusal *broadcaster.SubmissionRefusedError
	if errors.As(err, &refusal) {
		// This is the first transport attempt. A refusal on the replay branch
		// above cannot establish what happened to an earlier unknown attempt.
		rollbackErr := o.update(context.WithoutCancel(ctx), func(r *Journal) error {
			if r.TransactionHash != (common.Hash{}) || r.BroadcasterRequestID != "" {
				return fmt.Errorf("Credit submission changed before refusal persistence")
			}
			r.Externalized = false
			r.BroadcasterRequest = nil
			r.Calldata = nil
			r.SubmissionRefusal = refusal.Reason
			r.Status = "ready"
			return nil
		})
		if rollbackErr != nil {
			return status, errors.Join(err, rollbackErr)
		}
	}
	if err == nil {
		hash := common.HexToHash(status.TransactionHash)
		persistErr := o.update(ctx, func(record *Journal) error {
			if status.TransactionHash != "" && record.TransactionHash != (common.Hash{}) && record.TransactionHash != hash {
				return fmt.Errorf("conflicting Credit submission hash")
			}
			record.BroadcasterRequestID = status.ID
			if status.TransactionHash != "" {
				record.TransactionHash = hash
			}
			return nil
		})
		if persistErr != nil {
			return status, persistErr
		}
	}
	if err != nil {
		return status, err
	}
	return o.finishTerminalBroadcaster(ctx, status)
}
func (o *Operation) ExportSigningRequest(ctx context.Context) (primitives.SigningRequest, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if err := o.checkFresh(ctx); err != nil {
		return primitives.SigningRequest{}, err
	}
	return o.prepared.ExportSigningRequest()
}
func (o *Operation) WithWalletSignature(ctx context.Context, signature []byte) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if err := o.checkFresh(ctx); err != nil {
		return err
	}
	return o.prepared.WithWalletSignature(signature)
}
func (o *Operation) Preview(ctx context.Context) (credit.Preview, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	state, err := o.session.store.ReadSnapshot(ctx)
	if err != nil {
		return credit.Preview{}, err
	}
	record, ok := state.Operations[o.id]
	if !ok || record.WorkerID != o.worker {
		return credit.Preview{}, fmt.Errorf("Credit operation lease changed")
	}
	return o.prepared.Preview(), nil
}
func (o *Operation) ExportBroadcasterQuote(ctx context.Context) (broadcaster.SignedQuote, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if err := o.check(ctx); err != nil {
		return broadcaster.SignedQuote{}, err
	}
	return o.prepared.ExportBroadcasterQuote()
}

func (o *Operation) bindBroadcasterQuote() *Operation {
	broadcaster.BindOperationTarget(&o.OperationTarget, func(ctx context.Context, c *broadcaster.Client, opt broadcaster.QuoteOptions) error {
		return o.quoteBroadcaster(ctx, c, opt)
	}, o.submitViaBroadcaster, o.cancelViaBroadcaster)
	return o
}

func (o *Operation) cancelViaBroadcaster(ctx context.Context, client *broadcaster.Client) (broadcaster.Status, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	snapshot, err := o.session.store.ReadSnapshot(ctx)
	if err != nil {
		return broadcaster.Status{}, err
	}
	record, ok := snapshot.Operations[o.id]
	if !ok || record.WorkerID != o.worker {
		return broadcaster.Status{}, fmt.Errorf("Credit operation lease changed")
	}
	b := record.Intent.Broadcaster
	if client == nil || b == nil || b.Configuration != client.Configuration() || b.Quote.Quote.Schedule == nil || b.CancelToken == "" {
		return broadcaster.Status{}, fmt.Errorf("scoped scheduled cancellation handle required")
	}
	if record.BroadcasterRequestID == "" {
		return broadcaster.Status{}, fmt.Errorf("submission ID unknown; retry the original submission")
	}
	result := broadcaster.Status{ID: record.BroadcasterRequestID, State: "cancelled"}
	if record.TransactionHash != (common.Hash{}) || record.Status == "confirmed" || record.Status == "reverted" {
		return result, fmt.Errorf("Credit submission already has transaction hash")
	}
	if record.Status == "cancelled" && record.CancellationConfirmed {
		return result, nil
	}
	if !record.CancellationConfirmed {
		result, err = client.CancelTransaction(ctx, record.BroadcasterRequestID, b.CancelToken)
		if err != nil {
			return result, err
		}
		if result.State != "cancelled" {
			return result, fmt.Errorf("cancellation was not acknowledged")
		}
		if result.TransactionHash != "" {
			return result, fmt.Errorf("cancelled submission has transaction hash")
		}
		if err = o.update(context.WithoutCancel(ctx), func(r *Journal) error {
			if r.TransactionHash != (common.Hash{}) {
				return fmt.Errorf("Credit submission already has transaction hash")
			}
			r.CancellationConfirmed = true
			return nil
		}); err != nil {
			return result, err
		}
	}
	if o.session.checkCancellation == nil {
		return result, fmt.Errorf("canonical Credit cancellation checker required")
	}
	if err = o.session.checkCancellation(ctx, record.Intent); err != nil {
		return result, err
	}
	err = o.session.store.Update(ctx, func(state *State) error {
		r, ok := state.Operations[o.id]
		if !ok || r.WorkerID != o.worker || !r.CancellationConfirmed || r.TransactionHash != (common.Hash{}) {
			return fmt.Errorf("Credit cancellation journal changed")
		}
		for _, input := range r.Intent.Inputs {
			commitment, e := input.State.Commitment()
			if e != nil {
				return e
			}
			role := credit.Spender
			if r.Intent.Update != nil {
				role = credit.Owner
			}
			g, ok := state.Grants[GrantKey(common.Hash(commitment.Bytes()), role)]
			if !ok || g.ReservedBy != o.id || g.Consumed || g.GrantStatus != 1 {
				return fmt.Errorf("cancelled Credit input unavailable")
			}
		}
		for key, g := range state.Grants {
			if g.ReservedBy == o.id {
				g.ReservedBy = ""
				state.Grants[key] = g
			}
		}
		r.Status = "cancelled"
		state.Operations[o.id] = r
		return nil
	})
	return result, err
}

// finishTerminalBroadcaster retains the public acknowledgement before any
// canonical read. Provider/storage failures leave reservations fenced for retry.
// The operation mutex is held by submitViaBroadcaster.
func (o *Operation) finishTerminalBroadcaster(ctx context.Context, status broadcaster.Status) (broadcaster.Status, error) {
	if status.TransactionHash != "" || status.State != "rejected" && status.State != "expired" && status.State != "cancelled" {
		return status, nil
	}
	snapshot, err := o.session.store.ReadSnapshot(ctx)
	if err != nil {
		return status, err
	}
	record := snapshot.Operations[o.id]
	if record.TransactionHash != (common.Hash{}) {
		return status, fmt.Errorf("terminal Credit submission has transaction hash; reconcile canonically")
	}
	if record.TerminalAcknowledgement != nil && record.Status == status.State {
		return status, nil
	}
	if err = o.update(context.WithoutCancel(ctx), func(r *Journal) error {
		if r.TransactionHash != (common.Hash{}) || r.BroadcasterRequestID != status.ID {
			return fmt.Errorf("Credit terminal acknowledgement changed")
		}
		r.TerminalAcknowledgement = &status
		return nil
	}); err != nil {
		return status, err
	}
	if o.session.checkCancellation == nil {
		return status, fmt.Errorf("canonical Credit cancellation checker required")
	}
	if err = o.session.checkCancellation(ctx, record.Intent); err != nil {
		return status, err
	}
	err = o.session.store.Update(ctx, func(state *State) error {
		r, ok := state.Operations[o.id]
		if !ok || r.WorkerID != o.worker || r.TransactionHash != (common.Hash{}) || r.TerminalAcknowledgement == nil || r.TerminalAcknowledgement.State != status.State {
			return fmt.Errorf("Credit terminal journal changed")
		}
		for _, input := range r.Intent.Inputs {
			commitment, e := input.State.Commitment()
			if e != nil {
				return e
			}
			role := credit.Spender
			if r.Intent.Update != nil {
				role = credit.Owner
			}
			g, ok := state.Grants[GrantKey(common.Hash(commitment.Bytes()), role)]
			if !ok || g.ReservedBy != o.id || g.Consumed || g.GrantStatus != 1 {
				return fmt.Errorf("terminal Credit input unavailable")
			}
		}
		for key, g := range state.Grants {
			if g.ReservedBy == o.id {
				g.ReservedBy = ""
				state.Grants[key] = g
			}
		}
		r.Status = status.State
		state.Operations[o.id] = r
		return nil
	})
	return status, err
}
