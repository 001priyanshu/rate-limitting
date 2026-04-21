// Package repository isolates persistence. The service layer depends on the
// Repository interface, not on pgx, so we can swap the backing store or mock
// it in tests without touching business logic.
package repository

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Request struct {
	ID        uuid.UUID
	UserID    string
	Payload   json.RawMessage
	CreatedAt time.Time
}

// Repository is the persistence contract. Kept small on purpose — the service
// layer only needs these three operations.
type Repository interface {
	Insert(ctx context.Context, r Request) error
	CountByUser(ctx context.Context, userID string) (int64, error)
	CountByUserSince(ctx context.Context, userID string, since time.Time) (int64, error)
}

type PostgresRepository struct {
	pool *pgxpool.Pool
}

func NewPostgresRepository(pool *pgxpool.Pool) *PostgresRepository {
	return &PostgresRepository{pool: pool}
}

func (r *PostgresRepository) Insert(ctx context.Context, req Request) error {
	_, err := r.pool.Exec(ctx,
		`INSERT INTO requests (id, user_id, payload, created_at) VALUES ($1, $2, $3, $4)`,
		req.ID, req.UserID, []byte(req.Payload), req.CreatedAt,
	)
	return err
}

func (r *PostgresRepository) CountByUser(ctx context.Context, userID string) (int64, error) {
	var n int64
	err := r.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM requests WHERE user_id = $1`, userID,
	).Scan(&n)
	return n, err
}

func (r *PostgresRepository) CountByUserSince(ctx context.Context, userID string, since time.Time) (int64, error) {
	var n int64
	err := r.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM requests WHERE user_id = $1 AND created_at >= $2`,
		userID, since,
	).Scan(&n)
	return n, err
}
