package forge

import (
	"testing"

	"github.com/GottZ/ctx/internal/store"
)

func TestJudgeRepository(t *testing.T) {
	const a, b = "71 2020", "72 2024"
	rec := func(target, id, was string) *store.ForgeRepository {
		return &store.ForgeRepository{Target: target, ID: id, Was: was}
	}
	for _, c := range []struct {
		name           string
		built          *store.ForgeRepository
		target, id     string
		synced, drafts bool
		want           repositoryVerdict
	}{
		{"no record", nil, "A", a, true, true, repositoryRecorded},
		{"the recorded one", rec("A", a, ""), "A", a, true, true, repositoryStands},
		{"renamed", rec("A", a, ""), "M", a, true, true, repositoryRecorded},
		{"another one under the name", rec("A", a, ""), "A", b, true, false, repositoryStops},
		{"another one under the name, drafts only", rec("A", a, ""), "A", b, false, true, repositoryStops},
		{"another one under the name, nothing at stake", rec("A", a, ""), "A", b, false, false, repositoryStarts},
		{"no identity any more", rec("A", a, ""), "A", "", true, false, repositoryStops},
		{"another target", rec("A", a, ""), "B", b, true, false, repositoryStops},
		{"another target without an identity", rec("A", a, ""), "B", "", true, false, repositoryStops},
		{"another target, drafts only", rec("A", a, ""), "B", b, false, true, repositoryStarts},
		{"another target, the first without an identity", rec("A", "", ""), "B", b, true, false, repositoryStops},
		{"a target nothing tells", rec("", "", ""), "B", b, true, false, repositoryStops},
		{"kept, before a sync", rec("B", "", a), "B", b, true, false, repositoryRecorded},
		{"kept, then back", rec("B", "", a), "A", a, true, false, repositoryRecorded},
		{"kept, then a third one", rec("B", "", a), "C", "73 2025", true, false, repositoryStops},
		{"still without an identity", rec("A", "", ""), "A", "", true, false, repositoryStands},
		{"still without one, a way back", rec("A", "", ""), "A", "", false, false, repositoryRecorded},
		{"its first identity", rec("A", "", ""), "A", a, true, false, repositoryRecorded},
	} {
		if got := judgeRepository(c.built, store.ForgeRepository{Target: c.target, ID: c.id}, c.synced, c.drafts); got != c.want {
			t.Errorf("%s: %d, want %d", c.name, got, c.want)
		}
	}
}
