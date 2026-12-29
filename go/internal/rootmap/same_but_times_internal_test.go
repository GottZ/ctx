package rootmap

import (
	"testing"
	"time"
)

// TestSameButTimes: a stored map is left alone when nothing but the times of
// the partition moved (issue #369), and written on every other difference,
// also on one that is a time in a line of its own or the first time a map
// names.
func TestSameButTimes(t *testing.T) {
	at := func(hour int) *time.Time {
		v := time.Date(2026, 12, 21, hour, 41, 7, 0, time.UTC)
		return &v
	}
	base := func(lang, skip string) Input {
		return Input{
			Scope: "private", Language: lang, BudgetBytes: 4096, FooterReserveBytes: 512, SmallClusterMax: 2,
			Rows: []Row{{
				StableID: "019fd1a2-4c7b-7e11-9a30-2f6b81c40d55", Label: "Import vom 2026-12-21T04:41Z", LabelSource: "llm", Size: 7,
				TopCats: []string{"learnings"}, CatCounts: []int{7}, ReprID: "019c3269-7427-75ef-ae61-12a9dae82098", ScopeMix: []string{"private"},
			}},
			Coverage:  Coverage{ClusterTotal: 1, ClusteredBlocks: 7, CandidateBlocks: 7, ActiveBlocks: 9, ActiveKnown: true},
			Freshness: Freshness{ComputedAt: at(4), LastAttemptAt: at(4), SkipReason: skip, ClusterN: 1, CandidateN: 7, Interval: 6 * time.Hour, TenantCount: 1},
		}
	}
	later := func(in *Input) { in.Freshness.ComputedAt, in.Freshness.LastAttemptAt = at(10), at(10) }
	for _, tc := range []struct {
		name  string
		old   func(*Input) // what the stored map was rendered from, against base
		new   func(*Input)
		skip  string
		same  bool
		empty bool
	}{
		{name: "both times moved", new: later, same: true},
		{name: "a frozen partition, one more attempt", skip: "node-cap", new: func(in *Input) { in.Freshness.LastAttemptAt = at(10) }, same: true},
		{name: "a map without a topic", empty: true, new: later, same: true},
		{name: "never built, one more attempt", skip: "timeout",
			old: func(in *Input) { in.Freshness.ComputedAt = nil },
			new: func(in *Input) { in.Freshness.ComputedAt, in.Freshness.LastAttemptAt = nil, at(10) }, same: true},
		{name: "a time in a label", new: func(in *Input) { later(in); in.Rows[0].Label = "Import vom 2026-12-21T10:41Z" }},
		{name: "one block more", new: func(in *Input) { later(in); in.Coverage.ActiveBlocks++ }},
		{name: "the freeze ended", old: func(in *Input) { in.Freshness.SkipReason = "node-cap" }, new: later},
		{name: "the first successful build", old: func(in *Input) { in.Freshness.ComputedAt = nil }, new: later},
		{name: "the build is gone", new: func(in *Input) { in.Freshness.ComputedAt = nil }},
		{name: "the first attempt on record", old: func(in *Input) { in.Freshness.LastAttemptAt = nil }, new: later},
		{name: "another language", new: func(in *Input) { later(in); in.Language = "fr" }},
	} {
		for _, lang := range []string{"de", "en"} {
			if lang == "en" && tc.name == "another language" {
				continue // French renders the English table
			}
			old, now := base(lang, tc.skip), base(lang, tc.skip)
			if tc.empty {
				for _, in := range []*Input{&old, &now} {
					in.Rows, in.Coverage.ClusterTotal, in.Coverage.ClusteredBlocks, in.Freshness.ClusterN = nil, 0, 0, 0
				}
			}
			if tc.old != nil {
				tc.old(&old)
			}
			tc.new(&now)
			stored, err := Render(old)
			if err != nil {
				t.Fatalf("%s (%s): %v", tc.name, lang, err)
			}
			if rendered, err := Render(now); err != nil || rendered.Text == stored.Text {
				t.Fatalf("%s (%s): the two texts are the same (%v), nothing is measured", tc.name, lang, err)
			}
			if got := sameButTimes(now, stored.Text); got != tc.same {
				t.Errorf("%s (%s): sameButTimes = %v, want %v, stored text:\n%s", tc.name, lang, got, tc.same, stored.Text)
			}
		}
	}
}
