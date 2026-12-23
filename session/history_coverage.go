package session

import (
	"errors"
	"github.com/ethereum/go-ethereum/common"
	protocolrpc "github.com/invisi-labs/invisi-sdk-go/rpc"
	"iter"
	"sort"
)

type BlockRange struct{ FromBlock, ToBlock uint64 }
type CoverageRange struct {
	FromBlock uint64
	Block     protocolrpc.CanonicalBlock
}

func MergeCoverage(ranges []CoverageRange, input CoverageRange) ([]CoverageRange, error) {
	sorted := append(append([]CoverageRange(nil), ranges...), input)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].FromBlock < sorted[j].FromBlock })
	out := []CoverageRange{}
	anchors := map[uint64]common.Hash{}
	for _, r := range sorted {
		if r.Block.Number < r.FromBlock || r.Block.Hash == (common.Hash{}) {
			return nil, errors.New("invalid history coverage")
		}
		if h, ok := anchors[r.Block.Number]; ok && h != r.Block.Hash {
			return nil, errors.New("conflicting history coverage anchor")
		}
		anchors[r.Block.Number] = r.Block.Hash
		if len(out) == 0 {
			out = append(out, r)
			continue
		}
		p := &out[len(out)-1]
		if p.Block.Number != ^uint64(0) && r.FromBlock > p.Block.Number+1 {
			out = append(out, r)
			continue
		}
		if r.Block.Number > p.Block.Number {
			p.Block = r.Block
		}
	}
	if len(out) > 4096 {
		return nil, errors.New("history coverage too fragmented")
	}
	return out, nil
}
func MissingRanges(ranges []CoverageRange, from, to uint64) []BlockRange {
	out := []BlockRange{}
	if from > to {
		return out
	}
	cursor := from
	sorted := append([]CoverageRange(nil), ranges...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].FromBlock < sorted[j].FromBlock })
	for _, r := range sorted {
		if r.Block.Number < cursor {
			continue
		}
		if r.FromBlock > to {
			break
		}
		if r.FromBlock > cursor {
			out = append(out, BlockRange{cursor, r.FromBlock - 1})
		}
		if r.Block.Number >= to {
			return out
		}
		cursor = r.Block.Number + 1
	}
	out = append(out, BlockRange{cursor, to})
	return out
}
func FullyScannedHeight(ranges []CoverageRange, start uint64) *uint64 {
	for _, r := range ranges {
		if r.FromBlock <= start && r.Block.Number >= start {
			v := r.Block.Number
			return &v
		}
	}
	return nil
}

// historyWindows plans one request at a time. A large remote height must
// never allocate a list of windows before a first read or cancellation.
func historyWindows(ranges []CoverageRange, pages []PublicPageReference, from, to, size uint64, mode HistoryMode, forceForward bool) iter.Seq2[BlockRange, string] {
	return func(yield func(BlockRange, string) bool) {
		if from > to {
			return
		}
		if size == 0 {
			size = 100
		}
		start := from
		forward := true
		if !forceForward {
			if len(ranges) > 0 {
				var newest uint64
				for _, r := range ranges {
					newest = max(newest, r.Block.Number)
				}
				forward = newest < to
				if forward {
					start = max(from, newest+1)
				}
			} else if mode == CompactHistory {
				// A new compact account starts with the newest missing
				// window and scans its events from newest to oldest.
				forward = false
			} else {
				if to-from >= size {
					start = to - size + 1
				}
				var newest *PublicPageReference
				for i := range pages {
					p := &pages[i]
					if p.Range.FromBlock <= to && p.Range.ToBlock >= from && (newest == nil || p.Range.ToBlock > newest.Range.ToBlock) {
						newest = p
					}
				}
				if newest != nil {
					start = max(from, newest.Range.FromBlock)
				}
			}
		}
		olderTo := to
		if forward {
			for n := start; ; {
				end := n + min(size-1, to-n)
				if !yield(BlockRange{n, end}, "forward") {
					return
				}
				if end == to {
					break
				}
				n = end + 1
			}
			if start == from {
				return
			}
			olderTo = start - 1
		}
		gaps := MissingRanges(ranges, from, olderTo)
		for i := len(gaps) - 1; i >= 0; i-- {
			g := gaps[i]
			for {
				lower := g.ToBlock - min(size-1, g.ToBlock-g.FromBlock)
				if !yield(BlockRange{lower, g.ToBlock}, "backward") {
					return
				}
				if lower == g.FromBlock {
					break
				}
				g.ToBlock = lower - 1
			}
		}
	}
}

func firstHistoryWindow(ranges []CoverageRange, pages []PublicPageReference, from, to, size uint64, mode HistoryMode) (BlockRange, string, bool) {
	for q, direction := range historyWindows(ranges, pages, from, to, size, mode, false) {
		return q, direction, true
	}
	return BlockRange{}, "", false
}

func PriorityRanges(ranges []CoverageRange, from, to, size uint64) []BlockRange {
	return AccountPriorityRanges(ranges, nil, from, to, size)
}

// AccountPriorityRanges starts a new account at the newest retained public window, then catches up before backfilling.
func AccountPriorityRanges(ranges []CoverageRange, pages []PublicPageReference, from, to, size uint64) []BlockRange {
	out := []BlockRange{}
	for q := range historyWindows(ranges, pages, from, to, size, ReceiptHistory, false) {
		out = append(out, q)
	}
	return out
}
