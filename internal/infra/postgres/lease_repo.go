package postgres

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/k-wa-wa/nuage-device-farm/internal/domain"
	"github.com/k-wa-wa/nuage-device-farm/internal/usecase"
)

// LeaseRepo は PostgreSQL 上の貸出・順番待ち永続化実装である。
type LeaseRepo struct {
	pool *pgxpool.Pool
}

// NewLeaseRepo は LeaseRepo を生成する。
func NewLeaseRepo(pool *pgxpool.Pool) *LeaseRepo {
	return &LeaseRepo{pool: pool}
}

const leaseColumns = `id, device_id, app, branch, requested_tags, caller_spiffe_id, secret_hash, status, ended_reason, started_at, last_activity_at, expires_at, ended_at`

func scanLease(row interface{ Scan(dest ...any) error }) (domain.Lease, error) {
	var (
		l      domain.Lease
		status string
		reason string
	)
	err := row.Scan(
		&l.ID, &l.DeviceID, &l.App, &l.Branch, &l.RequestedTags,
		&l.CallerSPIFFEID, &l.SecretHash, &status, &reason,
		&l.StartedAt, &l.LastActivityAt, &l.ExpiresAt, &l.EndedAt,
	)
	if err != nil {
		return domain.Lease{}, err
	}
	l.Status = domain.LeaseStatus(status)
	l.EndedReason = domain.LeaseEndedReason(reason)
	if l.RequestedTags == nil {
		l.RequestedTags = []string{}
	}
	return l, nil
}

const queueColumns = `id, app, branch, requested_tags, caller_spiffe_id, queue_secret_hash, status, assigned_device_id, created_at, updated_at`

func scanQueueEntry(row interface{ Scan(dest ...any) error }) (domain.QueueEntry, error) {
	var (
		q      domain.QueueEntry
		status string
	)
	err := row.Scan(
		&q.ID, &q.App, &q.Branch, &q.RequestedTags,
		&q.CallerSPIFFEID, &q.QueueSecretHash, &status,
		&q.AssignedDeviceID, &q.CreatedAt, &q.UpdatedAt,
	)
	if err != nil {
		return domain.QueueEntry{}, err
	}
	q.Status = domain.QueueStatus(status)
	if q.RequestedTags == nil {
		q.RequestedTags = []string{}
	}
	return q, nil
}

func nextReservationStartTx(ctx context.Context, tx pgx.Tx, deviceID string, now time.Time) (*time.Time, error) {
	var startsAt time.Time
	err := tx.QueryRow(ctx, `
		SELECT starts_at FROM reservations
		WHERE device_id = $1 AND released_at IS NULL AND starts_at > $2
		ORDER BY starts_at ASC
		LIMIT 1
	`, deviceID, now).Scan(&startsAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &startsAt, nil
}

func (r *LeaseRepo) TryAcquire(ctx context.Context, in usecase.AcquireTxInput) (usecase.AcquireTxResult, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return usecase.AcquireTxResult{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// 条件を満たす空き台を 1 台だけロックして取得する（競合時は SKIP LOCKED で別台へ）
	row := tx.QueryRow(ctx, `
		SELECT `+deviceColumns+`
		FROM devices d
		WHERE d.disabled = FALSE
		  AND d.needs_attention = FALSE
		  AND d.health_status = 'healthy'
		  AND d.tags @> $1::text[]
		  AND NOT EXISTS (
		      SELECT 1 FROM leases l
		      WHERE l.device_id = d.id AND l.status = 'active'
		  )
		  AND NOT EXISTS (
		      SELECT 1 FROM reservations r
		      WHERE r.device_id = d.id
		        AND r.released_at IS NULL
		        AND r.starts_at <= $2
		        AND (r.ends_at IS NULL OR r.ends_at > $2)
		  )
		  AND NOT EXISTS (
		      SELECT 1 FROM wait_queue q
		      WHERE q.assigned_device_id = d.id AND q.status = 'assigned'
		  )
		ORDER BY (
		    SELECT MIN(r2.starts_at) FROM reservations r2
		    WHERE r2.device_id = d.id AND r2.released_at IS NULL AND r2.starts_at > $2
		) DESC NULLS FIRST, d.name ASC
		LIMIT 1
		FOR UPDATE OF d SKIP LOCKED
	`, in.RequestedTags, in.Now)

	dev, err := scanDevice(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return usecase.AcquireTxResult{}, domain.ErrNoDeviceReady
	}
	if err != nil {
		return usecase.AcquireTxResult{}, err
	}

	nextRes, err := nextReservationStartTx(ctx, tx, dev.ID, in.Now)
	if err != nil {
		return usecase.AcquireTxResult{}, err
	}
	expiresAt := domain.ComputeLeaseExpiry(in.Now, in.IdleTTL, nextRes)
	if !expiresAt.After(in.Now) {
		return usecase.AcquireTxResult{}, domain.ErrNoDeviceReady
	}

	lrow := tx.QueryRow(ctx, `
		INSERT INTO leases (`+leaseColumns+`)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,NULL)
		RETURNING `+leaseColumns,
		in.LeaseID, dev.ID, in.App, in.Branch, in.RequestedTags,
		in.CallerSPIFFEID, in.SecretHash, string(domain.LeaseActive), string(domain.LeaseEndNone),
		in.Now, in.Now, expiresAt,
	)
	lease, err := scanLease(lrow)
	if err != nil {
		return usecase.AcquireTxResult{}, mapPGError(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return usecase.AcquireTxResult{}, err
	}
	return usecase.AcquireTxResult{Lease: lease, Device: dev}, nil
}

func (r *LeaseRepo) GetByID(ctx context.Context, id string) (domain.Lease, error) {
	row := r.pool.QueryRow(ctx, `SELECT `+leaseColumns+` FROM leases WHERE id = $1`, id)
	out, err := scanLease(row)
	return out, mapPGError(err)
}

func (r *LeaseRepo) ListActive(ctx context.Context) ([]domain.Lease, error) {
	rows, err := r.pool.Query(ctx, `SELECT `+leaseColumns+` FROM leases WHERE status = 'active' ORDER BY started_at ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Lease
	for rows.Next() {
		l, err := scanLease(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

func (r *LeaseRepo) ListRecent(ctx context.Context, limit int) ([]domain.Lease, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := r.pool.Query(ctx, `SELECT `+leaseColumns+` FROM leases ORDER BY started_at DESC LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Lease
	for rows.Next() {
		l, err := scanLease(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

func (r *LeaseRepo) Renew(ctx context.Context, id string, now time.Time, idleTTL time.Duration) (domain.Lease, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return domain.Lease{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	row := tx.QueryRow(ctx, `SELECT `+leaseColumns+` FROM leases WHERE id = $1 FOR UPDATE`, id)
	l, err := scanLease(row)
	if err != nil {
		return domain.Lease{}, mapPGError(err)
	}
	if !l.IsValidAt(now) {
		return domain.Lease{}, domain.ErrLeaseExpired
	}
	nextRes, err := nextReservationStartTx(ctx, tx, l.DeviceID, now)
	if err != nil {
		return domain.Lease{}, err
	}
	// 進行中予約がないかも確認
	var activeRes bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM reservations
			WHERE device_id = $1 AND released_at IS NULL AND starts_at <= $2 AND (ends_at IS NULL OR ends_at > $2)
		)
	`, l.DeviceID, now).Scan(&activeRes); err != nil {
		return domain.Lease{}, err
	}
	if activeRes {
		return domain.Lease{}, domain.ErrLeaseExpired
	}

	exp := domain.ComputeLeaseExpiry(now, idleTTL, nextRes)
	if !exp.After(now) {
		return domain.Lease{}, domain.ErrLeaseExpired
	}
	updated, err := scanLease(tx.QueryRow(ctx, `
		UPDATE leases SET last_activity_at = $2, expires_at = $3 WHERE id = $1 RETURNING `+leaseColumns,
		id, now, exp,
	))
	if err != nil {
		return domain.Lease{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Lease{}, err
	}
	return updated, nil
}

func (r *LeaseRepo) TouchActivity(ctx context.Context, id string, now time.Time, idleTTL time.Duration) error {
	_, err := r.Renew(ctx, id, now, idleTTL)
	return err
}

func (r *LeaseRepo) EndLease(ctx context.Context, id string, status domain.LeaseStatus, reason domain.LeaseEndedReason, now time.Time, markNeedsAttention bool, attentionReason string) (domain.Lease, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return domain.Lease{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	row := tx.QueryRow(ctx, `
		UPDATE leases
		SET status = $2, ended_reason = $3, ended_at = $4
		WHERE id = $1 AND status = 'active'
		RETURNING `+leaseColumns,
		id, string(status), string(reason), now,
	)
	l, err := scanLease(row)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.Lease{}, domain.ErrNotFound
		}
		return domain.Lease{}, err
	}
	if markNeedsAttention {
		if _, err := tx.Exec(ctx, `
			UPDATE devices
			SET needs_attention = TRUE, attention_reason = $2, updated_at = $3
			WHERE id = $1
		`, l.DeviceID, attentionReason, now); err != nil {
			return domain.Lease{}, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Lease{}, err
	}
	return l, nil
}

func (r *LeaseRepo) EndExpiredAndPreempted(ctx context.Context, now time.Time) ([]usecase.EndedLeaseEvent, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	rows, err := tx.Query(ctx, `
		SELECT l.id, l.device_id,
		       EXISTS(
		           SELECT 1 FROM reservations r
		           WHERE r.device_id = l.device_id
		             AND r.released_at IS NULL
		             AND r.starts_at <= $1
		             AND (r.ends_at IS NULL OR r.ends_at > $1)
		       ) AS preempted_by_res
		FROM leases l
		WHERE l.status = 'active'
		  AND (
		      l.expires_at <= $1
		      OR EXISTS(
		          SELECT 1 FROM reservations r
		          WHERE r.device_id = l.device_id
		            AND r.released_at IS NULL
		            AND r.starts_at <= $1
		            AND (r.ends_at IS NULL OR r.ends_at > $1)
		      )
		  )
		FOR UPDATE OF l
	`, now)
	if err != nil {
		return nil, err
	}
	type target struct {
		id        string
		deviceID  string
		preempted bool
	}
	var targets []target
	for rows.Next() {
		var t target
		if err := rows.Scan(&t.id, &t.deviceID, &t.preempted); err != nil {
			rows.Close()
			return nil, err
		}
		targets = append(targets, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	var events []usecase.EndedLeaseEvent
	for _, t := range targets {
		status := domain.LeaseExpired
		reason := domain.LeaseEndIdleTimeout
		attReason := "返却されずにタイムアウト失効したため確認が必要"
		if t.preempted {
			status = domain.LeasePreempted
			reason = domain.LeaseEndReservationStarted
			attReason = "予約開始に伴い返却前に終了したため確認が必要"
		}
		if _, err := tx.Exec(ctx, `
			UPDATE leases SET status = $2, ended_reason = $3, ended_at = $4 WHERE id = $1
		`, t.id, string(status), string(reason), now); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE devices SET needs_attention = TRUE, attention_reason = $2, updated_at = $3 WHERE id = $1
		`, t.deviceID, attReason, now); err != nil {
			return nil, err
		}
		events = append(events, usecase.EndedLeaseEvent{
			LeaseID:  t.id,
			DeviceID: t.deviceID,
			Status:   status,
			Reason:   reason,
		})
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return events, nil
}

func (r *LeaseRepo) ShortenActiveLeasesForReservation(ctx context.Context, deviceID string, startsAt time.Time, now time.Time) ([]usecase.EndedLeaseEvent, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if !startsAt.After(now) {
		rows, err := tx.Query(ctx, `
			UPDATE leases
			SET status = $2, ended_reason = $3, ended_at = $4
			WHERE device_id = $1 AND status = 'active'
			RETURNING id
		`, deviceID, string(domain.LeasePreempted), string(domain.LeaseEndReservationStarted), now)
		if err != nil {
			return nil, err
		}
		var events []usecase.EndedLeaseEvent
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, err
			}
			events = append(events, usecase.EndedLeaseEvent{
				LeaseID:  id,
				DeviceID: deviceID,
				Status:   domain.LeasePreempted,
				Reason:   domain.LeaseEndReservationStarted,
			})
		}
		rows.Close()
		if len(events) > 0 {
			if _, err := tx.Exec(ctx, `
				UPDATE devices SET needs_attention = TRUE, attention_reason = $2, updated_at = $3 WHERE id = $1
			`, deviceID, "予約開始に伴い返却前に終了したため確認が必要", now); err != nil {
				return nil, err
			}
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		return events, nil
	}

	if _, err := tx.Exec(ctx, `
		UPDATE leases
		SET expires_at = $2
		WHERE device_id = $1 AND status = 'active' AND expires_at > $2
	`, deviceID, startsAt); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return nil, nil
}

func (r *LeaseRepo) EndActiveLeasesForDevice(ctx context.Context, deviceID string, status domain.LeaseStatus, reason domain.LeaseEndedReason, now time.Time) ([]usecase.EndedLeaseEvent, error) {
	rows, err := r.pool.Query(ctx, `
		UPDATE leases
		SET status = $2, ended_reason = $3, ended_at = $4
		WHERE device_id = $1 AND status = 'active'
		RETURNING id
	`, deviceID, string(status), string(reason), now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var events []usecase.EndedLeaseEvent
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		events = append(events, usecase.EndedLeaseEvent{
			LeaseID:  id,
			DeviceID: deviceID,
			Status:   status,
			Reason:   reason,
		})
	}
	return events, rows.Err()
}

func (r *LeaseRepo) Enqueue(ctx context.Context, entry domain.QueueEntry) (domain.QueueEntry, int, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return domain.QueueEntry{}, 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	row := tx.QueryRow(ctx, `
		INSERT INTO wait_queue (`+queueColumns+`)
		VALUES ($1,$2,$3,$4,$5,$6,$7,NULL,$8,$9)
		RETURNING `+queueColumns,
		entry.ID, entry.App, entry.Branch, entry.RequestedTags,
		entry.CallerSPIFFEID, entry.QueueSecretHash, string(domain.QueueWaiting),
		entry.CreatedAt, entry.UpdatedAt,
	)
	out, err := scanQueueEntry(row)
	if err != nil {
		return domain.QueueEntry{}, 0, err
	}
	var pos int
	if err := tx.QueryRow(ctx, `
		SELECT COUNT(*) FROM wait_queue
		WHERE status = 'waiting' AND (created_at < $1 OR (created_at = $1 AND id <= $2))
	`, out.CreatedAt, out.ID).Scan(&pos); err != nil {
		return domain.QueueEntry{}, 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.QueueEntry{}, 0, err
	}
	return out, pos, nil
}

func (r *LeaseRepo) GetQueueEntry(ctx context.Context, id string) (domain.QueueEntry, int, error) {
	row := r.pool.QueryRow(ctx, `SELECT `+queueColumns+` FROM wait_queue WHERE id = $1`, id)
	q, err := scanQueueEntry(row)
	if err != nil {
		return domain.QueueEntry{}, 0, mapPGError(err)
	}
	pos := 0
	if q.Status == domain.QueueWaiting {
		_ = r.pool.QueryRow(ctx, `
			SELECT COUNT(*) FROM wait_queue
			WHERE status = 'waiting' AND (created_at < $1 OR (created_at = $1 AND id <= $2))
		`, q.CreatedAt, q.ID).Scan(&pos)
	}
	return q, pos, nil
}

func (r *LeaseRepo) ListWaitingQueue(ctx context.Context) ([]domain.QueueEntry, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT `+queueColumns+` FROM wait_queue
		WHERE status IN ('waiting','assigned')
		ORDER BY created_at ASC, id ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.QueueEntry
	for rows.Next() {
		q, err := scanQueueEntry(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, q)
	}
	return out, rows.Err()
}

func (r *LeaseRepo) AssignWaitingQueue(ctx context.Context, now time.Time) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// 先に割り当て済みだが使えなくなった台（停止/要確認/予約開始）を待ちへ戻す
	if _, err := tx.Exec(ctx, `
		UPDATE wait_queue q
		SET status = 'waiting', assigned_device_id = NULL, updated_at = $1
		WHERE q.status = 'assigned'
		  AND (
		      q.assigned_device_id IS NULL
		      OR EXISTS(
		          SELECT 1 FROM devices d
		          WHERE d.id = q.assigned_device_id
		            AND (d.disabled OR d.needs_attention OR d.health_status <> 'healthy')
		      )
		      OR EXISTS(
		          SELECT 1 FROM reservations r
		          WHERE r.device_id = q.assigned_device_id
		            AND r.released_at IS NULL
		            AND r.starts_at <= $1
		            AND (r.ends_at IS NULL OR r.ends_at > $1)
		      )
		  )
	`, now); err != nil {
		return err
	}

	rows, err := tx.Query(ctx, `
		SELECT `+queueColumns+` FROM wait_queue
		WHERE status = 'waiting'
		ORDER BY created_at ASC, id ASC
		FOR UPDATE SKIP LOCKED
	`)
	if err != nil {
		return err
	}
	var waiting []domain.QueueEntry
	for rows.Next() {
		q, err := scanQueueEntry(rows)
		if err != nil {
			rows.Close()
			return err
		}
		waiting = append(waiting, q)
	}
	rows.Close()

	for _, q := range waiting {
		var devID string
		err := tx.QueryRow(ctx, `
			SELECT d.id FROM devices d
			WHERE d.disabled = FALSE
			  AND d.needs_attention = FALSE
			  AND d.health_status = 'healthy'
			  AND d.tags @> $1::text[]
			  AND NOT EXISTS (SELECT 1 FROM leases l WHERE l.device_id = d.id AND l.status = 'active')
			  AND NOT EXISTS (
			      SELECT 1 FROM reservations r
			      WHERE r.device_id = d.id AND r.released_at IS NULL AND r.starts_at <= $2 AND (r.ends_at IS NULL OR r.ends_at > $2)
			  )
			  AND NOT EXISTS (SELECT 1 FROM wait_queue w WHERE w.assigned_device_id = d.id AND w.status = 'assigned')
			ORDER BY d.name ASC
			LIMIT 1
			FOR UPDATE OF d SKIP LOCKED
		`, q.RequestedTags, now).Scan(&devID)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE wait_queue SET status = 'assigned', assigned_device_id = $2, updated_at = $3 WHERE id = $1
		`, q.ID, devID, now); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (r *LeaseRepo) ClaimAssignedQueue(ctx context.Context, queueID string, expectedSecretHash []byte, leaseID string, leaseSecretHash []byte, now time.Time, idleTTL time.Duration) (usecase.AcquireTxResult, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return usecase.AcquireTxResult{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	q, err := scanQueueEntry(tx.QueryRow(ctx, `SELECT `+queueColumns+` FROM wait_queue WHERE id = $1 FOR UPDATE`, queueID))
	if err != nil {
		return usecase.AcquireTxResult{}, mapPGError(err)
	}
	if subtle.ConstantTimeCompare(q.QueueSecretHash, expectedSecretHash) != 1 {
		return usecase.AcquireTxResult{}, domain.ErrForbidden
	}
	if q.Status != domain.QueueAssigned || q.AssignedDeviceID == nil {
		return usecase.AcquireTxResult{}, fmt.Errorf("%w: まだ割り当てられていない", domain.ErrConflict)
	}

	dev, err := scanDevice(tx.QueryRow(ctx, `SELECT `+deviceColumns+` FROM devices WHERE id = $1 FOR UPDATE`, *q.AssignedDeviceID))
	if err != nil {
		return usecase.AcquireTxResult{}, mapPGError(err)
	}
	nextRes, err := nextReservationStartTx(ctx, tx, dev.ID, now)
	if err != nil {
		return usecase.AcquireTxResult{}, err
	}
	expiresAt := domain.ComputeLeaseExpiry(now, idleTTL, nextRes)
	if !dev.CanAutoLease() || !expiresAt.After(now) {
		_, _ = tx.Exec(ctx, `UPDATE wait_queue SET status = 'waiting', assigned_device_id = NULL, updated_at = $2 WHERE id = $1`, queueID, now)
		_ = tx.Commit(ctx)
		return usecase.AcquireTxResult{}, domain.ErrNoDeviceReady
	}

	lease, err := scanLease(tx.QueryRow(ctx, `
		INSERT INTO leases (`+leaseColumns+`)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,NULL)
		RETURNING `+leaseColumns,
		leaseID, dev.ID, q.App, q.Branch, q.RequestedTags,
		q.CallerSPIFFEID, leaseSecretHash, string(domain.LeaseActive), string(domain.LeaseEndNone),
		now, now, expiresAt,
	))
	if err != nil {
		return usecase.AcquireTxResult{}, mapPGError(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE wait_queue SET status = 'claimed', updated_at = $2 WHERE id = $1`, queueID, now); err != nil {
		return usecase.AcquireTxResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return usecase.AcquireTxResult{}, err
	}
	return usecase.AcquireTxResult{Lease: lease, Device: dev}, nil
}

func (r *LeaseRepo) CancelQueueEntry(ctx context.Context, queueID string, expectedSecretHash []byte, now time.Time) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	q, err := scanQueueEntry(tx.QueryRow(ctx, `SELECT `+queueColumns+` FROM wait_queue WHERE id = $1 FOR UPDATE`, queueID))
	if err != nil {
		return mapPGError(err)
	}
	if subtle.ConstantTimeCompare(q.QueueSecretHash, expectedSecretHash) != 1 {
		return domain.ErrForbidden
	}
	if _, err := tx.Exec(ctx, `
		UPDATE wait_queue SET status = 'cancelled', assigned_device_id = NULL, updated_at = $2 WHERE id = $1
	`, queueID, now); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
