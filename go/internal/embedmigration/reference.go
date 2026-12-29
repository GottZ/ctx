package embedmigration

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/pgvector/pgvector-go"

	"github.com/GottZ/ctx/internal/instances"
)

// The space reference of a migration (migration 211, issue #650 point 1):
// one fixed document and to_backend's vector of it, in the migration's own row
// from its insert on and never changed. Every configuration that supplies the
// migration's vectors — to_backend as an instance loaded it included — must
// land on it before it stores one (events/embed_migrate_rows.go).
//
// Before it the first vectors were stored unchecked, by whoever carried
// to_backend's name, and each process remembered on its own that it had done
// so. Two instances that both found nothing stored, one of them on an older
// snapshot of the row, could each store first vectors in a space of their own;
// when both ended before they had checked themselves against the other's,
// nothing knew of it any more, and the confirm swapped a column of two spaces.
// With the reference there are no first vectors to compare: nothing is stored
// before its configuration was held to the one vector every instance reads.

// ReferenceText is the document of a new migration's reference. It carries no
// block's content, so every row's trust admits it. A migration keeps the text
// it was created with: another one here is no change to the reference of a
// migration that runs.
const ReferenceText = "ctx re-embed migration space check: one fixed document, embedded on two rows that supply the migration's vectors, must give one vector."

// Reference is a migration's space reference.
type Reference struct {
	Text string
	Vec  []float32
}

// Cosine is the cosine of vec, a row's vector of the reference's text as the
// arm embeds a block, against the reference (SameSpace judges it).
func (r *Reference) Cosine(vec []float32) float64 {
	if len(vec) != len(r.Vec) {
		return 0
	}
	return cosine(vec, r.Vec)
}

// ErrNoReference and ErrVectorsBesideReference say that a migration's vectors
// are not all known to be in one space: the arm stores none and pauses, the
// confirm refuses, and a create does not take them over.
var (
	// ErrNoReference: a release before migration 211 created the migration.
	ErrNoReference = errors.New("the migration has no space reference: a release before migration 211 created it, and nothing shows that its first vectors come from one space")
	// ErrVectorsBesideReference: the row counts more stored vectors than the
	// arms that hold their rows to the reference counted.
	ErrVectorsBesideReference = errors.New("a ctxd of a release before migration 211 stored vectors of this migration, which nothing held to its space reference")
)

// ErrOlderArm refuses a create and a confirm beside a ctxd of a release before
// migration 211. Its arm goes on to the end of its cycle after the migration
// was aborted, and counts what it stored at that one: a purge and the next
// create in between would leave its vectors under the new migration, seen by
// nobody. While none is connected its last cycle has ended.
var ErrOlderArm = errors.New("another ctxd of a release before migration 211 is connected to this database: its re-embed arm stores vectors without holding them to the space reference — " +
	"stop it, then run this again (a session a lost host left behind ends with SELECT pg_terminate_backend(<pid>))")

// refuseOlderArms is ErrOlderArm, naming the processes.
func refuseOlderArms(ctx context.Context, q Querier) error {
	o, err := instances.ReadOthers(ctx, q)
	if err != nil {
		return fmt.Errorf("embedmigration: create: %w", err)
	}
	if old := slices.Concat(o.Older, o.BeforeReference); len(old) > 0 {
		return fmt.Errorf("embedmigration: create: %w (%s)", ErrOlderArm, strings.Join(old, "; "))
	}
	return nil
}

// ReadReference reads migration id's reference. ErrNoReference when it has
// none, ErrVectorsBesideReference when an arm that does not know the reference
// has stored vectors beside it: such an arm counts what it stored in
// migrated_count alone (ApplyCycleDelta).
func ReadReference(ctx context.Context, q Querier, id string) (*Reference, error) {
	var text *string
	var vec *pgvector.Vector
	var beside int64
	if err := q.QueryRow(ctx,
		`SELECT reference_text, reference_vector, migrated_count - referenced_count FROM context_embed_migrations WHERE id = $1::uuid`, id,
	).Scan(&text, &vec, &beside); err != nil {
		return nil, fmt.Errorf("embedmigration: read the space reference: %w", err)
	}
	if text == nil || vec == nil {
		return nil, ErrNoReference
	}
	if beside > 0 {
		return nil, fmt.Errorf("%w (%d counted)", ErrVectorsBesideReference, beside)
	}
	return &Reference{Text: *text, Vec: vec.Slice()}, nil
}

// createReference is the reference of a migration about to be created:
// to_backend's vector of ReferenceText. A migration that takes over the
// vectors an aborted one left takes over its reference (left) as well — those
// vectors were held to it —, and to_backend must land on it.
func createReference(ctx context.Context, p CreateParams, left *Reference) (*Reference, error) {
	if p.Reference == nil {
		return nil, ErrReferenceNotWired
	}
	ref := left
	if ref == nil {
		ref = &Reference{Text: ReferenceText}
	}
	vec, err := p.Reference(ctx, ref.Text)
	if err != nil {
		return nil, fmt.Errorf("embedmigration: create: to_backend %s does not embed the space reference: %w", p.ToBackend, err)
	}
	if left == nil {
		ref.Vec = vec
		return ref, nil
	}
	if c := left.Cosine(vec); !SameSpace(c) {
		return nil, fmt.Errorf("%w (%s: cosine %.5f)", ErrReuseOtherSpace, p.ToBackend, c)
	}
	return left, nil
}
