package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

var (
	// ErrPlanNotFound reports a plan outside the session's visibility.
	ErrPlanNotFound = errors.New("plan not found")
	// ErrPlanReadOnly reports an attempt to edit an inherited parent plan.
	ErrPlanReadOnly = errors.New("plan is read-only")
	// ErrPlanRevisionConflict reports a stale plan revision.
	ErrPlanRevisionConflict = errors.New("plan revision conflict")
	// ErrPlanNameConflict reports a duplicate plan name in one session.
	ErrPlanNameConflict = errors.New("plan name already exists")
)

// PlanSummary is the list view of a plan.
type PlanSummary struct {
	ID          int64
	SessionID   string
	Type        string
	Name        string
	Title       string
	Description string
	Revision    int64
	CreatedAt   time.Time
	UpdatedAt   time.Time
	Inherited   bool
}

// PlanRecord is a plan with its stored JSON data.
type PlanRecord struct {
	PlanSummary
	Data []byte
}

// PlanCreate is validated plan data ready to persist.
type PlanCreate struct {
	Type        string
	Name        string
	Title       string
	Description string
	Data        []byte
}

// PlanUpdate is validated plan data ready to replace a revision.
type PlanUpdate struct {
	Name        string
	Title       string
	Description string
	Data        []byte
}

type rowScanner interface {
	Scan(dest ...any) error
}

const planSummaryColumnsWithAlias = `p.id, p.session_id, p.type, p.name, p.title, p.description,
	p.revision, p.created_at, p.updated_at, p.session_id <> $1 AS inherited`

func scanPlanSummary(row rowScanner) (PlanSummary, error) {
	var summary PlanSummary
	err := row.Scan(
		&summary.ID, &summary.SessionID, &summary.Type, &summary.Name,
		&summary.Title, &summary.Description, &summary.Revision,
		&summary.CreatedAt, &summary.UpdatedAt, &summary.Inherited,
	)
	return summary, err
}

// CreatePlan inserts a plan and auto-renames its session when the name is not
// user-dirty. It returns the created summary and whether the session was renamed.
func (s *Store) CreatePlan(ctx context.Context, sessionID string, input PlanCreate) (PlanSummary, bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return PlanSummary{}, false, fmt.Errorf("create plan: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	row := tx.QueryRow(ctx,
		`INSERT INTO plans (session_id, type, name, title, description, data)
		 VALUES ($1, $2, $3, $4, $5, $6::jsonb)
		 RETURNING id, session_id, type, name, title, description, revision,
		           created_at, updated_at, false AS inherited`,
		sessionID, input.Type, input.Name, input.Title, input.Description, input.Data,
	)
	summary, err := scanPlanSummary(row)
	if err != nil {
		if isPlanNameConflict(err) {
			return PlanSummary{}, false, ErrPlanNameConflict
		}
		return PlanSummary{}, false, fmt.Errorf("create plan: %w", err)
	}

	renamed := false
	if input.Title != "" {
		tag, err := tx.Exec(ctx,
			`UPDATE sessions
			    SET name = $2
			  WHERE id = $1 AND name_dirty = false`,
			sessionID, input.Title,
		)
		if err != nil {
			return PlanSummary{}, false, fmt.Errorf("rename session for plan: %w", err)
		}
		renamed = tag.RowsAffected() > 0
	}

	if err := tx.Commit(ctx); err != nil {
		return PlanSummary{}, false, fmt.Errorf("create plan: %w", err)
	}
	return summary, renamed, nil
}

// ListPlans returns the session's own plans and its direct parent's plans.
func (s *Store) ListPlans(ctx context.Context, sessionID string) ([]PlanSummary, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+planSummaryColumnsWithAlias+`
		   FROM plans p
		  WHERE p.session_id = $1
		     OR p.session_id = (SELECT s.parent_session_id FROM sessions s WHERE s.id = $1)
		  ORDER BY (p.session_id = $1) DESC, p.updated_at DESC, p.id DESC`,
		sessionID,
	)
	if err != nil {
		return nil, fmt.Errorf("list plans: %w", err)
	}
	defer rows.Close()

	var plans []PlanSummary
	for rows.Next() {
		summary, err := scanPlanSummary(rows)
		if err != nil {
			return nil, fmt.Errorf("scan plan: %w", err)
		}
		plans = append(plans, summary)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list plans: %w", err)
	}
	return plans, nil
}

// ReadPlan returns one visible plan and its stored JSON data.
func (s *Store) ReadPlan(ctx context.Context, sessionID string, planID int64) (PlanRecord, error) {
	row := s.pool.QueryRow(ctx,
		`SELECT `+planSummaryColumnsWithAlias+`, p.data
		   FROM plans p
		  WHERE p.id = $2
		    AND (p.session_id = $1
		         OR p.session_id = (SELECT s.parent_session_id FROM sessions s WHERE s.id = $1))`,
		sessionID, planID,
	)
	var record PlanRecord
	err := row.Scan(
		&record.ID, &record.SessionID, &record.Type, &record.Name,
		&record.Title, &record.Description, &record.Revision,
		&record.CreatedAt, &record.UpdatedAt, &record.Inherited,
		&record.Data,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return PlanRecord{}, ErrPlanNotFound
	}
	if err != nil {
		return PlanRecord{}, fmt.Errorf("read plan: %w", err)
	}
	return record, nil
}

// UpdatePlan replaces one own-session plan when the expected revision matches.
func (s *Store) UpdatePlan(ctx context.Context, sessionID string, planID, revision int64, input PlanUpdate) (PlanSummary, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return PlanSummary{}, fmt.Errorf("update plan: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var owner string
	var currentRevision int64
	if err := tx.QueryRow(ctx,
		`SELECT session_id, revision FROM plans WHERE id = $1 FOR UPDATE`,
		planID,
	).Scan(&owner, &currentRevision); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return PlanSummary{}, ErrPlanNotFound
		}
		return PlanSummary{}, fmt.Errorf("lock plan: %w", err)
	}
	if owner != sessionID {
		var inherited bool
		if err := tx.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM sessions WHERE id = $1 AND parent_session_id = $2)`,
			sessionID, owner,
		).Scan(&inherited); err != nil {
			return PlanSummary{}, fmt.Errorf("check plan visibility: %w", err)
		}
		if inherited {
			return PlanSummary{}, ErrPlanReadOnly
		}
		return PlanSummary{}, ErrPlanNotFound
	}
	if currentRevision != revision {
		return PlanSummary{}, ErrPlanRevisionConflict
	}

	row := tx.QueryRow(ctx,
		`UPDATE plans
		    SET name = $2,
		        title = $3,
		        description = $4,
		        data = $5::jsonb,
		        revision = revision + 1,
		        updated_at = now()
		  WHERE id = $1 AND revision = $6
		 RETURNING id, session_id, type, name, title, description, revision,
		           created_at, updated_at, false AS inherited`,
		planID, input.Name, input.Title, input.Description, input.Data, revision,
	)
	summary, err := scanPlanSummary(row)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return PlanSummary{}, ErrPlanRevisionConflict
		}
		if isPlanNameConflict(err) {
			return PlanSummary{}, ErrPlanNameConflict
		}
		return PlanSummary{}, fmt.Errorf("update plan: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return PlanSummary{}, fmt.Errorf("update plan: %w", err)
	}
	return summary, nil
}

func isPlanNameConflict(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}
