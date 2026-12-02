package forge

import (
	"cmp"
	"slices"
	"strings"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// defaultBranchPRs is how many pull requests of a branch a list with
// all_prs gives when it names no max; maxBranchPRs is the most it gives.
const (
	defaultBranchPRs = 10
	maxBranchPRs     = 50
)

// branchPRList is the pull requests of a branch as a list with all_prs
// gives them: primary, the one picked for the branch, first; then the
// other open ones, the drafts, and the merged or closed ones, each the most
// recently active first; each once, and at most max of them (defaultBranchPRs
// when <= 0).
func branchPRList(primary *protocol.ForgeItem, linked []*protocol.ForgeItem, max int64) []*protocol.ForgeItem {
	if primary == nil {
		return nil
	}
	if max <= 0 {
		max = defaultBranchPRs
	}
	limit := int(min(max, maxBranchPRs))
	out := []*protocol.ForgeItem{primary}
	seen := map[int64]bool{primary.GetNumber(): true}
	var rest []*protocol.ForgeItem
	for _, it := range linked {
		if it == nil || seen[it.GetNumber()] {
			continue
		}
		seen[it.GetNumber()] = true
		rest = append(rest, it)
	}
	slices.SortStableFunc(rest, func(a, b *protocol.ForgeItem) int {
		if c := cmp.Compare(branchPRRank(a), branchPRRank(b)); c != 0 {
			return c
		}
		return protocol.TimeOf(b.GetUpdated()).Compare(protocol.TimeOf(a.GetUpdated()))
	})
	out = append(out, rest...)
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

// branchPRRank orders a branch's pull requests: open ones, then drafts,
// then the merged or closed.
func branchPRRank(it *protocol.ForgeItem) int {
	switch {
	case !strings.EqualFold(it.GetState(), "OPEN"):
		return 2
	case it.GetDraft():
		return 1
	}
	return 0
}
