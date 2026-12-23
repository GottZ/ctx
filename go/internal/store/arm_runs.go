package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ArmRun is what context_arm_runs (migration 214, issue #838) says about the
// last run of a background arm. The zero value is an arm that never ran.
type ArmRun struct {
	Turns int64         // the turns the arm has had
	At    time.Time     // when the last run ended, or began when it did not end
	Age   time.Duration // since At, by the database's clock
}

// LastArmRun reads the last run of arm.
func LastArmRun(ctx context.Context, pool *pgxpool.Pool, arm string) (ArmRun, error) {
	var r ArmRun
	var seconds float64
	err := pool.QueryRow(ctx, `
		SELECT turns, last_run_at, EXTRACT(EPOCH FROM clock_timestamp() - last_run_at)::float8
		  FROM context_arm_runs WHERE arm = $1`, arm).Scan(&r.Turns, &r.At, &seconds)
	if errors.Is(err, pgx.ErrNoRows) {
		return ArmRun{}, nil
	}
	if err != nil {
		return ArmRun{}, fmt.Errorf("store: last run of arm %q: %w", arm, err)
	}
	r.Age = time.Duration(seconds * float64(time.Second))
	return r, nil
}

// TakeArmTurn takes the turn of arm that follows the seen last run and reports
// whether it did. Of several instances that saw the same one takes it: the others
// find the count moved. So does one that saw a run which has ended since: the
// interval counts from that end.
func TakeArmTurn(ctx context.Context, pool *pgxpool.Pool, arm string, seen ArmRun) (bool, error) {
	tag, err := pool.Exec(ctx, `
		INSERT INTO context_arm_runs AS r (arm, last_run_at, turns)
		VALUES ($1, clock_timestamp(), $2::bigint + 1)
		ON CONFLICT (arm) DO UPDATE
		   SET last_run_at = EXCLUDED.last_run_at, turns = EXCLUDED.turns
		 WHERE r.turns = $2 AND r.last_run_at = $3`, arm, seen.Turns, seen.At)
	if err != nil {
		return false, fmt.Errorf("store: taking the turn of arm %q: %w", arm, err)
	}
	return tag.RowsAffected() == 1, nil
}

// EndArmTurn notes the end of turn, from which the arm's interval counts. A turn
// another one followed is left alone.
func EndArmTurn(ctx context.Context, pool *pgxpool.Pool, arm string, turn int64) error {
	if _, err := pool.Exec(ctx, `
		UPDATE context_arm_runs SET last_run_at = clock_timestamp()
		 WHERE arm = $1 AND turns = $2`, arm, turn); err != nil {
		return fmt.Errorf("store: ending the turn of arm %q: %w", arm, err)
	}
	return nil
}
