package rpc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"unicode/utf8"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

// MaxEventBlocks counts both endpoints, including heights without events.
const MaxEventBlocks uint64 = 1_000_000

const (
	maxEventNumber      = 1<<53 - 1
	maxEventBytes       = 8 << 20
	maxEventCursorBytes = 4096
)

// EventsRequest uses the original bounds on every continuation. BlockHash
// pins ToBlock in either direction. A nil hash permits an indexed prefix.
type EventsRequest struct {
	FromBlock uint64       `json:"fromBlock"`
	ToBlock   uint64       `json:"toBlock"`
	Direction string       `json:"direction"`
	BlockHash *common.Hash `json:"blockHash,omitempty"`
	Cursor    string       `json:"cursor,omitempty"`
}

type EventsCoverage struct {
	From    uint64      `json:"from"`
	Through uint64      `json:"through"`
	EndHash common.Hash `json:"endHash"`
}

type EventChange struct {
	LogIndex uint            `json:"logIndex"`
	Emitter  common.Address  `json:"emitter"`
	Name     string          `json:"name"`
	Args     json.RawMessage `json:"args"`
}

type EventTransaction struct {
	TxIndex uint          `json:"txIndex"`
	TxHash  common.Hash   `json:"txHash"`
	Changes []EventChange `json:"changes"`
	// Logs are reconstructed from the public ABI arguments. They are not a
	// receipt or independent proof that the transaction was included.
	Logs []types.Log `json:"-"`
}

type EventBlock struct {
	Height       uint64             `json:"height"`
	Hash         common.Hash        `json:"hash"`
	ParentHash   common.Hash        `json:"parentHash"`
	Timestamp    uint64             `json:"timestamp"`
	Part         uint64             `json:"part"`
	Parts        uint64             `json:"parts"`
	Transactions []EventTransaction `json:"transactions"`
}

type EventsPage struct {
	CompactVersion  uint64          `json:"compactVersion"`
	ChainID         string          `json:"chainId"`
	ProtocolAddress common.Address  `json:"protocolAddress"`
	Direction       string          `json:"direction"`
	Covered         *EventsCoverage `json:"covered"`
	Blocks          []EventBlock    `json:"blocks"`
	NextCursor      *string         `json:"nextCursor"`
}

// EventsBatch contains complete blocks only. Fragmented blocks are joined
// into one entry with Part zero and the original Parts count.
type EventsBatch struct {
	Covered EventsCoverage
	Blocks  []EventBlock
}

// Decode objects with exact keys. Missing, null and zero must remain
// distinguishable, including at genesis and log/transaction index zero.
func eventObject(raw []byte, fields map[string]any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	if t, err := d.Token(); err != nil || t != json.Delim('{') {
		return errors.New("expected compact object")
	}
	for d.More() {
		t, err := d.Token()
		key, ok := t.(string)
		dst := fields[key]
		if err != nil || !ok || dst == nil {
			return fmt.Errorf("unexpected or duplicate compact field %q", key)
		}
		if err := d.Decode(&dst); err != nil {
			return fmt.Errorf("invalid compact %s: %w", key, err)
		}
		if dst == nil && key != "covered" && key != "nextCursor" {
			return fmt.Errorf("null compact %s", key)
		}
		delete(fields, key)
	}
	if t, err := d.Token(); err != nil || t != json.Delim('}') || len(fields) != 0 {
		return errors.New("incomplete compact object")
	}
	return nil
}

func (p *EventsPage) UnmarshalJSON(raw []byte) error {
	*p = EventsPage{}
	return eventObject(raw, map[string]any{
		"compactVersion": &p.CompactVersion, "chainId": &p.ChainID, "protocolAddress": &p.ProtocolAddress,
		"direction": &p.Direction, "covered": &p.Covered, "blocks": &p.Blocks, "nextCursor": &p.NextCursor,
	})
}

func (c *EventsCoverage) UnmarshalJSON(raw []byte) error {
	return eventObject(raw, map[string]any{"from": &c.From, "through": &c.Through, "endHash": &c.EndHash})
}

func (b *EventBlock) UnmarshalJSON(raw []byte) error {
	return eventObject(raw, map[string]any{
		"height": &b.Height, "hash": &b.Hash, "parentHash": &b.ParentHash, "timestamp": &b.Timestamp,
		"part": &b.Part, "parts": &b.Parts, "transactions": &b.Transactions,
	})
}

func (t *EventTransaction) UnmarshalJSON(raw []byte) error {
	return eventObject(raw, map[string]any{"txIndex": &t.TxIndex, "txHash": &t.TxHash, "changes": &t.Changes})
}

func (c *EventChange) UnmarshalJSON(raw []byte) error {
	return eventObject(raw, map[string]any{"logIndex": &c.LogIndex, "emitter": &c.Emitter, "name": &c.Name, "args": &c.Args})
}

// GetEvents validates a single public index response against the loaded
// deployment and ABI. Use ScanEvents to validate and assemble continuations.
// Neither method independently authenticates index completeness or receipts.
func (c *ProtocolRpcClient) GetEvents(ctx context.Context, scope DeploymentContext, q EventsRequest) (EventsPage, error) {
	return c.getEvents(ctx, scope, q, newEventScanState())
}

func (c *ProtocolRpcClient) getEvents(ctx context.Context, scope DeploymentContext, q EventsRequest, scan *eventScanState) (EventsPage, error) {
	d, err := c.context(scope)
	if err != nil {
		return EventsPage{}, err
	}
	start := d.Protocol.FromBlock
	for _, registry := range []*ContractDeployment{d.Registry, d.BroadcasterRegistry} {
		if registry != nil {
			start = min(start, registry.FromBlock)
		}
	}
	if q.FromBlock < start || q.ToBlock < q.FromBlock || q.ToBlock > maxEventNumber ||
		q.ToBlock-q.FromBlock >= MaxEventBlocks || (q.Direction != "forward" && q.Direction != "backward") ||
		(q.BlockHash != nil && *q.BlockHash == (common.Hash{})) || len(q.Cursor) > maxEventCursorBytes || !utf8.ValidString(q.Cursor) {
		return EventsPage{}, errors.New("invalid compact event request")
	}
	var raw json.RawMessage
	if err := c.call(ctx, scope.ChainID, "invisi_getEvents", []any{q}, &raw); err != nil {
		return EventsPage{}, err
	}
	if len(raw) > maxEventBytes || !utf8.Valid(raw) {
		return EventsPage{}, errors.New("invalid compact result size or encoding")
	}
	var page EventsPage
	if err := json.Unmarshal(raw, &page); err != nil {
		return EventsPage{}, err
	}
	if err := page.validate(q, d, scan); err != nil {
		return EventsPage{}, err
	}
	if err := scan.checkRemaining(page.Blocks, len(raw)); err != nil {
		return EventsPage{}, err
	}
	if err := ctx.Err(); err != nil {
		return EventsPage{}, err
	}
	return page, nil
}

func (p *EventsPage) validate(q EventsRequest, d ProtocolDeployment, scan *eventScanState) error {
	if p.CompactVersion != 1 || p.ChainID != d.ChainID || p.ProtocolAddress != d.Protocol.Address ||
		p.Direction != q.Direction || len(p.Blocks) > 2048 ||
		(p.NextCursor != nil && (*p.NextCursor == "" || len(*p.NextCursor) > maxEventCursorBytes || *p.NextCursor == q.Cursor)) {
		return errors.New("invalid compact page identity, size or cursor")
	}
	forward := q.Direction == "forward"
	c := p.Covered
	if c == nil {
		if p.NextCursor == nil {
			if len(p.Blocks) != 0 || q.Cursor != "" || q.BlockHash != nil {
				return errors.New("invalid empty compact continuation")
			}
			return nil // accepted endpoint below FromBlock
		}
		if len(p.Blocks) == 0 {
			return errors.New("nonadvancing compact page")
		}
	} else {
		// Forward pages must start at the lower bound. Backward
		// pages must finish there. Only automatic upper bounds can shrink.
		exactEnd := q.BlockHash != nil && ((forward && p.NextCursor == nil) || (!forward && q.Cursor == ""))
		if c.From < q.FromBlock || c.Through > q.ToBlock || c.Through < c.From || c.EndHash == (common.Hash{}) ||
			(forward && q.Cursor == "" && c.From != q.FromBlock) ||
			(!forward && p.NextCursor == nil && c.From != q.FromBlock) ||
			(p.NextCursor != nil && ((forward && c.Through == q.ToBlock) || (!forward && c.From == q.FromBlock))) ||
			(q.BlockHash != nil && c.Through == q.ToBlock && c.EndHash != *q.BlockHash) ||
			(exactEnd && c.Through != q.ToBlock) {
			return errors.New("invalid compact coverage or endpoint")
		}
		if err := scan.bindHeight(c.EndHash, c.Through); err != nil {
			return err
		}
	}
	var prev *EventBlock
	count := 0
	for i := range p.Blocks {
		b := &p.Blocks[i]
		if b.Height < q.FromBlock || b.Height > q.ToBlock || b.Hash == (common.Hash{}) || b.Timestamp > maxEventNumber ||
			b.Parts > maxEventNumber || b.Part >= b.Parts || len(b.Transactions) == 0 ||
			(b.Height == q.ToBlock && q.BlockHash != nil && b.Hash != *q.BlockHash) {
			return errors.New("invalid compact block")
		}
		if err := scan.bindHeight(b.Hash, b.Height); err != nil {
			return err
		}
		if prev != nil {
			if err := eventOrder(*prev, *b, forward); err != nil {
				return err
			}
		} else if q.Cursor == "" && b.Part != 0 {
			return errors.New("missing initial compact fragment")
		}
		if b.Part+1 == b.Parts {
			if c == nil || b.Height < c.From || b.Height > c.Through || (b.Height == c.Through && b.Hash != c.EndHash) {
				return errors.New("complete compact block outside coverage")
			}
		}
		var lastTx *EventTransaction
		for j := range b.Transactions {
			tx := &b.Transactions[j]
			count += len(tx.Changes)
			if count > 9999 || len(tx.Changes) == 0 || tx.TxHash == (common.Hash{}) || scan.transactions[tx.TxHash] ||
				uint64(tx.TxIndex) > maxEventNumber || (lastTx != nil && !eventTxBefore(*lastTx, *tx)) {
				return errors.New("invalid compact transactions")
			}
			scan.transactions[tx.TxHash] = true
			tx.Logs = make([]types.Log, len(tx.Changes))
			for k, change := range tx.Changes {
				if uint64(change.LogIndex) > 1<<32-1 || (k > 0 && change.LogIndex <= tx.Changes[k-1].LogIndex) {
					return errors.New("invalid compact log order")
				}
				log, err := eventLog(d, *b, *tx, change)
				if err != nil {
					return err
				}
				tx.Logs[k] = log
			}
			lastTx = tx
		}
		prev = b
	}
	if prev != nil && prev.Part+1 < prev.Parts {
		if p.NextCursor == nil || (c != nil && ((forward && (prev.Height != c.Through+1 || prev.ParentHash != c.EndHash)) ||
			(!forward && prev.Height+1 != c.From))) ||
			(c == nil && q.Cursor == "" && ((forward && prev.Height != q.FromBlock) ||
				(!forward && q.BlockHash != nil && prev.Height != q.ToBlock))) {
			return errors.New("invalid partial compact block")
		}
	}
	return nil
}

func eventTxBefore(a, b EventTransaction) bool {
	return a.TxIndex < b.TxIndex && a.TxHash != b.TxHash && a.Changes[len(a.Changes)-1].LogIndex < b.Changes[0].LogIndex
}

func eventOrder(a, b EventBlock, forward bool) error {
	if a.Height == b.Height {
		if a.Hash != b.Hash || a.ParentHash != b.ParentHash || a.Timestamp != b.Timestamp ||
			a.Parts != b.Parts || b.Part != a.Part+1 ||
			len(b.Transactions[0].Changes) == 0 || !eventTxBefore(a.Transactions[len(a.Transactions)-1], b.Transactions[0]) {
			return errors.New("inconsistent compact fragments")
		}
		return nil
	}
	if b.Part != 0 || a.Part+1 != a.Parts || forward != (b.Height > a.Height) ||
		(a.Height+1 == b.Height && b.ParentHash != a.Hash) || (b.Height+1 == a.Height && a.ParentHash != b.Hash) {
		return errors.New("invalid compact block order or parent")
	}
	return nil
}

// GetEventsTarget authenticates the indexed prefix up to a caller's upper
// bound. An index ahead of the local chain reader need not be read past it.
func (c *ProtocolRpcClient) GetEventsTarget(ctx context.Context, scope DeploymentContext, through uint64) (*CanonicalBlock, error) {
	target, _, err := c.GetEventsBounds(ctx, scope, through)
	return target, err
}

// GetEventsBounds returns the authenticated request target and the height
// reported by the index in the same status read. The latter is informational:
// it may exceed the provider or caller limit and is not a coverage anchor.
func (c *ProtocolRpcClient) GetEventsBounds(ctx context.Context, scope DeploymentContext, through uint64) (*CanonicalBlock, uint64, error) {
	target, status, err := c.eventsBound(ctx, scope, through)
	if err != nil || target == nil {
		return nil, 0, err
	}
	return target, status.IndexedHead.Number, nil
}

func (c *ProtocolRpcClient) eventsBound(ctx context.Context, scope DeploymentContext, through uint64) (*CanonicalBlock, ProtocolDataStatus, error) {
	if through > maxEventNumber {
		return nil, ProtocolDataStatus{}, errors.New("invalid compact target")
	}
	status, err := c.readStatus(ctx, scope, false)
	if err != nil || status.IndexedHead == nil {
		return nil, status, err
	}
	var target CanonicalBlock
	if status.IndexedHead.Number <= through {
		target, err = c.canonical(ctx, *status.IndexedHead)
	} else {
		target, err = c.block(ctx, through)
	}
	if err != nil {
		return nil, status, err
	}
	return &target, status, nil
}

// GetEventsHeads authenticates the compact discovery target and, separately,
// the stable checkpoint. Both use the same status observation. A reader behind
// the index can only authenticate the prefix through readerHeight.
func (c *ProtocolRpcClient) GetEventsHeads(ctx context.Context, scope DeploymentContext, readerHeight uint64) (indexed, finalized *CanonicalBlock, err error) {
	target, status, err := c.eventsBound(ctx, scope, readerHeight)
	if err != nil || target == nil {
		return nil, nil, err
	}
	// No confirmation-depth heuristic. The native tag must independently
	// authenticate the RPC claim, even when its height is ahead of the index.
	if status.Finality == nil || status.Finality.Finalized.Status != FinalityAvailable {
		return target, nil, nil
	}
	claim := status.Finality.Finalized.Block
	native := readFinalityHead(ctx, c.provider, FinalityFinalized)
	if native.Status != FinalityAvailable || native.Block == nil || native.Block.Number < claim.Number {
		return target, nil, ctx.Err()
	}
	if *native.Block != *claim {
		if _, err = c.canonical(ctx, *claim); err != nil {
			return target, nil, ctx.Err()
		}
	}
	if claim.Number >= target.Number {
		if claim.Number == target.Number && *claim != *target {
			return nil, nil, errors.New("compact finality conflicts with index")
		}
		return target, target, nil
	}
	return target, claim, nil
}

// GetEventMembership checks an owned compact delivery at a covered height.
// A newer index tip may lie beyond the local provider. The same independent
// canonical, root-history and Merkle path checks apply at the supplied block.
func (c *ProtocolRpcClient) GetEventMembership(ctx context.Context, scope DeploymentContext, input MembershipInput, block CanonicalBlock) (Membership, error) {
	paths, err := c.GetEventMemberships(ctx, scope, []MembershipInput{input}, block, block.Number)
	if err != nil {
		return Membership{}, err
	}
	return paths[0], nil
}
