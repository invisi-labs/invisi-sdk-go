package rpc

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"

	"github.com/ethereum/go-ethereum/common"
)

// Uniqueness spans the whole request, including already delivered pages.
// Only an unfinished block needs a cumulative reassembly budget.
type eventScanState struct {
	transactions map[common.Hash]bool
	heights      map[common.Hash]uint64
	buffered     int
}

func newEventScanState() *eventScanState {
	return &eventScanState{transactions: map[common.Hash]bool{}, heights: map[common.Hash]uint64{}}
}

// A fragment can share its block hash with its siblings and the coverage
// anchor, but a hash cannot describe two different heights.
func (s *eventScanState) bindHeight(hash common.Hash, height uint64) error {
	if prev, ok := s.heights[hash]; ok && prev != height {
		return errors.New("compact block hash reused at another height")
	}
	s.heights[hash] = height
	return nil
}

func (s *eventScanState) checkRemaining(blocks []EventBlock, encodedBytes int) error {
	for _, b := range blocks {
		if b.Part+1 == b.Parts {
			s.buffered = 0
		}
	}
	if len(blocks) > 0 {
		last := blocks[len(blocks)-1]
		if last.Part+1 < last.Parts {
			s.buffered += encodedBytes
			if s.buffered > 64<<20 {
				return errors.New("compact block exceeds reassembly limit")
			}
		}
	}
	return nil
}

// An unusable cursor and an end hash mismatch share the same RPC error.
// Only a continuation is restartable. Verify the highest delivered anchor
// before starting a new request for the remaining gap.
const maxEventRestarts = 2

func canRestartEvents(err error) bool {
	var remote *ProtocolRpcError
	if !errors.As(err, &remote) || remote.Code != -32102 {
		return false
	}
	// v1.4.0 does not distinguish invalid cursors from anchor mismatches.
	if len(remote.Data) == 0 || string(remote.Data) == "null" {
		return true
	}
	var data struct {
		Reason string `json:"reason"`
	}
	return json.Unmarshal(remote.Data, &data) == nil && data.Reason == "CURSOR_INVALID"
}

func (c *ProtocolRpcClient) resumeEvents(ctx context.Context, scope DeploymentContext, q EventsRequest, anchor *EventsCoverage, next uint64, pending *EventBlock) (EventsRequest, error) {
	if anchor != nil {
		_, err := c.GetEvents(ctx, scope, EventsRequest{
			FromBlock: anchor.Through, ToBlock: anchor.Through, BlockHash: &anchor.EndHash, Direction: q.Direction,
		})
		if err != nil {
			return EventsRequest{}, err
		}
	}
	q.Cursor = ""
	if q.Direction == "forward" {
		q.FromBlock = next // Keep the original upper hash, if specified.
	} else {
		// The old endpoint is above the gap and has already been rechecked.
		q.ToBlock = next
		q.BlockHash = nil
		if pending != nil {
			hash := pending.Hash
			q.BlockHash = &hash
		}
	}
	return q, nil
}

// ScanEvents visits verified, contiguous public index pages in scan order,
// buffering incomplete heights across opaque cursors. A healthy index below
// FromBlock yields no calls. Automatic endpoints can leave a suffix pending.
// The caller must check chain anchors and persist only processed coverage.
func (c *ProtocolRpcClient) ScanEvents(ctx context.Context, scope DeploymentContext, q EventsRequest, visit func(EventsBatch) error) error {
	if visit == nil || q.Cursor != "" {
		return errors.New("compact scan requires a visitor and a fresh request")
	}
	if q.BlockHash != nil {
		hash := *q.BlockHash
		q.BlockHash = &hash
	}
	forward := q.Direction == "forward"
	next := q.FromBlock
	if !forward {
		next = q.ToBlock
	}
	var pending *EventBlock
	var previous, anchor *EventsCoverage
	var replayHash common.Hash
	restarts := 0
	var parent common.Hash
	scan := newEventScanState()
	seen := map[[32]byte]bool{}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		page, err := c.getEvents(ctx, scope, q, scan)
		if err != nil {
			if q.Cursor == "" || restarts >= maxEventRestarts || !canRestartEvents(err) {
				return err
			}
			restarts++
			q, err = c.resumeEvents(ctx, scope, q, anchor, next, pending)
			if err != nil {
				return err
			}
			// Retain duplicate detection for all delivered transactions. Only
			// the unfinished block must be fetched again, starting at part 0.
			if pending != nil {
				replayHash = pending.Hash
				for _, tx := range pending.Transactions {
					delete(scan.transactions, tx.TxHash)
				}
				pending = nil
				scan.buffered = 0
			}
			clear(seen)
			continue
		}
		if replayHash != (common.Hash{}) {
			if len(page.Blocks) == 0 || page.Blocks[0].Height != next || page.Blocks[0].Hash != replayHash {
				return errors.New("compact replay lost unfinished block")
			}
			replayHash = common.Hash{}
		}
		if page.NextCursor != nil {
			cursor := sha256.Sum256([]byte(*page.NextCursor))
			if seen[cursor] {
				return errors.New("repeated compact cursor")
			}
			seen[cursor] = true
		}
		cover := page.Covered
		if cover == nil && page.NextCursor == nil {
			if restarts > 0 {
				return errors.New("compact recovery did not reach pending range")
			}
			return nil
		}
		if !forward && q.Cursor == "" && q.BlockHash == nil && restarts == 0 {
			if cover != nil {
				next = cover.Through
			} else {
				next = page.Blocks[0].Height
			}
		}
		if cover == nil {
			if page.Blocks[0].Height != next {
				return errors.New("unexpected compact partial height")
			}
		} else if (forward && cover.From != next) || (!forward && cover.Through != next) ||
			(!forward && parent != (common.Hash{}) && parent != cover.EndHash) {
			return errors.New("discontinuous compact coverage")
		}
		if pending != nil {
			if len(page.Blocks) == 0 || page.Blocks[0].Height != pending.Height {
				return errors.New("missing compact continuation")
			}
		} else if len(page.Blocks) > 0 && page.Blocks[0].Part != 0 {
			return errors.New("orphan compact continuation")
		}
		var blocks []EventBlock
		for _, b := range page.Blocks {
			if forward && previous != nil && b.Height == previous.Through+1 && b.ParentHash != previous.EndHash {
				return errors.New("compact parent mismatch across pages")
			}
			if pending != nil {
				if err := eventOrder(*pending, b, forward); err != nil {
					return err
				}
				b.Transactions = append(pending.Transactions, b.Transactions...)
				pending = nil
			}
			if b.Part+1 < b.Parts {
				pending = &b
				continue
			}
			b.Part = 0
			blocks = append(blocks, b)
		}
		if cover != nil {
			previous = cover
			if forward || anchor == nil {
				anchor = cover
			}
			parent = common.Hash{}
			if forward {
				next = cover.Through + 1
			} else if cover.From > 0 {
				next = cover.From - 1
				if len(blocks) > 0 && blocks[len(blocks)-1].Height == cover.From {
					parent = blocks[len(blocks)-1].ParentHash
				}
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := visit(EventsBatch{Covered: *cover, Blocks: blocks}); err != nil {
				return err
			}
		}
		if page.NextCursor == nil {
			return ctx.Err()
		}
		q.Cursor = *page.NextCursor
	}
}
