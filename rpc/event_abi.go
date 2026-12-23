package rpc

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"reflect"
	"strings"
	"sync"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/invisi-labs/invisi-sdk-go/protocol/contracts"
)

// BroadcasterRegistry event ABI. Core and AddressRegistry are already pinned
// by the protocol module. None of these callbacks performs a contract read.
const broadcasterEvents = `[
 {"type":"event","name":"AvailabilitySet","inputs":[{"name":"operator","type":"address","indexed":true},{"name":"enabled","type":"bool"}]},
 {"type":"event","name":"BroadcasterSet","inputs":[{"name":"operator","type":"address","indexed":true},{"name":"endpoint","type":"string"},{"name":"metadataURI","type":"string"},{"name":"quoteSigner","type":"address"},{"name":"feeRecipient","type":"address"}]}
]`

type eventContracts struct {
	core, registry, broadcaster abi.ABI
}

var compactABIs = sync.OnceValues(func() (eventContracts, error) {
	core, err := contracts.InvisiCoreMetaData.GetAbi()
	if err != nil {
		return eventContracts{}, err
	}
	registry, err := contracts.InvisiAddressRegistryMetaData.GetAbi()
	if err != nil {
		return eventContracts{}, err
	}
	broadcaster, err := abi.JSON(strings.NewReader(broadcasterEvents))
	return eventContracts{*core, *registry, broadcaster}, err
})

// Reconstruct the exact ABI topics and data so the wallet can reuse its
// transaction decoder, including operation IDs and insertion associations.
func eventLog(d ProtocolDeployment, b EventBlock, tx EventTransaction, c EventChange) (types.Log, error) {
	contracts, err := compactABIs()
	if err != nil {
		return types.Log{}, err
	}
	var contract abi.ABI
	switch {
	case c.Emitter == d.Protocol.Address && b.Height >= d.Protocol.FromBlock:
		contract = contracts.core
	case d.Registry != nil && c.Emitter == d.Registry.Address && b.Height >= d.Registry.FromBlock:
		contract = contracts.registry
	case d.BroadcasterRegistry != nil && c.Emitter == d.BroadcasterRegistry.Address && b.Height >= d.BroadcasterRegistry.FromBlock:
		contract = contracts.broadcaster
	default:
		return types.Log{}, errors.New("unknown or inactive compact emitter")
	}
	event, ok := contract.Events[c.Name]
	if !ok || event.Anonymous || event.RawName != c.Name {
		return types.Log{}, fmt.Errorf("unknown compact event %q", c.Name)
	}
	log := types.Log{Address: c.Emitter, Topics: []common.Hash{event.ID}, BlockNumber: b.Height,
		BlockHash: b.Hash, TxHash: tx.TxHash, TxIndex: tx.TxIndex, Index: c.LogIndex}
	args := make([]json.RawMessage, len(event.Inputs))
	fields := make(map[string]any, len(args))
	for i, arg := range event.Inputs {
		fields[arg.Name] = &args[i]
	}
	if err := eventObject(c.Args, fields); err != nil {
		return types.Log{}, err
	}
	var values []any
	for i, arg := range event.Inputs {
		v, err := eventValue(arg.Type, args[i])
		if err != nil {
			return types.Log{}, fmt.Errorf("compact %s.%s: %w", c.Name, arg.Name, err)
		}
		if arg.Indexed {
			arg.Indexed = false
			word, err := (abi.Arguments{arg}).Pack(v.Interface())
			if err != nil || len(word) != common.HashLength {
				return types.Log{}, errors.New("invalid compact topic")
			}
			log.Topics = append(log.Topics, common.BytesToHash(word))
		} else {
			values = append(values, v.Interface())
		}
	}
	log.Data, err = event.Inputs.NonIndexed().Pack(values...)
	return log, err
}

// JSON strings are mandatory for every uint width, even within a tuple.
// Construct the exact Go type expected by the pinned ABI before packing.
func eventValue(t abi.Type, raw json.RawMessage) (reflect.Value, error) {
	v := reflect.New(t.GetType()).Elem()
	if string(raw) == "null" {
		return v, errors.New("null ABI argument")
	}
	switch t.T {
	case abi.UintTy:
		var s string
		if json.Unmarshal(raw, &s) != nil || len(s) == 0 || len(s) > 78 {
			return v, errors.New("invalid decimal ABI integer")
		}
		n, ok := new(big.Int).SetString(s, 10)
		if !ok || n.Sign() < 0 || n.BitLen() > t.Size || n.String() != s {
			return v, fmt.Errorf("invalid uint%d", t.Size)
		}
		if v.Kind() == reflect.Pointer {
			v.Set(reflect.ValueOf(n))
		} else {
			v.SetUint(n.Uint64())
		}
	case abi.FixedBytesTy, abi.BytesTy:
		var buf hexutil.Bytes
		if json.Unmarshal(raw, &buf) != nil || (t.T == abi.FixedBytesTy && len(buf) != t.Size) {
			return v, errors.New("invalid ABI bytes")
		}
		if t.T == abi.FixedBytesTy {
			reflect.Copy(v, reflect.ValueOf(buf))
		} else {
			v.SetBytes(buf)
		}
	case abi.AddressTy, abi.StringTy, abi.BoolTy:
		if err := json.Unmarshal(raw, v.Addr().Interface()); err != nil {
			return v, err
		}
	case abi.TupleTy:
		args := make([]json.RawMessage, len(t.TupleElems))
		fields := make(map[string]any, len(args))
		for i, name := range t.TupleRawNames {
			fields[name] = &args[i]
		}
		if err := eventObject(raw, fields); err != nil {
			return v, err
		}
		for i, elem := range t.TupleElems {
			f, err := eventValue(*elem, args[i])
			if err != nil {
				return v, err
			}
			v.Field(i).Set(f)
		}
	case abi.ArrayTy, abi.SliceTy:
		var items []json.RawMessage
		if json.Unmarshal(raw, &items) != nil || (t.T == abi.ArrayTy && len(items) != t.Size) {
			return v, errors.New("invalid ABI array")
		}
		if t.T == abi.SliceTy {
			v = reflect.MakeSlice(v.Type(), len(items), len(items))
		}
		for i, item := range items {
			value, err := eventValue(*t.Elem, item)
			if err != nil {
				return v, err
			}
			v.Index(i).Set(value)
		}
	default:
		return v, fmt.Errorf("unsupported compact type %s", t)
	}
	return v, nil
}
