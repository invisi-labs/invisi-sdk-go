package session

import (
	"slices"
	"testing"

	protocolrpc "github.com/invisi-labs/invisi-sdk-go/rpc"
)

func TestCompactProgressWindows(t *testing.T) {
	block := func(n uint64) *protocolrpc.CanonicalBlock {
		b := &protocolrpc.CanonicalBlock{Number: n}
		b.Hash[31] = byte(n)
		return b
	}
	for _, h := range []uint64{109, 1099, 1000100, 6000100} {
		newest := max(h, 1000099) - 999999
		cases := []struct {
			covered  []BlockRange
			boundary uint64
			order    []SuggestedScanRange
		}{
			{nil, newest, []SuggestedScanRange{{BlockRange{100, h}, "backward"}}},
			{[]BlockRange{{100, 100}}, 101, []SuggestedScanRange{{BlockRange{101, h}, "forward"}}},
			{[]BlockRange{{100, 102}, {h, h}}, max(103, newest-1), []SuggestedScanRange{{BlockRange{103, h - 1}, "backward"}}},
			{[]BlockRange{{h, h}}, max(100, newest-1), []SuggestedScanRange{{BlockRange{100, h - 1}, "backward"}}},
			{[]BlockRange{{100, h}}, h + 1, nil},
			{[]BlockRange{{100, 105}, {107, 108}}, 109, []SuggestedScanRange{{BlockRange{109, h}, "forward"}, {BlockRange{106, 106}, "backward"}}},
			{[]BlockRange{{100, 104}, {106, h}}, 105, []SuggestedScanRange{{BlockRange{105, 105}, "backward"}}},
			{[]BlockRange{{103, h}}, 100, []SuggestedScanRange{{BlockRange{100, 102}, "backward"}}},
		}
		for _, tc := range cases {
			for _, rebuild := range []bool{false, true} {
				for _, saved := range []uint64{0, 106} {
					v := emptyState()
					v.Scan.Compact, v.Scan.RecoveryBoundary, v.Invalidated = true, saved, rebuild
					for _, r := range tc.covered {
						v.Scan.Coverage = append(v.Scan.Coverage, CoverageRange{FromBlock: r.FromBlock, Block: *block(r.ToBlock)})
						if r.FromBlock == 100 {
							v.DiscoveryThrough = block(r.ToBlock)
						}
					}
					s := BuildScanStatus(100, v, PublicHistoryState{IndexedHead: block(h), KnownHead: block(h + 20)})
					boundary, order := tc.boundary, tc.order
					if rebuild {
						boundary, order = newest, cases[0].order
					} else if saved != 0 {
						boundary = saved
					}
					if s.RecoveryBoundary != boundary || !slices.Equal(s.SuggestedScanRanges, order) || s.IsSynced != (len(order) == 0) {
						t.Fatalf("head=%d covered=%v rebuild=%t saved=%d: got boundary %d order %v synced=%t, want %d %v", h, tc.covered, rebuild, saved, s.RecoveryBoundary, s.SuggestedScanRanges, s.IsSynced, boundary, order)
					}
					p := s.Progress
					if p.Recent.TotalBlocks+p.Recovery.TotalBlocks != h-99 || p.Recent.ScannedBlocks+p.Recovery.ScannedBlocks != p.Overall.ScannedBlocks {
						t.Fatalf("inconsistent compact progress: %+v", p)
					}
				}
			}
		}
	}
}

func TestCompactProgressFromGenesis(t *testing.T) {
	v := emptyState()
	v.Scan.Compact = true
	v.DiscoveryThrough = &protocolrpc.CanonicalBlock{Number: 8}
	p := BuildScanStatus(0, v, PublicHistoryState{IndexedHead: v.DiscoveryThrough}).Progress
	if p.Recent.ScannedBlocks != 9 || p.Recovery.TotalBlocks != 0 || p.Recovery.ToBlock != 0 {
		t.Fatalf("wrong genesis progress: %+v", p)
	}
}
