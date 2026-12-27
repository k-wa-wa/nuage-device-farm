package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/k-wa-wa/nuage-device-farm/internal/domain"
)

// ReservationRepo は PostgreSQL 上の予約永続化実装である。
type ReservationRepo struct {
	pool *pgxpool.Pool
}

// NewReservationRepo は ReservationRepo を生成する。
func NewReservationRepo(pool *pgxpool.Pool) *ReservationRepo {
	return &ReservationRepo{pool: pool}
}

const reservationColumns = `id, device_id, reserved_by, note, mode, starts_at, ends_at, released_at, created_at`

func scanReservation(row interface{ Scan(dest ...any) error }) (domain.Reservation, error) {
	var (
		r    domain.Reservation
		mode string
	)
	err := row.Scan(
		&r.ID, &r.DeviceID, &r.ReservedBy, &r.Note,
		&mode, &r.StartsAt, &r.EndsAt, &r.ReleasedAt, &r.CreatedAt,
	)
	if err != nil {
		return domain.Reservation{}, err
	}
	r.Mode = domain.ReservationMode(mode)
	return r, nil
}

func (r *ReservationRepo) Create(ctx context.Context, res domain.Reservation) (domain.Reservation, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return domain.Reservation{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// 対象デバイス行をロックして重複予約を直列化する
	var devID string
	if err := tx.QueryRow(ctx, `SELECT id FROM devices WHERE id = $1 FOR UPDATE`, res.DeviceID).Scan(&devID); err != nil {
		return domain.Reservation{}, mapPGError(err)
	}

	rows, err := tx.Query(ctx, `
		SELECT `+reservationColumns+` FROM reservations
		WHERE device_id = $1 AND released_at IS NULL
	`, res.DeviceID)
	if err != nil {
		return domain.Reservation{}, err
	}
	for rows.Next() {
		existing, err := scanReservation(rows)
		if err != nil {
			rows.Close()
			return domain.Reservation{}, err
		}
		if existing.Overlaps(res) {
			rows.Close()
			return domain.Reservation{}, fmt.Errorf("%w: 既存の予約と時間帯が重なっている", domain.ErrConflict)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return domain.Reservation{}, err
	}

	created, err := scanReservation(tx.QueryRow(ctx, `
		INSERT INTO reservations (`+reservationColumns+`)
		VALUES ($1,$2,$3,$4,$5,$6,$7,NULL,$8)
		RETURNING `+reservationColumns,
		res.ID, res.DeviceID, res.ReservedBy, res.Note, string(res.Mode),
		res.StartsAt, res.EndsAt, res.CreatedAt,
	))
	if err != nil {
		return domain.Reservation{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Reservation{}, err
	}
	return created, nil
}

func (r *ReservationRepo) GetByID(ctx context.Context, id string) (domain.Reservation, error) {
	out, err := scanReservation(r.pool.QueryRow(ctx, `SELECT `+reservationColumns+` FROM reservations WHERE id = $1`, id))
	return out, mapPGError(err)
}

func (r *ReservationRepo) ListActiveAndUpcoming(ctx context.Context, now time.Time) ([]domain.Reservation, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT `+reservationColumns+` FROM reservations
		WHERE released_at IS NULL AND (ends_at IS NULL OR ends_at > $1)
		ORDER BY starts_at ASC, id ASC
	`, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Reservation
	for rows.Next() {
		res, err := scanReservation(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, res)
	}
	return out, rows.Err()
}

func (r *ReservationRepo) ListByDevice(ctx context.Context, deviceID string, now time.Time) ([]domain.Reservation, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT `+reservationColumns+` FROM reservations
		WHERE device_id = $1 AND released_at IS NULL AND (ends_at IS NULL OR ends_at > $2)
		ORDER BY starts_at ASC, id ASC
	`, deviceID, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Reservation
	for rows.Next() {
		res, err := scanReservation(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, res)
	}
	return out, rows.Err()
}

func (r *ReservationRepo) Release(ctx context.Context, id string, now time.Time) (domain.Reservation, error) {
	out, err := scanReservation(r.pool.QueryRow(ctx, `
		UPDATE reservations SET released_at = $2
		WHERE id = $1 AND released_at IS NULL
		RETURNING `+reservationColumns,
		id, now,
	))
	return out, mapPGError(err)
}
