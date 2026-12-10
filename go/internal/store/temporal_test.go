package store

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestExpandDimensions(t *testing.T) {
	// 2026-03-29 14:30 UTC — Sunday, ISO week 13, Q1, day 29, day-of-year 88, hour 14
	d := time.Date(2026, 3, 29, 14, 30, 0, 0, time.UTC)
	dims := ExpandDimensions(d)

	if len(dims) != 8 {
		t.Fatalf("expected 8 dimensions, got %d", len(dims))
	}

	expected := map[string]string{
		"year":     "2026",
		"month":    "3",
		"week":     "13",
		"weekday":  "7", // Sunday = ISO 7
		"quarter":  "1",
		"monthday": "29",
		"seasonal": "88", // 31 (Jan) + 28 (Feb 2026 non-leap) + 29 (Mar) = 88
		"daily":    "14",
	}

	for _, dim := range dims {
		want, ok := expected[dim.Dimension]
		if !ok {
			t.Errorf("unexpected dimension %q", dim.Dimension)
			continue
		}
		if dim.Value != want {
			t.Errorf("dimension %q: got %q, want %q", dim.Dimension, dim.Value, want)
		}
		if !dim.SourceTime.Equal(d) {
			t.Errorf("dimension %q: source time mismatch", dim.Dimension)
		}
		delete(expected, dim.Dimension)
	}

	for dim := range expected {
		t.Errorf("missing dimension %q", dim)
	}
}

func TestExpandDimensions_Weekday(t *testing.T) {
	// Verify ISO weekday mapping for all 7 days
	tests := []struct {
		date    time.Time
		isoDay  string
		dayName string
	}{
		{time.Date(2026, 3, 23, 0, 0, 0, 0, time.UTC), "1", "Monday"},
		{time.Date(2026, 3, 24, 0, 0, 0, 0, time.UTC), "2", "Tuesday"},
		{time.Date(2026, 3, 25, 0, 0, 0, 0, time.UTC), "3", "Wednesday"},
		{time.Date(2026, 3, 26, 0, 0, 0, 0, time.UTC), "4", "Thursday"},
		{time.Date(2026, 3, 27, 0, 0, 0, 0, time.UTC), "5", "Friday"},
		{time.Date(2026, 3, 28, 0, 0, 0, 0, time.UTC), "6", "Saturday"},
		{time.Date(2026, 3, 29, 0, 0, 0, 0, time.UTC), "7", "Sunday"},
	}

	for _, tt := range tests {
		dims := ExpandDimensions(tt.date)
		var weekdayDim *TemporalDimension
		for i := range dims {
			if dims[i].Dimension == "weekday" {
				weekdayDim = &dims[i]
				break
			}
		}
		if weekdayDim == nil {
			t.Errorf("%s: weekday dimension not found", tt.dayName)
			continue
		}
		if weekdayDim.Value != tt.isoDay {
			t.Errorf("%s: got ISO weekday %s, want %s", tt.dayName, weekdayDim.Value, tt.isoDay)
		}
	}
}

func TestExpandDimensions_Quarter(t *testing.T) {
	tests := []struct {
		month   time.Month
		quarter string
	}{
		{time.January, "1"},
		{time.March, "1"},
		{time.April, "2"},
		{time.June, "2"},
		{time.July, "3"},
		{time.September, "3"},
		{time.October, "4"},
		{time.December, "4"},
	}

	for _, tt := range tests {
		d := time.Date(2026, tt.month, 15, 0, 0, 0, 0, time.UTC)
		dims := ExpandDimensions(d)
		var quarterDim *TemporalDimension
		for i := range dims {
			if dims[i].Dimension == "quarter" {
				quarterDim = &dims[i]
				break
			}
		}
		if quarterDim == nil {
			t.Fatalf("month %d: quarter dimension not found", tt.month)
		}
		if quarterDim.Value != tt.quarter {
			t.Errorf("month %d: got quarter %s, want %s", tt.month, quarterDim.Value, tt.quarter)
		}
	}
}

// temporalBatchRows are the rows the insert of a BuildTemporalBatch batch
// writes, "dimension=value@source_time" in array order, and the batch's
// statement count (issue #451: the DELETE and one insert of all rows).
func temporalBatchRows(t *testing.T, blockID string, times []time.Time, links ...[]string) ([]string, int) {
	t.Helper()
	batch, count := BuildTemporalBatch(blockID, times, links...)
	if q := batch.QueuedQueries[0]; !strings.HasPrefix(q.SQL, "DELETE FROM context_temporal") || q.Arguments[0] != blockID {
		t.Fatalf("first statement %q %v, want the DELETE of the block's rows", q.SQL, q.Arguments)
	}
	if count == 1 {
		return nil, count
	}
	q := batch.QueuedQueries[1]
	if q.SQL != temporalInsertSQL || q.Arguments[0] != blockID {
		t.Fatalf("second statement %q, want temporalInsertSQL for the block", q.SQL)
	}
	dims, vals, srcs := q.Arguments[1].([]string), q.Arguments[2].([]string), q.Arguments[3].([]time.Time)
	if len(dims) != len(vals) || len(dims) != len(srcs) {
		t.Fatalf("arrays of %d, %d and %d elements", len(dims), len(vals), len(srcs))
	}
	rows := make([]string, len(dims))
	for i := range dims {
		rows[i] = dims[i] + "=" + vals[i] + "@" + srcs[i].UTC().Format(time.RFC3339)
	}
	return rows, count
}

func TestBuildTemporalBatch_EmptyDates(t *testing.T) {
	// nil and an empty slice: the sentinel row
	for _, times := range [][]time.Time{nil, {}} {
		rows, count := temporalBatchRows(t, "block-123", times)
		if count != 2 || !slices.Equal(rows, []string{"_none=@1970-01-01T00:00:00Z"}) {
			t.Fatalf("sentinel path: %d statements, rows %v, want 2 and the sentinel", count, rows)
		}
	}
}

func TestBuildTemporalBatch_WithDates(t *testing.T) {
	// One insert for any number of dates: 8 rows per date, in order.
	for _, n := range []int{1, 3, 155} {
		var dates []time.Time
		for i := range n {
			dates = append(dates, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, i))
		}
		rows, count := temporalBatchRows(t, "block-456", dates)
		if count != 2 || len(rows) != 8*n {
			t.Fatalf("%d dates: %d statements and %d rows, want 2 and %d", n, count, len(rows), 8*n)
		}
		if rows[0] != "year=2026@2026-01-01T00:00:00Z" || rows[8*n-1] != fmt.Sprintf("daily=0@%s", dates[n-1].Format(time.RFC3339)) {
			t.Fatalf("%d dates: rows start %q, end %q", n, rows[0], rows[8*n-1])
		}
	}
}

// --- Link Dimension Tests ---.

func TestBuildTemporalBatch_WithLinks(t *testing.T) {
	// 1 date (8 dims) + 2 links, all in the one insert
	dates := []time.Time{time.Date(2026, 3, 29, 0, 0, 0, 0, time.UTC)}
	rows, count := temporalBatchRows(t, "block-link", dates, []string{"Projektnotiz", "Architecture"})
	if count != 2 || len(rows) != 10 || rows[8] != "link=Projektnotiz@1970-01-01T00:00:00Z" || rows[9] != "link=Architecture@1970-01-01T00:00:00Z" {
		t.Fatalf("%d statements, rows %v", count, rows)
	}
}

func TestBuildTemporalBatch_LinksOnly(t *testing.T) {
	// 0 dates + 3 links: no sentinel
	rows, count := temporalBatchRows(t, "block-links-only", nil, []string{"A", "B", "C"})
	if count != 2 || !slices.Equal(rows, []string{"link=A@1970-01-01T00:00:00Z", "link=B@1970-01-01T00:00:00Z", "link=C@1970-01-01T00:00:00Z"}) {
		t.Fatalf("%d statements, rows %v", count, rows)
	}
}

func TestBuildTemporalBatch_EmptyLinks(t *testing.T) {
	// 0 dates + 0 links = sentinel
	rows, count := temporalBatchRows(t, "block-empty", nil, []string{})
	if count != 2 || !slices.Equal(rows, []string{"_none=@1970-01-01T00:00:00Z"}) {
		t.Fatalf("%d statements, rows %v, want the sentinel", count, rows)
	}
}

func TestBuildTemporalBatch_LinksSkipEmpty(t *testing.T) {
	// Empty strings in links are skipped; links of only empty strings write no row
	rows, count := temporalBatchRows(t, "block-skip", nil, []string{"Valid", "", "Also Valid", ""})
	if count != 2 || !slices.Equal(rows, []string{"link=Valid@1970-01-01T00:00:00Z", "link=Also Valid@1970-01-01T00:00:00Z"}) {
		t.Fatalf("%d statements, rows %v", count, rows)
	}
	if rows, count := temporalBatchRows(t, "block-skip-all", nil, []string{"", ""}); count != 1 || rows != nil {
		t.Fatalf("only empty links: %d statements, rows %v, want the DELETE alone", count, rows)
	}
}

func TestExpandDimensions_ISOWeekEdge(t *testing.T) {
	// Jan 1, 2026 is a Thursday → ISO week 1
	d := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	dims := ExpandDimensions(d)

	var weekDim *TemporalDimension
	for i := range dims {
		if dims[i].Dimension == "week" {
			weekDim = &dims[i]
			break
		}
	}
	if weekDim == nil {
		t.Fatal("week dimension not found")
	}
	if weekDim.Value != "1" {
		t.Errorf("Jan 1 2026 ISO week: got %s, want 1", weekDim.Value)
	}

	// Dec 31, 2026 is a Thursday → ISO week 53
	d2 := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	dims2 := ExpandDimensions(d2)

	var weekDim2 *TemporalDimension
	for i := range dims2 {
		if dims2[i].Dimension == "week" {
			weekDim2 = &dims2[i]
			break
		}
	}
	if weekDim2 == nil {
		t.Fatal("week dimension not found for Dec 31")
	}
	// Dec 31, 2026 is Thursday → ISO week 53 of 2026
	if weekDim2.Value != "53" {
		t.Errorf("Dec 31 2026 ISO week: got %s, want 53", weekDim2.Value)
	}
}

func TestExpandDimensions_MonthdayAndSeasonal(t *testing.T) {
	tests := []struct {
		date            time.Time
		wantMonthday    string
		wantSeasonal    string
	}{
		// First day of year
		{time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), "1", "1"},
		// Leap year Feb 29
		{time.Date(2024, 2, 29, 0, 0, 0, 0, time.UTC), "29", "60"},
		// Dec 31 non-leap
		{time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC), "31", "365"},
		// Dec 31 leap year
		{time.Date(2024, 12, 31, 0, 0, 0, 0, time.UTC), "31", "366"},
		// Christmas 2026
		{time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC), "25", "359"},
	}

	for _, tt := range tests {
		t.Run(tt.date.Format("2006-01-02"), func(t *testing.T) {
			dims := ExpandDimensions(tt.date)
			got := map[string]string{}
			for _, d := range dims {
				got[d.Dimension] = d.Value
			}
			if got["monthday"] != tt.wantMonthday {
				t.Errorf("monthday: got %q, want %q", got["monthday"], tt.wantMonthday)
			}
			if got["seasonal"] != tt.wantSeasonal {
				t.Errorf("seasonal: got %q, want %q", got["seasonal"], tt.wantSeasonal)
			}
		})
	}
}
