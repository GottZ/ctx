package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/pgxdb"
)

// The floor of a write (issue #750): SensitivityWrite.Floor for an upsert,
// UpdateBlockData.SensitivityFloor for an update by id. It raises the block to
// the level its text was written at, never lowers it, and every form of the
// write (a new block, one that is there, an update) takes the rule from here.

// sensFloor is a level a write must not leave a block below: the level s
// names, credentials for a name that is none, and "" for no floor. Public
// holds nothing up, so it is none.
func sensFloor(s backends.Sensitivity) backends.Sensitivity {
	switch {
	case s == "" || s == backends.SensPublic:
		return ""
	case !backends.ValidSensitivity(s):
		return backends.SensCredentials
	}
	return s
}

// floorDecides says whether floor (a sensFloor) takes the place of a level and
// its source: the level is lower, or it is as high by default only, which the
// LLM audit could still take back.
func floorDecides(floor, level backends.Sensitivity, source string) bool {
	return floor != "" && (floor.Rank() > level.Rank() || floor.Rank() == level.Rank() && source == "default")
}

// floorDecidesSQL is floorDecides over the row of context_blocks a statement
// writes.
func floorDecidesSQL(floor backends.Sensitivity) string {
	rank := sensRankSQL("context_blocks.sensitivity")
	return fmt.Sprintf("(%s < %d OR (%s = %d AND context_blocks.sensitivity_source = 'default'))", rank, floor.Rank(), rank, floor.Rank())
}

// floorAssignments raise the row to floor (a sensFloor); none for no floor. The
// level is a literal, one of the names sensFloor lets through.
func floorAssignments(floor backends.Sensitivity) []updateAssignment {
	if floor == "" {
		return nil
	}
	decides := floorDecidesSQL(floor)
	return []updateAssignment{
		{"sensitivity", fmt.Sprintf("CASE WHEN %s THEN '%s' ELSE context_blocks.sensitivity END", decides, floor)},
		{"sensitivity_source", fmt.Sprintf("CASE WHEN %s THEN 'derived' ELSE context_blocks.sensitivity_source END", decides)},
	}
}

// inserted is the level and the source a new block takes. An empty Value
// leaves both to the columns' defaults, and that level is credentials.
func (sens SensitivityWrite) inserted() (value backends.Sensitivity, source string) {
	_, _, source = sensConflict(sens)
	if floor := sensFloor(sens.Floor); sens.Value != "" && floorDecides(floor, sens.Value, source) {
		return floor, "derived"
	}
	return sens.Value, source
}

// floorOver is Floor where it decides the level of a block that is there, ""
// where Value does: a Value that applies there (sensConflict) and is no lower.
func (sens SensitivityWrite) floorOver() backends.Sensitivity {
	floor := sensFloor(sens.Floor)
	if applies, _, _ := sensConflict(sens); applies && floor != "" && floor.Rank() <= sens.Value.Rank() {
		return ""
	}
	return floor
}

// heldSQL is the arm of the source's CASE for a row whose level the write's own
// intent leaves as it is: Floor holds a level that stands by default only. ""
// without a Floor.
func (sens SensitivityWrite) heldSQL() string {
	if floor := sensFloor(sens.Floor); floor != "" {
		return fmt.Sprintf("WHEN %s THEN 'derived' ", floorDecidesSQL(floor))
	}
	return ""
}

// OwnLevel is the level an upsert with sens leaves the block at without
// sens.Floor: a new one for stored "", else the one that is there at stored.
func (sens SensitivityWrite) OwnLevel(stored backends.Sensitivity) backends.Sensitivity {
	if stored == "" {
		return backends.MaxSensitivity(sens.Value)
	}
	if applies, _, _ := sensConflict(sens); applies {
		return backends.MaxSensitivity(stored, sens.Value)
	}
	return stored
}

// LiveBlockLevel is the stored level of the active block of an identity, ""
// when there is none.
func LiveBlockLevel(ctx context.Context, q pgxdb.Rower, category, title, scope string) (backends.Sensitivity, error) {
	var level backends.Sensitivity
	err := q.QueryRow(ctx, `SELECT sensitivity FROM context_blocks WHERE `+LiveIdentitySQL("$1", "$2", "$3"), category, title, scope).Scan(&level)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("store: live block level: %w", err)
	}
	return level, nil
}
