package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/k-wa-wa/nuage-device-farm/internal/domain"
)

// DeviceRepo は PostgreSQL 上のデバイス永続化実装である。
type DeviceRepo struct {
	pool *pgxpool.Pool
}

// NewDeviceRepo は DeviceRepo を生成する。
func NewDeviceRepo(pool *pgxpool.Pool) *DeviceRepo {
	return &DeviceRepo{pool: pool}
}

func scanDevice(row interface{ Scan(dest ...any) error }) (domain.Device, error) {
	var (
		d      domain.Device
		health string
		kind   string
	)
	err := row.Scan(
		&d.ID,
		&d.Name,
		&d.Hostname,
		&d.DeviceType,
		&d.Tags,
		&d.Network,
		&d.Disabled,
		&d.NeedsAttention,
		&d.AttentionReason,
		&health,
		&kind,
		&d.HealthMessage,
		&d.LastCheckedAt,
		&d.CreatedAt,
		&d.UpdatedAt,
	)
	if err != nil {
		return domain.Device{}, err
	}
	d.HealthStatus = domain.HealthStatus(health)
	d.HealthErrorKind = domain.HealthErrorKind(kind)
	if d.Tags == nil {
		d.Tags = []string{}
	}
	return d, nil
}

const deviceColumns = `id, name, hostname, device_type, tags, network, disabled, needs_attention, attention_reason, health_status, health_error_kind, health_message, last_checked_at, created_at, updated_at`

func mapPGError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ErrNotFound
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return fmt.Errorf("%w: 重複している (%s)", domain.ErrConflict, pgErr.ConstraintName)
	}
	return err
}

func (r *DeviceRepo) Create(ctx context.Context, d domain.Device) (domain.Device, error) {
	row := r.pool.QueryRow(ctx, `
		INSERT INTO devices (`+deviceColumns+`)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)
		RETURNING `+deviceColumns,
		d.ID, d.Name, d.Hostname, d.DeviceType, d.Tags, d.Network,
		d.Disabled, d.NeedsAttention, d.AttentionReason,
		string(d.HealthStatus), string(d.HealthErrorKind), d.HealthMessage,
		d.LastCheckedAt, d.CreatedAt, d.UpdatedAt,
	)
	out, err := scanDevice(row)
	return out, mapPGError(err)
}

func (r *DeviceRepo) GetByID(ctx context.Context, id string) (domain.Device, error) {
	row := r.pool.QueryRow(ctx, `SELECT `+deviceColumns+` FROM devices WHERE id = $1`, id)
	out, err := scanDevice(row)
	return out, mapPGError(err)
}

func (r *DeviceRepo) List(ctx context.Context) ([]domain.Device, error) {
	rows, err := r.pool.Query(ctx, `SELECT `+deviceColumns+` FROM devices ORDER BY name ASC, id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Device
	for rows.Next() {
		d, err := scanDevice(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (r *DeviceRepo) Update(ctx context.Context, d domain.Device) (domain.Device, error) {
	row := r.pool.QueryRow(ctx, `
		UPDATE devices
		SET name = $2, hostname = $3, device_type = $4, tags = $5, network = $6, updated_at = $7
		WHERE id = $1
		RETURNING `+deviceColumns,
		d.ID, d.Name, d.Hostname, d.DeviceType, d.Tags, d.Network, d.UpdatedAt,
	)
	out, err := scanDevice(row)
	return out, mapPGError(err)
}

func (r *DeviceRepo) Delete(ctx context.Context, id string) error {
	tag, err := r.pool.Exec(ctx, `DELETE FROM devices WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return domain.ErrNotFound
	}
	return nil
}

func (r *DeviceRepo) UpdateHealth(ctx context.Context, id string, status domain.HealthStatus, errKind domain.HealthErrorKind, msg string, checkedAt time.Time) error {
	tag, err := r.pool.Exec(ctx, `
		UPDATE devices
		SET health_status = $2, health_error_kind = $3, health_message = $4, last_checked_at = $5, updated_at = $5
		WHERE id = $1
	`, id, string(status), string(errKind), msg, checkedAt)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return domain.ErrNotFound
	}
	return nil
}

func (r *DeviceRepo) SetDisabled(ctx context.Context, id string, disabled bool, updatedAt time.Time) (domain.Device, error) {
	row := r.pool.QueryRow(ctx, `
		UPDATE devices SET disabled = $2, updated_at = $3 WHERE id = $1 RETURNING `+deviceColumns,
		id, disabled, updatedAt,
	)
	out, err := scanDevice(row)
	return out, mapPGError(err)
}

func (r *DeviceRepo) SetNeedsAttention(ctx context.Context, id string, needs bool, reason string, updatedAt time.Time) (domain.Device, error) {
	row := r.pool.QueryRow(ctx, `
		UPDATE devices SET needs_attention = $2, attention_reason = $3, updated_at = $4 WHERE id = $1 RETURNING `+deviceColumns,
		id, needs, reason, updatedAt,
	)
	out, err := scanDevice(row)
	return out, mapPGError(err)
}
