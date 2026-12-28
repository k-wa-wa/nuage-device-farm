package postgres

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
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

const leaseColumns = `id, device_id, app, branch, requested_tags, caller_spiffe_id, request_id, secret_hash, status, ended_reason, started_at, last_activity_at, expires_at, ended_at`

func scanLease(row interface{ Scan(dest ...any) error }) (domain.Lease, error) {
	var (
		l      domain.Lease
		status string
		reason string
	)
	err := row.Scan(
		&l.ID, &l.DeviceID, &l.App, &l.Branch, &l.RequestedTags,
		&l.CallerSPIFFEID, &l.RequestID, &l.SecretHash, &status, &reason,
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

const queueColumns = `id, app, branch, requested_tags, caller_spiffe_id, request_id, queue_secret_hash, status, assigned_device_id, heartbeat_at, claim_expires_at, created_at, updated_at`

func scanQueueEntry(row interface{ Scan(dest ...any) error }) (domain.QueueEntry, error) {
	var (
		q      domain.QueueEntry
		status string
	)
	err := row.Scan(
		&q.ID, &q.App, &q.Branch, &q.RequestedTags,
		&q.CallerSPIFFEID, &q.RequestID, &q.QueueSecretHash, &status,
		&q.AssignedDeviceID, &q.HeartbeatAt, &q.ClaimExpiresAt,
		&q.CreatedAt, &q.UpdatedAt,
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

func hasActiveLeaseTx(ctx context.Context, tx pgx.Tx, deviceID string) (bool, error) {
	var exists bool
	err := tx.QueryRow(ctx, `
		SELECT EXISTS(SELECT 1 FROM leases WHERE device_id = $1 AND status = 'active')
	`, deviceID).Scan(&exists)
	return exists, err
}

func hasActiveReservationTx(ctx context.Context, tx pgx.Tx, deviceID string, now time.Time) (bool, error) {
	var exists bool
	err := tx.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM reservations
			WHERE device_id = $1 AND released_at IS NULL AND starts_at <= $2 AND (ends_at IS NULL OR ends_at > $2)
		)
	`, deviceID, now).Scan(&exists)
	return exists, err
}

func checkLockedDeviceAvailableTx(ctx context.Context, tx pgx.Tx, devID string, now time.Time) (bool, error) {
	// ここから先は devices 行の排他ロック保持下で新しい文を実行し、最新コミット状態を読む
	leased, err := hasActiveLeaseTx(ctx, tx, devID)
	if err != nil {
		return false, err
	}
	if leased {
		return false, nil
	}
	reserved, err := hasActiveReservationTx(ctx, tx, devID, now)
	if err != nil {
		return false, err
	}
	if reserved {
		return false, nil
	}
	// 期限切れの assigned 割当があればここで失効させて台を解放する
	if _, err := tx.Exec(ctx, `
		UPDATE wait_queue
		SET status = 'expired', assigned_device_id = NULL, claim_expires_at = NULL, updated_at = $2
		WHERE assigned_device_id = $1
		  AND status = 'assigned'
		  AND claim_expires_at IS NOT NULL
		  AND claim_expires_at <= $2
	`, devID, now); err != nil {
		return false, err
	}
	var assigned bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS(SELECT 1 FROM wait_queue WHERE assigned_device_id = $1 AND status = 'assigned')
	`, devID).Scan(&assigned); err != nil {
		return false, err
	}
	return !assigned, nil
}

// tryLockAvailableDeviceTx は候補台を順番にロックし、ロック取得後に新しい文で
// 貸出・予約・割当を確かめ直して空き台を 1 台返す。
// 1 周目は SKIP LOCKED で競合の無い台を優先し、すべて飛ばされた場合のみ
// 死活監視などの一時的な行ロックを短い期限付きで待って取り直す。
func tryLockAvailableDeviceTx(ctx context.Context, tx pgx.Tx, requiredTags []string, now time.Time) (domain.Device, bool, error) {
	rows, err := tx.Query(ctx, `
		SELECT d.id
		FROM devices d
		WHERE d.disabled = FALSE
		  AND d.needs_attention = FALSE
		  AND d.health_status = 'healthy'
		  AND d.tags @> $1::text[]
		ORDER BY (
		    SELECT MIN(r2.starts_at) FROM reservations r2
		    WHERE r2.device_id = d.id AND r2.released_at IS NULL AND r2.starts_at > $2
		) DESC NULLS FIRST, d.name ASC, d.id ASC
	`, requiredTags, now)
	if err != nil {
		return domain.Device{}, false, err
	}
	var candidateIDs []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return domain.Device{}, false, err
		}
		candidateIDs = append(candidateIDs, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return domain.Device{}, false, err
	}

	var skippedIDs []string
	for _, id := range candidateIDs {
		dev, err := scanDevice(tx.QueryRow(ctx, `
			SELECT `+deviceColumns+`
			FROM devices
			WHERE id = $1
			  AND disabled = FALSE
			  AND needs_attention = FALSE
			  AND health_status = 'healthy'
			  AND tags @> $2::text[]
			FOR UPDATE SKIP LOCKED
		`, id, requiredTags))
		if errors.Is(err, pgx.ErrNoRows) {
			skippedIDs = append(skippedIDs, id)
			continue
		}
		if err != nil {
			return domain.Device{}, false, err
		}
		ok, err := checkLockedDeviceAvailableTx(ctx, tx, dev.ID, now)
		if err != nil {
			return domain.Device{}, false, err
		}
		if ok {
			return dev, true, nil
		}
	}

	if len(skippedIDs) == 0 {
		return domain.Device{}, false, nil
	}

	// 1 周目で SKIP LOCKED が飛ばした候補に対し、短い期限付きでロックを待って確かめ直す。
	// デッドロック確率を下げるため ID 昇順で試す。
	slices.Sort(skippedIDs)
	if _, err := tx.Exec(ctx, `SET LOCAL lock_timeout = '500ms'`); err != nil {
		return domain.Device{}, false, err
	}
	defer func() {
		_, _ = tx.Exec(ctx, `SET LOCAL lock_timeout = DEFAULT`)
	}()

	for _, id := range skippedIDs {
		if _, err := tx.Exec(ctx, `SAVEPOINT try_lock_dev`); err != nil {
			return domain.Device{}, false, err
		}
		dev, err := scanDevice(tx.QueryRow(ctx, `
			SELECT `+deviceColumns+`
			FROM devices
			WHERE id = $1
			  AND disabled = FALSE
			  AND needs_attention = FALSE
			  AND health_status = 'healthy'
			  AND tags @> $2::text[]
			FOR UPDATE
		`, id, requiredTags))
		if err != nil {
			_, _ = tx.Exec(ctx, `ROLLBACK TO SAVEPOINT try_lock_dev`)
			_, _ = tx.Exec(ctx, `RELEASE SAVEPOINT try_lock_dev`)
			if errors.Is(err, pgx.ErrNoRows) {
				continue
			}
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && (pgErr.Code == "55P03" || pgErr.Code == "40P01") {
				continue
			}
			return domain.Device{}, false, err
		}
		if _, err := tx.Exec(ctx, `RELEASE SAVEPOINT try_lock_dev`); err != nil {
			return domain.Device{}, false, err
		}
		ok, err := checkLockedDeviceAvailableTx(ctx, tx, dev.ID, now)
		if err != nil {
			return domain.Device{}, false, err
		}
		if ok {
			return dev, true, nil
		}
	}
	return domain.Device{}, false, nil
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

	dev, ok, err := tryLockAvailableDeviceTx(ctx, tx, in.RequestedTags, in.Now)
	if err != nil {
		return usecase.AcquireTxResult{}, err
	}
	if !ok {
		return usecase.AcquireTxResult{}, domain.ErrNoDeviceReady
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
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,NULL)
		RETURNING `+leaseColumns,
		in.LeaseID, dev.ID, in.App, in.Branch, in.RequestedTags,
		in.CallerSPIFFEID, in.RequestID, in.SecretHash, string(domain.LeaseActive), string(domain.LeaseEndNone),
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
	activeRes, err := hasActiveReservationTx(ctx, tx, l.DeviceID, now)
	if err != nil {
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

func (r *LeaseRepo) EndActiveLeasesForDevice(ctx context.Context, deviceID string, status domain.LeaseStatus, reason domain.LeaseEndedReason, now time.Time, markNeedsAttention bool, attentionReason string) ([]usecase.EndedLeaseEvent, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	rows, err := tx.Query(ctx, `
		UPDATE leases
		SET status = $2, ended_reason = $3, ended_at = $4
		WHERE device_id = $1 AND status = 'active'
		RETURNING id
	`, deviceID, string(status), string(reason), now)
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
			Status:   status,
			Reason:   reason,
		})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if markNeedsAttention && len(events) > 0 {
		if _, err := tx.Exec(ctx, `
			UPDATE devices
			SET needs_attention = TRUE, attention_reason = $2, updated_at = $3
			WHERE id = $1
		`, deviceID, attentionReason, now); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return events, nil
}

func (r *LeaseRepo) Enqueue(ctx context.Context, entry domain.QueueEntry) (domain.QueueEntry, int, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return domain.QueueEntry{}, 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	hb := entry.HeartbeatAt
	if hb.IsZero() {
		hb = entry.CreatedAt
	}
	row := tx.QueryRow(ctx, `
		INSERT INTO wait_queue (`+queueColumns+`)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,NULL,$9,NULL,$10,$11)
		RETURNING `+queueColumns,
		entry.ID, entry.App, entry.Branch, entry.RequestedTags,
		entry.CallerSPIFFEID, entry.RequestID, entry.QueueSecretHash, string(domain.QueueWaiting),
		hb, entry.CreatedAt, entry.UpdatedAt,
	)
	out, err := scanQueueEntry(row)
	if err != nil {
		return domain.QueueEntry{}, 0, mapPGError(err)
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
		if err := r.pool.QueryRow(ctx, `
			SELECT COUNT(*) FROM wait_queue
			WHERE status = 'waiting' AND (created_at < $1 OR (created_at = $1 AND id <= $2))
		`, q.CreatedAt, q.ID).Scan(&pos); err != nil {
			return domain.QueueEntry{}, 0, err
		}
	}
	return q, pos, nil
}

func (r *LeaseRepo) TouchQueueHeartbeat(ctx context.Context, queueID string, now time.Time) error {
	_, err := r.pool.Exec(ctx, `
		UPDATE wait_queue
		SET heartbeat_at = $2, updated_at = $2
		WHERE id = $1 AND status = 'waiting'
	`, queueID, now)
	return err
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

func (r *LeaseRepo) AssignWaitingQueue(ctx context.Context, now time.Time, waitTTL, claimTTL time.Duration) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// 1. 生存確認が途絶えた waiting を失効させる
	if waitTTL > 0 {
		waitCutoff := now.Add(-waitTTL)
		if _, err := tx.Exec(ctx, `
			UPDATE wait_queue
			SET status = 'expired', assigned_device_id = NULL, claim_expires_at = NULL, updated_at = $1
			WHERE status = 'waiting' AND heartbeat_at <= $2
		`, now, waitCutoff); err != nil {
			return err
		}
	}

	// 2. 受取期限切れの assigned を失効させて台を解放する
	if _, err := tx.Exec(ctx, `
		UPDATE wait_queue
		SET status = 'expired', assigned_device_id = NULL, claim_expires_at = NULL, updated_at = $1
		WHERE status = 'assigned'
		  AND claim_expires_at IS NOT NULL
		  AND claim_expires_at <= $1
	`, now); err != nil {
		return err
	}

	// 3. 割り当て済みだが使えなくなった台（削除/停止/要確認/予約開始）を待ちへ戻す
	if _, err := tx.Exec(ctx, `
		UPDATE wait_queue q
		SET status = 'waiting', assigned_device_id = NULL, claim_expires_at = NULL, heartbeat_at = $1, updated_at = $1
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
	if err := rows.Err(); err != nil {
		return err
	}

	var claimExpiresAt *time.Time
	if claimTTL > 0 {
		t := now.Add(claimTTL)
		claimExpiresAt = &t
	}
	for _, q := range waiting {
		dev, ok, err := tryLockAvailableDeviceTx(ctx, tx, q.RequestedTags, now)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		if _, err := tx.Exec(ctx, `
			UPDATE wait_queue
			SET status = 'assigned', assigned_device_id = $2, claim_expires_at = $3, updated_at = $4
			WHERE id = $1
		`, q.ID, dev.ID, claimExpiresAt, now); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (r *LeaseRepo) FindLeaseByRequestID(ctx context.Context, callerSPIFFEID, requestID string) (domain.Lease, bool, error) {
	row := r.pool.QueryRow(ctx, `
		SELECT `+leaseColumns+` FROM leases
		WHERE caller_spiffe_id = $1 AND request_id = $2
	`, callerSPIFFEID, requestID)
	l, err := scanLease(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Lease{}, false, nil
	}
	if err != nil {
		return domain.Lease{}, false, err
	}
	return l, true, nil
}

func (r *LeaseRepo) RotateLeaseSecret(ctx context.Context, leaseID string, newSecretHash []byte, now time.Time) (domain.Lease, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return domain.Lease{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	l, err := scanLease(tx.QueryRow(ctx, `SELECT `+leaseColumns+` FROM leases WHERE id = $1 FOR UPDATE`, leaseID))
	if err != nil {
		return domain.Lease{}, mapPGError(err)
	}
	if !l.IsValidAt(now) {
		return domain.Lease{}, domain.ErrLeaseExpired
	}
	updated, err := scanLease(tx.QueryRow(ctx, `
		UPDATE leases SET secret_hash = $2 WHERE id = $1 RETURNING `+leaseColumns,
		leaseID, newSecretHash,
	))
	if err != nil {
		return domain.Lease{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Lease{}, err
	}
	return updated, nil
}

func (r *LeaseRepo) FindQueueByRequestID(ctx context.Context, callerSPIFFEID, requestID string) (domain.QueueEntry, int, bool, error) {
	row := r.pool.QueryRow(ctx, `
		SELECT `+queueColumns+` FROM wait_queue
		WHERE caller_spiffe_id = $1 AND request_id = $2
	`, callerSPIFFEID, requestID)
	q, err := scanQueueEntry(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.QueueEntry{}, 0, false, nil
	}
	if err != nil {
		return domain.QueueEntry{}, 0, false, err
	}
	pos := 0
	if q.Status == domain.QueueWaiting {
		if err := r.pool.QueryRow(ctx, `
			SELECT COUNT(*) FROM wait_queue
			WHERE status = 'waiting' AND (created_at < $1 OR (created_at = $1 AND id <= $2))
		`, q.CreatedAt, q.ID).Scan(&pos); err != nil {
			return domain.QueueEntry{}, 0, false, err
		}
	}
	return q, pos, true, nil
}

func (r *LeaseRepo) RotateQueueSecret(ctx context.Context, queueID string, newSecretHash []byte, now time.Time) (domain.QueueEntry, int, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return domain.QueueEntry{}, 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	q, err := scanQueueEntry(tx.QueryRow(ctx, `SELECT `+queueColumns+` FROM wait_queue WHERE id = $1 FOR UPDATE`, queueID))
	if err != nil {
		return domain.QueueEntry{}, 0, mapPGError(err)
	}
	if q.Status != domain.QueueWaiting && q.Status != domain.QueueAssigned {
		return domain.QueueEntry{}, 0, fmt.Errorf("%w: 順番待ちは既に終了している", domain.ErrConflict)
	}
	updated, err := scanQueueEntry(tx.QueryRow(ctx, `
		UPDATE wait_queue SET queue_secret_hash = $2, updated_at = $3 WHERE id = $1 RETURNING `+queueColumns,
		queueID, newSecretHash, now,
	))
	if err != nil {
		return domain.QueueEntry{}, 0, err
	}
	pos := 0
	if updated.Status == domain.QueueWaiting {
		if err := tx.QueryRow(ctx, `
			SELECT COUNT(*) FROM wait_queue
			WHERE status = 'waiting' AND (created_at < $1 OR (created_at = $1 AND id <= $2))
		`, updated.CreatedAt, updated.ID).Scan(&pos); err != nil {
			return domain.QueueEntry{}, 0, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.QueueEntry{}, 0, err
	}
	return updated, pos, nil
}

func (r *LeaseRepo) ClaimAssignedQueue(ctx context.Context, queueID string, expectedSecretHash []byte, leaseID string, leaseSecretHash []byte, claimRequestID string, now time.Time, idleTTL time.Duration) (usecase.AcquireTxResult, error) {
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
	if q.Status == domain.QueueClaimed && claimRequestID != "" && q.AssignedDeviceID != nil {
		existing, lerr := scanLease(tx.QueryRow(ctx, `
			SELECT `+leaseColumns+` FROM leases
			WHERE caller_spiffe_id = $1 AND request_id = $2 AND device_id = $3
			FOR UPDATE
		`, q.CallerSPIFFEID, claimRequestID, *q.AssignedDeviceID))
		if lerr == nil {
			if !existing.IsValidAt(now) {
				return usecase.AcquireTxResult{}, domain.ErrLeaseExpired
			}
			dev, derr := scanDevice(tx.QueryRow(ctx, `SELECT `+deviceColumns+` FROM devices WHERE id = $1`, existing.DeviceID))
			if derr != nil {
				return usecase.AcquireTxResult{}, mapPGError(derr)
			}
			updated, uerr := scanLease(tx.QueryRow(ctx, `
				UPDATE leases SET secret_hash = $2 WHERE id = $1 RETURNING `+leaseColumns,
				existing.ID, leaseSecretHash,
			))
			if uerr != nil {
				return usecase.AcquireTxResult{}, uerr
			}
			if err := tx.Commit(ctx); err != nil {
				return usecase.AcquireTxResult{}, err
			}
			return usecase.AcquireTxResult{Lease: updated, Device: dev}, nil
		}
		if !errors.Is(lerr, pgx.ErrNoRows) {
			return usecase.AcquireTxResult{}, lerr
		}
	}
	if q.Status != domain.QueueAssigned || q.AssignedDeviceID == nil {
		return usecase.AcquireTxResult{}, fmt.Errorf("%w: まだ割り当てられていない", domain.ErrConflict)
	}
	if q.ClaimExpiresAt != nil && !q.ClaimExpiresAt.After(now) {
		if _, err := tx.Exec(ctx, `
			UPDATE wait_queue
			SET status = 'expired', assigned_device_id = NULL, claim_expires_at = NULL, updated_at = $2
			WHERE id = $1
		`, queueID, now); err != nil {
			return usecase.AcquireTxResult{}, err
		}
		if err := tx.Commit(ctx); err != nil {
			return usecase.AcquireTxResult{}, err
		}
		return usecase.AcquireTxResult{}, fmt.Errorf("%w: 受取期限が切れている", domain.ErrConflict)
	}

	dev, err := scanDevice(tx.QueryRow(ctx, `SELECT `+deviceColumns+` FROM devices WHERE id = $1 FOR UPDATE`, *q.AssignedDeviceID))
	if err != nil {
		return usecase.AcquireTxResult{}, mapPGError(err)
	}
	leased, err := hasActiveLeaseTx(ctx, tx, dev.ID)
	if err != nil {
		return usecase.AcquireTxResult{}, err
	}
	reserved, err := hasActiveReservationTx(ctx, tx, dev.ID, now)
	if err != nil {
		return usecase.AcquireTxResult{}, err
	}
	nextRes, err := nextReservationStartTx(ctx, tx, dev.ID, now)
	if err != nil {
		return usecase.AcquireTxResult{}, err
	}
	expiresAt := domain.ComputeLeaseExpiry(now, idleTTL, nextRes)
	if !dev.CanAutoLease() || leased || reserved || !expiresAt.After(now) {
		if _, err := tx.Exec(ctx, `
			UPDATE wait_queue
			SET status = 'waiting', assigned_device_id = NULL, claim_expires_at = NULL, heartbeat_at = $2, updated_at = $2
			WHERE id = $1
		`, queueID, now); err != nil {
			return usecase.AcquireTxResult{}, err
		}
		if err := tx.Commit(ctx); err != nil {
			return usecase.AcquireTxResult{}, err
		}
		return usecase.AcquireTxResult{}, domain.ErrNoDeviceReady
	}

	lease, err := scanLease(tx.QueryRow(ctx, `
		INSERT INTO leases (`+leaseColumns+`)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,NULL)
		RETURNING `+leaseColumns,
		leaseID, dev.ID, q.App, q.Branch, q.RequestedTags,
		q.CallerSPIFFEID, claimRequestID, leaseSecretHash, string(domain.LeaseActive), string(domain.LeaseEndNone),
		now, now, expiresAt,
	))
	if err != nil {
		return usecase.AcquireTxResult{}, mapPGError(err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE wait_queue
		SET status = 'claimed', claim_expires_at = NULL, updated_at = $2
		WHERE id = $1
	`, queueID, now); err != nil {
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
		UPDATE wait_queue
		SET status = 'cancelled', assigned_device_id = NULL, claim_expires_at = NULL, updated_at = $2
		WHERE id = $1
	`, queueID, now); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (r *LeaseRepo) ForceCancelQueueEntry(ctx context.Context, queueID string, now time.Time) error {
	tag, err := r.pool.Exec(ctx, `
		UPDATE wait_queue
		SET status = 'cancelled', assigned_device_id = NULL, claim_expires_at = NULL, updated_at = $2
		WHERE id = $1 AND status IN ('waiting', 'assigned')
	`, queueID, now)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return domain.ErrNotFound
	}
	return nil
}
