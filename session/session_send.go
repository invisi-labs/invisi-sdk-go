package session

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/big"
	"sync"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/invisi-labs/invisi-sdk-go/internal/storewatch"
	protocolrpc "github.com/invisi-labs/invisi-sdk-go/rpc"
	sdk "github.com/invisi-labs/invisi-sdk-go/sdk"
)

// TransactionOptions leaves the business destination, calldata, value and signer fixed.
type TransactionOptions struct {
	GasLimit                              uint64
	GasPrice, GasFeeCap, GasTipCap, Nonce *big.Int
}

type sessionSendState struct {
	mu      sync.Mutex
	sending map[string]bool
}

// SendTransaction uses geth for fees, nonce selection and signing. Managed
// operations record the signed hash before dispatch so a lost reply can be
// reconciled without a second send. Plain calls have no operation association.
func (s *WalletSession) SendTransaction(ctx context.Context, input any, settings ...TransactionOptions) (*types.Transaction, error) {
	if len(settings) > 1 {
		return nil, errors.New("expected at most one transaction options value")
	}
	if s.options.Signer == nil {
		return nil, errors.New("EVM transaction signer required")
	}
	signer := *s.options.Signer
	if signer.NoSend {
		return nil, errors.New("sending requires a broadcasting geth signer")
	}
	signer.Context = ctx
	copyNumber := func(value *big.Int) *big.Int {
		if value == nil {
			return nil
		}
		return new(big.Int).Set(value)
	}
	signer.GasPrice = copyNumber(signer.GasPrice)
	signer.GasFeeCap = copyNumber(signer.GasFeeCap)
	signer.GasTipCap = copyNumber(signer.GasTipCap)
	signer.Nonce = copyNumber(signer.Nonce)
	if len(settings) == 1 {
		options := settings[0]
		signer.GasLimit = options.GasLimit
		if options.GasPrice != nil {
			signer.GasPrice = copyNumber(options.GasPrice)
		}
		if options.GasFeeCap != nil {
			signer.GasFeeCap = copyNumber(options.GasFeeCap)
		}
		if options.GasTipCap != nil {
			signer.GasTipCap = copyNumber(options.GasTipCap)
		}
		if options.Nonce != nil {
			signer.Nonce = copyNumber(options.Nonce)
		}
	}
	if signer.GasLimit == 0 {
		return nil, errors.New("transaction gas limit must be supplied by the caller")
	}
	var operation *Operation
	var call sdk.TransactionCall
	var revision uint64
	var id, worker string
	var prepared protocolrpc.CanonicalBlock
	switch value := input.(type) {
	case sdk.TransactionCall:
		call = value
	case *Operation:
		operation = value
		if operation == nil || operation.session == nil || operation.session.scope.Key() != s.scope.Key() {
			return nil, errors.New("operation session mismatch")
		}
		if s.sends == nil {
			return nil, errors.New("session send state missing")
		}
		operation.mu.Lock()
		id, worker, prepared = operation.ID(), operation.workerID, operation.plan.Block
		operation.mu.Unlock()
		s.sends.mu.Lock()
		if s.sends.sending[id] {
			s.sends.mu.Unlock()
			return nil, errors.New("operation send already active")
		}
		s.sends.sending[id] = true
		s.sends.mu.Unlock()
		defer func() { s.sends.mu.Lock(); delete(s.sends.sending, id); s.sends.mu.Unlock() }()
		snapshot, err := s.options.Store.ReadSnapshot(ctx, s.scope)
		if err != nil {
			return nil, err
		}
		if record, ok := snapshot.Operations[id]; !ok || record.WorkerID != worker || record.TransactionHash != (common.Hash{}) || record.Status != "ready" {
			return nil, errors.New("operation does not belong to this session")
		}
		if err := operation.ValidateSubmission(ctx); err != nil {
			return nil, err
		}
		exported, err := operation.ExportTransaction(ctx)
		if err != nil {
			return nil, err
		}
		call = exported
		snapshot, err = s.fencedSnapshot(ctx)
		if err != nil {
			return nil, err
		}
		if !canSendManagedCall(snapshot, id, worker, call.Data) {
			return nil, errors.New("operation changed before signing")
		}
		revision = snapshot.Revision
	default:
		return nil, errors.New("expected public transaction call or managed operation")
	}
	call.Data = append([]byte(nil), call.Data...)
	if call.To != s.scope.ProtocolAddress {
		return nil, errors.New("transaction destination differs from session protocol")
	}
	signer.Value = new(big.Int)
	if call.Value != nil {
		signer.Value.Set(call.Value)
	}
	if signer.Value.Sign() != 0 {
		return nil, errors.New("Protocol transactions do not accept native value")
	}
	if err := s.protocol.ValidateDeployment(ctx, s.options.Provider); err != nil {
		return nil, err
	}
	backend, ok := s.options.Provider.(bind.ContractBackend)
	if !ok {
		return nil, errors.New("provider cannot broadcast transactions")
	}
	checkNetwork := s.protocol.CaptureSendNetwork(func() protocolrpc.ChainProvider { return s.options.Provider })
	contract := bind.NewBoundContract(call.To, abi.ABI{}, backend, backend, backend)
	signer.NoSend = true
	tx, err := contract.RawTransact(&signer, call.Data)
	if err != nil {
		return nil, err
	}
	if tx == nil || tx.To() == nil || *tx.To() != call.To || tx.Value().Sign() != 0 || !bytes.Equal(tx.Data(), call.Data) {
		return nil, errors.New("signed transaction differs from the requested call")
	}
	if operation != nil {
		// A signer may take arbitrarily long. Repeat the live checks and
		// condition the journal write on the exact pre-signature revision.
		if err = operation.ValidateSubmission(ctx); err != nil {
			return nil, err
		}
		if err = checkNetwork(ctx); err != nil {
			return nil, err
		}
		var latest WalletState
		latest, err = s.fencedSnapshot(ctx)
		if err != nil {
			return nil, err
		}
		if latest.Revision != revision || !canSendManagedCall(latest, id, worker, call.Data) {
			return nil, errors.New("operation changed during signing")
		}
		if err = s.checkSubmissionBranch(ctx, latest, &prepared); err != nil {
			return nil, err
		}
		err = s.options.Store.Update(ctx, s.scope, func(state *WalletState) error {
			if state.Revision != revision || !canSendManagedCall(*state, id, worker, call.Data) {
				return errors.New("operation changed during signing")
			}
			record := state.Operations[id]
			record.TransactionHash = tx.Hash()
			record.Status = "uncertain"
			record.WorkerID = ""
			state.Operations[id] = record
			return nil
		})
		if err != nil {
			return tx, fmt.Errorf("transaction %s withheld before dispatch: %w", tx.Hash(), err)
		}
		// The store itself may have blocked while the branch or owner
		// changed. Recheck after the durable write and before network I/O.
		err = storewatch.Check(s.runtime.ObserveSendWrites(), func() error {
			state, err := s.fencedSnapshot(ctx)
			if err != nil {
				return err
			}
			record, ok := state.Operations[id]
			if !ok || state.Invalidated || state.Revision != revision+1 || record.WorkerID != "" ||
				record.ReconcileOnly || record.TransactionHash != tx.Hash() || record.Status != "uncertain" {
				return errors.New("wallet authority changed before dispatch")
			}
			if err = s.checkSubmissionBranch(ctx, state, &prepared); err != nil {
				return err
			}
			return checkNetwork(ctx)
		})
	} else {
		err = checkNetwork(ctx)
	}
	if err != nil {
		return nil, err
	}
	if err = backend.SendTransaction(ctx, tx); err != nil {
		return tx, fmt.Errorf("transaction %s submission uncertain: %w", tx.Hash(), err)
	}
	return tx, nil
}

func canSendManagedCall(state WalletState, id, worker string, data []byte) bool {
	record, ok := state.Operations[id]
	return ok && !state.Invalidated && record.WorkerID == worker && !record.ReconcileOnly &&
		record.Externalized && record.Status == "ready" && record.TransactionHash == (common.Hash{}) && bytes.Equal(record.CallData, data)
}
