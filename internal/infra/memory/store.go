package memory

import (
	"context"
	"crypto/subtle"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/k-wa-wa/nuage-device-farm/internal/domain"
	"github.com/k-wa-wa/nuage-device-farm/internal/usecase"
)

// Store は単体テスト・E2E テスト・手元デモ (devstack) 用のインメモリストアである。
// 全操作を単一 mutex で直列化し、PostgreSQL 実装と同じ契約を満たす。
type Store struct {
	mu           sync.Mutex
	devices      map[string]domain.Device
	leases       map[string]domain.Lease
	reservations map[string]domain.Reservation
	queue        map[string]domain.QueueEntry
}

// NewStore は新しいインメモリストアを生成する。
func NewStore() *Store {
	return &Store{
		devices:      make(map[string]domain.Device),
		leases:       make(map[string]domain.Lease),
		reservations: make(map[string]domain.Reservation),
		queue:        make(map[string]domain.QueueEntry),
	}
}

// DeviceRepo 実装
func (s *Store) Create(_ context.Context, d domain.Device) (domain.Device, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, cur := range s.devices {
		if cur.Name == d.Name || cur.Hostname == d.Hostname {
			return domain.Device{}, fmt.Errorf("%w: 名前またはホスト名が重複している", domain.ErrConflict)
		}
	}
	d.Tags = append([]string(nil), d.Tags...)
	s.devices[d.ID] = d
	return d, nil
}

func (s *Store) GetByID(_ context.Context, id string) (domain.Device, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.devices[id]
	if !ok {
		return domain.Device{}, domain.ErrNotFound
	}
	d.Tags = append([]string(nil), d.Tags...)
	return d, nil
}

func (s *Store) List(_ context.Context) ([]domain.Device, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]domain.Device, 0, len(s.devices))
	for _, d := range s.devices {
		d.Tags = append([]string(nil), d.Tags...)
		out = append(out, d)
	}
	slices.SortFunc(out, func(a, b domain.Device) int {
		if c := strings.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out, nil
}

func (s *Store) Update(_ context.Context, d domain.Device) (domain.Device, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.devices[d.ID]
	if !ok {
		return domain.Device{}, domain.ErrNotFound
	}
	for id, other := range s.devices {
		if id == d.ID {
			continue
		}
		if other.Name == d.Name || other.Hostname == d.Hostname {
			return domain.Device{}, fmt.Errorf("%w: 名前またはホスト名が重複している", domain.ErrConflict)
		}
	}
	cur.Name = d.Name
	cur.Hostname = d.Hostname
	cur.DeviceType = d.DeviceType
	cur.Tags = append([]string(nil), d.Tags...)
	cur.Network = d.Network
	cur.UpdatedAt = d.UpdatedAt
	s.devices[d.ID] = cur
	return cur, nil
}

func (s *Store) Delete(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.devices[id]; !ok {
		return domain.ErrNotFound
	}
	delete(s.devices, id)
	for lid, l := range s.leases {
		if l.DeviceID == id {
			delete(s.leases, lid)
		}
	}
	for rid, r := range s.reservations {
		if r.DeviceID == id {
			delete(s.reservations, rid)
		}
	}
	for qid, q := range s.queue {
		if q.AssignedDeviceID != nil && *q.AssignedDeviceID == id {
			q.AssignedDeviceID = nil
			if q.Status == domain.QueueAssigned {
				q.Status = domain.QueueWaiting
			}
			s.queue[qid] = q
		}
	}
	return nil
}

func (s *Store) UpdateHealth(_ context.Context, id string, status domain.HealthStatus, errKind domain.HealthErrorKind, msg string, checkedAt time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.devices[id]
	if !ok {
		return domain.ErrNotFound
	}
	d.HealthStatus = status
	d.HealthErrorKind = errKind
	d.HealthMessage = msg
	t := checkedAt
	d.LastCheckedAt = &t
	d.UpdatedAt = checkedAt
	s.devices[id] = d
	return nil
}

func (s *Store) SetDisabled(_ context.Context, id string, disabled bool, updatedAt time.Time) (domain.Device, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.devices[id]
	if !ok {
		return domain.Device{}, domain.ErrNotFound
	}
	d.Disabled = disabled
	d.UpdatedAt = updatedAt
	s.devices[id] = d
	return d, nil
}

func (s *Store) SetNeedsAttention(_ context.Context, id string, needs bool, reason string, updatedAt time.Time) (domain.Device, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.devices[id]
	if !ok {
		return domain.Device{}, domain.ErrNotFound
	}
	d.NeedsAttention = needs
	d.AttentionReason = reason
	d.UpdatedAt = updatedAt
	s.devices[id] = d
	return d, nil
}

func (s *Store) hasActiveLeaseLocked(deviceID string) bool {
	for _, l := range s.leases {
		if l.DeviceID == deviceID && l.Status == domain.LeaseActive {
			return true
		}
	}
	return false
}

func (s *Store) hasActiveReservationLocked(deviceID string, now time.Time) bool {
	for _, r := range s.reservations {
		if r.DeviceID == deviceID && r.IsActiveAt(now) {
			return true
		}
	}
	return false
}

func (s *Store) hasAssignedQueueLocked(deviceID string, now time.Time) bool {
	for id, q := range s.queue {
		if q.Status != domain.QueueAssigned || q.AssignedDeviceID == nil || *q.AssignedDeviceID != deviceID {
			continue
		}
		if q.ClaimExpiresAt != nil && !q.ClaimExpiresAt.After(now) {
			q.Status = domain.QueueExpired
			q.AssignedDeviceID = nil
			q.ClaimExpiresAt = nil
			q.UpdatedAt = now
			s.queue[id] = q
			continue
		}
		return true
	}
	return false
}

func (s *Store) nextReservationStartLocked(deviceID string, now time.Time) *time.Time {
	var best *time.Time
	for _, r := range s.reservations {
		if r.DeviceID != deviceID || r.ReleasedAt != nil || !r.StartsAt.After(now) {
			continue
		}
		if best == nil || r.StartsAt.Before(*best) {
			t := r.StartsAt
			best = &t
		}
	}
	return best
}

// LeaseStore は Store の LeaseRepository 実装を返すアダプタ（同名メソッド conflict 回避用）。
type LeaseStore struct{ s *Store }

// LeaseRepo は LeaseRepository 実装を返す。
func (s *Store) LeaseRepo() usecase.LeaseRepository { return &LeaseStore{s: s} }

// ReservationStore は Store の ReservationRepository 実装を返すアダプタ。
type ReservationStore struct{ s *Store }

// ReservationRepo は ReservationRepository 実装を返す。
func (s *Store) ReservationRepo() usecase.ReservationRepository { return &ReservationStore{s: s} }

func (ls *LeaseStore) TryAcquire(_ context.Context, in usecase.AcquireTxInput) (usecase.AcquireTxResult, error) {
	s := ls.s
	s.mu.Lock()
	defer s.mu.Unlock()

	if in.RequestID != "" {
		for _, cur := range s.leases {
			if cur.CallerSPIFFEID == in.CallerSPIFFEID && cur.RequestID == in.RequestID {
				return usecase.AcquireTxResult{}, fmt.Errorf("%w: 重複する request_id である", domain.ErrConflict)
			}
		}
	}
	var candidates []domain.Device
	for _, d := range s.devices {
		if !d.CanAutoLease() || !d.HasAllTags(in.RequestedTags) {
			continue
		}
		if s.hasActiveLeaseLocked(d.ID) || s.hasActiveReservationLocked(d.ID, in.Now) || s.hasAssignedQueueLocked(d.ID, in.Now) {
			continue
		}
		candidates = append(candidates, d)
	}
	if len(candidates) == 0 {
		return usecase.AcquireTxResult{}, domain.ErrNoDeviceReady
	}
	slices.SortFunc(candidates, func(a, b domain.Device) int {
		na := s.nextReservationStartLocked(a.ID, in.Now)
		nb := s.nextReservationStartLocked(b.ID, in.Now)
		switch {
		case na == nil && nb != nil:
			return -1
		case na != nil && nb == nil:
			return 1
		case na != nil && nb != nil:
			if c := nb.Compare(*na); c != 0 {
				return c
			}
		}
		return strings.Compare(a.Name, b.Name)
	})
	dev := candidates[0]
	nextRes := s.nextReservationStartLocked(dev.ID, in.Now)
	exp := domain.ComputeLeaseExpiry(in.Now, in.IdleTTL, nextRes)
	if !exp.After(in.Now) {
		return usecase.AcquireTxResult{}, domain.ErrNoDeviceReady
	}
	lease := domain.Lease{
		ID:             in.LeaseID,
		DeviceID:       dev.ID,
		App:            in.App,
		Branch:         in.Branch,
		RequestedTags:  append([]string(nil), in.RequestedTags...),
		CallerSPIFFEID: in.CallerSPIFFEID,
		RequestID:      in.RequestID,
		SecretHash:     append([]byte(nil), in.SecretHash...),
		Status:         domain.LeaseActive,
		StartedAt:      in.Now,
		LastActivityAt: in.Now,
		ExpiresAt:      exp,
	}
	s.leases[lease.ID] = lease
	return usecase.AcquireTxResult{Lease: lease, Device: dev}, nil
}

func (ls *LeaseStore) GetByID(_ context.Context, id string) (domain.Lease, error) {
	ls.s.mu.Lock()
	defer ls.s.mu.Unlock()
	l, ok := ls.s.leases[id]
	if !ok {
		return domain.Lease{}, domain.ErrNotFound
	}
	return l, nil
}

func (ls *LeaseStore) ListActive(_ context.Context) ([]domain.Lease, error) {
	ls.s.mu.Lock()
	defer ls.s.mu.Unlock()
	var out []domain.Lease
	for _, l := range ls.s.leases {
		if l.Status == domain.LeaseActive {
			out = append(out, l)
		}
	}
	slices.SortFunc(out, func(a, b domain.Lease) int { return a.StartedAt.Compare(b.StartedAt) })
	return out, nil
}

func (ls *LeaseStore) ListRecent(_ context.Context, limit int) ([]domain.Lease, error) {
	ls.s.mu.Lock()
	defer ls.s.mu.Unlock()
	if limit <= 0 {
		limit = 50
	}
	out := make([]domain.Lease, 0, len(ls.s.leases))
	for _, l := range ls.s.leases {
		out = append(out, l)
	}
	slices.SortFunc(out, func(a, b domain.Lease) int { return b.StartedAt.Compare(a.StartedAt) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (ls *LeaseStore) renewLocked(id string, now time.Time, idleTTL time.Duration) (domain.Lease, error) {
	s := ls.s
	l, ok := s.leases[id]
	if !ok {
		return domain.Lease{}, domain.ErrNotFound
	}
	if !l.IsValidAt(now) || s.hasActiveReservationLocked(l.DeviceID, now) {
		return domain.Lease{}, domain.ErrLeaseExpired
	}
	nextRes := s.nextReservationStartLocked(l.DeviceID, now)
	exp := domain.ComputeLeaseExpiry(now, idleTTL, nextRes)
	if !exp.After(now) {
		return domain.Lease{}, domain.ErrLeaseExpired
	}
	l.LastActivityAt = now
	l.ExpiresAt = exp
	s.leases[id] = l
	return l, nil
}

func (ls *LeaseStore) Renew(_ context.Context, id string, now time.Time, idleTTL time.Duration) (domain.Lease, error) {
	ls.s.mu.Lock()
	defer ls.s.mu.Unlock()
	return ls.renewLocked(id, now, idleTTL)
}

func (ls *LeaseStore) TouchActivity(_ context.Context, id string, now time.Time, idleTTL time.Duration) error {
	ls.s.mu.Lock()
	defer ls.s.mu.Unlock()
	_, err := ls.renewLocked(id, now, idleTTL)
	return err
}

func (ls *LeaseStore) EndLease(_ context.Context, id string, status domain.LeaseStatus, reason domain.LeaseEndedReason, now time.Time, markNeedsAttention bool, attentionReason string) (domain.Lease, error) {
	s := ls.s
	s.mu.Lock()
	defer s.mu.Unlock()
	l, ok := s.leases[id]
	if !ok || l.Status != domain.LeaseActive {
		return domain.Lease{}, domain.ErrNotFound
	}
	l.Status = status
	l.EndedReason = reason
	t := now
	l.EndedAt = &t
	s.leases[id] = l
	if markNeedsAttention {
		if d, exists := s.devices[l.DeviceID]; exists {
			d.NeedsAttention = true
			d.AttentionReason = attentionReason
			d.UpdatedAt = now
			s.devices[l.DeviceID] = d
		}
	}
	return l, nil
}

func (ls *LeaseStore) EndExpiredAndPreempted(_ context.Context, now time.Time) ([]usecase.EndedLeaseEvent, error) {
	s := ls.s
	s.mu.Lock()
	defer s.mu.Unlock()
	var events []usecase.EndedLeaseEvent
	for id, l := range s.leases {
		if l.Status != domain.LeaseActive {
			continue
		}
		preempted := s.hasActiveReservationLocked(l.DeviceID, now)
		if !preempted && now.Before(l.ExpiresAt) {
			continue
		}
		status := domain.LeaseExpired
		reason := domain.LeaseEndIdleTimeout
		att := "返却されずにタイムアウト失効したため確認が必要"
		if preempted {
			status = domain.LeasePreempted
			reason = domain.LeaseEndReservationStarted
			att = "予約開始に伴い返却前に終了したため確認が必要"
		}
		l.Status = status
		l.EndedReason = reason
		t := now
		l.EndedAt = &t
		s.leases[id] = l
		if d, exists := s.devices[l.DeviceID]; exists {
			d.NeedsAttention = true
			d.AttentionReason = att
			d.UpdatedAt = now
			s.devices[l.DeviceID] = d
		}
		events = append(events, usecase.EndedLeaseEvent{
			LeaseID:  l.ID,
			DeviceID: l.DeviceID,
			Status:   status,
			Reason:   reason,
		})
	}
	return events, nil
}

func (ls *LeaseStore) ShortenActiveLeasesForReservation(_ context.Context, deviceID string, startsAt time.Time, now time.Time) ([]usecase.EndedLeaseEvent, error) {
	s := ls.s
	s.mu.Lock()
	defer s.mu.Unlock()
	var events []usecase.EndedLeaseEvent
	for id, l := range s.leases {
		if l.DeviceID != deviceID || l.Status != domain.LeaseActive {
			continue
		}
		if !startsAt.After(now) {
			l.Status = domain.LeasePreempted
			l.EndedReason = domain.LeaseEndReservationStarted
			t := now
			l.EndedAt = &t
			s.leases[id] = l
			if d, exists := s.devices[deviceID]; exists {
				d.NeedsAttention = true
				d.AttentionReason = "予約開始に伴い返却前に終了したため確認が必要"
				d.UpdatedAt = now
				s.devices[deviceID] = d
			}
			events = append(events, usecase.EndedLeaseEvent{
				LeaseID:  l.ID,
				DeviceID: deviceID,
				Status:   domain.LeasePreempted,
				Reason:   domain.LeaseEndReservationStarted,
			})
		} else if l.ExpiresAt.After(startsAt) {
			l.ExpiresAt = startsAt
			s.leases[id] = l
		}
	}
	return events, nil
}

func (ls *LeaseStore) EndActiveLeasesForDevice(_ context.Context, deviceID string, status domain.LeaseStatus, reason domain.LeaseEndedReason, now time.Time, markNeedsAttention bool, attentionReason string) ([]usecase.EndedLeaseEvent, error) {
	s := ls.s
	s.mu.Lock()
	defer s.mu.Unlock()
	var events []usecase.EndedLeaseEvent
	for id, l := range s.leases {
		if l.DeviceID != deviceID || l.Status != domain.LeaseActive {
			continue
		}
		l.Status = status
		l.EndedReason = reason
		t := now
		l.EndedAt = &t
		s.leases[id] = l
		events = append(events, usecase.EndedLeaseEvent{
			LeaseID:  l.ID,
			DeviceID: deviceID,
			Status:   status,
			Reason:   reason,
		})
	}
	if markNeedsAttention && len(events) > 0 {
		if d, exists := s.devices[deviceID]; exists {
			d.NeedsAttention = true
			d.AttentionReason = attentionReason
			d.UpdatedAt = now
			s.devices[deviceID] = d
		}
	}
	return events, nil
}

func (ls *LeaseStore) queuePositionLocked(q domain.QueueEntry) int {
	if q.Status != domain.QueueWaiting {
		return 0
	}
	pos := 0
	for _, cur := range ls.s.queue {
		if cur.Status != domain.QueueWaiting {
			continue
		}
		if cur.CreatedAt.Before(q.CreatedAt) || (cur.CreatedAt.Equal(q.CreatedAt) && cur.ID <= q.ID) {
			pos++
		}
	}
	return pos
}

func (ls *LeaseStore) Enqueue(_ context.Context, entry domain.QueueEntry) (domain.QueueEntry, int, error) {
	ls.s.mu.Lock()
	defer ls.s.mu.Unlock()
	if entry.RequestID != "" {
		for _, cur := range ls.s.queue {
			if cur.CallerSPIFFEID == entry.CallerSPIFFEID && cur.RequestID == entry.RequestID {
				return domain.QueueEntry{}, 0, fmt.Errorf("%w: 重複する request_id である", domain.ErrConflict)
			}
		}
	}
	entry.Status = domain.QueueWaiting
	if entry.HeartbeatAt.IsZero() {
		entry.HeartbeatAt = entry.CreatedAt
	}
	entry.ClaimExpiresAt = nil
	entry.RequestedTags = append([]string(nil), entry.RequestedTags...)
	ls.s.queue[entry.ID] = entry
	return entry, ls.queuePositionLocked(entry), nil
}

func (ls *LeaseStore) FindLeaseByRequestID(_ context.Context, callerSPIFFEID, requestID string) (domain.Lease, bool, error) {
	ls.s.mu.Lock()
	defer ls.s.mu.Unlock()
	for _, l := range ls.s.leases {
		if l.CallerSPIFFEID == callerSPIFFEID && l.RequestID == requestID {
			return l, true, nil
		}
	}
	return domain.Lease{}, false, nil
}

func (ls *LeaseStore) RotateLeaseSecret(_ context.Context, leaseID string, newSecretHash []byte, now time.Time) (domain.Lease, error) {
	ls.s.mu.Lock()
	defer ls.s.mu.Unlock()
	l, ok := ls.s.leases[leaseID]
	if !ok {
		return domain.Lease{}, domain.ErrNotFound
	}
	if !l.IsValidAt(now) {
		return domain.Lease{}, domain.ErrLeaseExpired
	}
	l.SecretHash = append([]byte(nil), newSecretHash...)
	ls.s.leases[leaseID] = l
	return l, nil
}

func (ls *LeaseStore) FindQueueByRequestID(_ context.Context, callerSPIFFEID, requestID string) (domain.QueueEntry, int, bool, error) {
	ls.s.mu.Lock()
	defer ls.s.mu.Unlock()
	for _, q := range ls.s.queue {
		if q.CallerSPIFFEID == callerSPIFFEID && q.RequestID == requestID {
			return q, ls.queuePositionLocked(q), true, nil
		}
	}
	return domain.QueueEntry{}, 0, false, nil
}

func (ls *LeaseStore) RotateQueueSecret(_ context.Context, queueID string, newSecretHash []byte, now time.Time) (domain.QueueEntry, int, error) {
	ls.s.mu.Lock()
	defer ls.s.mu.Unlock()
	q, ok := ls.s.queue[queueID]
	if !ok {
		return domain.QueueEntry{}, 0, domain.ErrNotFound
	}
	if q.Status != domain.QueueWaiting && q.Status != domain.QueueAssigned {
		return domain.QueueEntry{}, 0, fmt.Errorf("%w: 順番待ちは既に終了している", domain.ErrConflict)
	}
	q.QueueSecretHash = append([]byte(nil), newSecretHash...)
	q.UpdatedAt = now
	ls.s.queue[queueID] = q
	return q, ls.queuePositionLocked(q), nil
}

func (ls *LeaseStore) GetQueueEntry(_ context.Context, id string) (domain.QueueEntry, int, error) {
	ls.s.mu.Lock()
	defer ls.s.mu.Unlock()
	q, ok := ls.s.queue[id]
	if !ok {
		return domain.QueueEntry{}, 0, domain.ErrNotFound
	}
	return q, ls.queuePositionLocked(q), nil
}

func (ls *LeaseStore) TouchQueueHeartbeat(_ context.Context, queueID string, now time.Time) error {
	ls.s.mu.Lock()
	defer ls.s.mu.Unlock()
	q, ok := ls.s.queue[queueID]
	if !ok || q.Status != domain.QueueWaiting {
		return nil
	}
	q.HeartbeatAt = now
	q.UpdatedAt = now
	ls.s.queue[queueID] = q
	return nil
}

func (ls *LeaseStore) ListWaitingQueue(_ context.Context) ([]domain.QueueEntry, error) {
	ls.s.mu.Lock()
	defer ls.s.mu.Unlock()
	var out []domain.QueueEntry
	for _, q := range ls.s.queue {
		if q.Status == domain.QueueWaiting || q.Status == domain.QueueAssigned {
			out = append(out, q)
		}
	}
	slices.SortFunc(out, func(a, b domain.QueueEntry) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out, nil
}

func (ls *LeaseStore) AssignWaitingQueue(_ context.Context, now time.Time, waitTTL, claimTTL time.Duration) error {
	s := ls.s
	s.mu.Lock()
	defer s.mu.Unlock()

	if waitTTL > 0 {
		waitCutoff := now.Add(-waitTTL)
		for id, q := range s.queue {
			if q.Status == domain.QueueWaiting && !q.HeartbeatAt.After(waitCutoff) {
				q.Status = domain.QueueExpired
				q.AssignedDeviceID = nil
				q.ClaimExpiresAt = nil
				q.UpdatedAt = now
				s.queue[id] = q
			}
		}
	}

	for id, q := range s.queue {
		if q.Status != domain.QueueAssigned {
			continue
		}
		if q.ClaimExpiresAt != nil && !q.ClaimExpiresAt.After(now) {
			q.Status = domain.QueueExpired
			q.AssignedDeviceID = nil
			q.ClaimExpiresAt = nil
			q.UpdatedAt = now
			s.queue[id] = q
			continue
		}
		if q.AssignedDeviceID == nil {
			q.Status = domain.QueueWaiting
			q.ClaimExpiresAt = nil
			q.HeartbeatAt = now
			q.UpdatedAt = now
			s.queue[id] = q
			continue
		}
		d, ok := s.devices[*q.AssignedDeviceID]
		if !ok || !d.CanAutoLease() || s.hasActiveReservationLocked(d.ID, now) {
			q.Status = domain.QueueWaiting
			q.AssignedDeviceID = nil
			q.ClaimExpiresAt = nil
			q.HeartbeatAt = now
			q.UpdatedAt = now
			s.queue[id] = q
		}
	}

	var waiting []domain.QueueEntry
	for _, q := range s.queue {
		if q.Status == domain.QueueWaiting {
			waiting = append(waiting, q)
		}
	}
	slices.SortFunc(waiting, func(a, b domain.QueueEntry) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})

	for _, q := range waiting {
		var devID string
		for _, d := range s.devices {
			if !d.CanAutoLease() || !d.HasAllTags(q.RequestedTags) {
				continue
			}
			if s.hasActiveLeaseLocked(d.ID) || s.hasActiveReservationLocked(d.ID, now) || s.hasAssignedQueueLocked(d.ID, now) {
				continue
			}
			if devID == "" || d.ID < devID {
				devID = d.ID
			}
		}
		if devID == "" {
			continue
		}
		q.Status = domain.QueueAssigned
		idCopy := devID
		q.AssignedDeviceID = &idCopy
		if claimTTL > 0 {
			exp := now.Add(claimTTL)
			q.ClaimExpiresAt = &exp
		} else {
			q.ClaimExpiresAt = nil
		}
		q.UpdatedAt = now
		s.queue[q.ID] = q
	}
	return nil
}

func (ls *LeaseStore) ClaimAssignedQueue(_ context.Context, queueID string, expectedSecretHash []byte, leaseID string, leaseSecretHash []byte, claimRequestID string, now time.Time, idleTTL time.Duration) (usecase.AcquireTxResult, error) {
	s := ls.s
	s.mu.Lock()
	defer s.mu.Unlock()
	q, ok := s.queue[queueID]
	if !ok {
		return usecase.AcquireTxResult{}, domain.ErrNotFound
	}
	if subtle.ConstantTimeCompare(q.QueueSecretHash, expectedSecretHash) != 1 {
		return usecase.AcquireTxResult{}, domain.ErrForbidden
	}
	if q.Status == domain.QueueClaimed && claimRequestID != "" && q.AssignedDeviceID != nil {
		for id, l := range s.leases {
			if l.CallerSPIFFEID == q.CallerSPIFFEID && l.RequestID == claimRequestID && l.DeviceID == *q.AssignedDeviceID {
				if !l.IsValidAt(now) {
					return usecase.AcquireTxResult{}, domain.ErrLeaseExpired
				}
				dev, devOK := s.devices[l.DeviceID]
				if !devOK {
					return usecase.AcquireTxResult{}, domain.ErrNotFound
				}
				l.SecretHash = append([]byte(nil), leaseSecretHash...)
				s.leases[id] = l
				return usecase.AcquireTxResult{Lease: l, Device: dev}, nil
			}
		}
	}
	if q.Status != domain.QueueAssigned || q.AssignedDeviceID == nil {
		return usecase.AcquireTxResult{}, fmt.Errorf("%w: まだ割り当てられていない", domain.ErrConflict)
	}
	if q.ClaimExpiresAt != nil && !q.ClaimExpiresAt.After(now) {
		q.Status = domain.QueueExpired
		q.AssignedDeviceID = nil
		q.ClaimExpiresAt = nil
		q.UpdatedAt = now
		s.queue[queueID] = q
		return usecase.AcquireTxResult{}, fmt.Errorf("%w: 受取期限が切れている", domain.ErrConflict)
	}
	dev, ok := s.devices[*q.AssignedDeviceID]
	nextRes := s.nextReservationStartLocked(dev.ID, now)
	exp := domain.ComputeLeaseExpiry(now, idleTTL, nextRes)
	if !ok || !dev.CanAutoLease() || s.hasActiveLeaseLocked(dev.ID) || s.hasActiveReservationLocked(dev.ID, now) || !exp.After(now) {
		q.Status = domain.QueueWaiting
		q.AssignedDeviceID = nil
		q.ClaimExpiresAt = nil
		q.HeartbeatAt = now
		q.UpdatedAt = now
		s.queue[queueID] = q
		return usecase.AcquireTxResult{}, domain.ErrNoDeviceReady
	}
	lease := domain.Lease{
		ID:             leaseID,
		DeviceID:       dev.ID,
		App:            q.App,
		Branch:         q.Branch,
		RequestedTags:  append([]string(nil), q.RequestedTags...),
		CallerSPIFFEID: q.CallerSPIFFEID,
		RequestID:      claimRequestID,
		SecretHash:     append([]byte(nil), leaseSecretHash...),
		Status:         domain.LeaseActive,
		StartedAt:      now,
		LastActivityAt: now,
		ExpiresAt:      exp,
	}
	s.leases[lease.ID] = lease
	q.Status = domain.QueueClaimed
	q.ClaimExpiresAt = nil
	q.UpdatedAt = now
	s.queue[queueID] = q
	return usecase.AcquireTxResult{Lease: lease, Device: dev}, nil
}

func (ls *LeaseStore) CancelQueueEntry(_ context.Context, queueID string, expectedSecretHash []byte, now time.Time) error {
	s := ls.s
	s.mu.Lock()
	defer s.mu.Unlock()
	q, ok := s.queue[queueID]
	if !ok {
		return domain.ErrNotFound
	}
	if subtle.ConstantTimeCompare(q.QueueSecretHash, expectedSecretHash) != 1 {
		return domain.ErrForbidden
	}
	q.Status = domain.QueueCancelled
	q.AssignedDeviceID = nil
	q.ClaimExpiresAt = nil
	q.UpdatedAt = now
	s.queue[queueID] = q
	return nil
}

func (ls *LeaseStore) ForceCancelQueueEntry(_ context.Context, queueID string, now time.Time) error {
	s := ls.s
	s.mu.Lock()
	defer s.mu.Unlock()
	q, ok := s.queue[queueID]
	if !ok || (q.Status != domain.QueueWaiting && q.Status != domain.QueueAssigned) {
		return domain.ErrNotFound
	}
	q.Status = domain.QueueCancelled
	q.AssignedDeviceID = nil
	q.ClaimExpiresAt = nil
	q.UpdatedAt = now
	s.queue[queueID] = q
	return nil
}

func (rs *ReservationStore) Create(_ context.Context, res domain.Reservation) (domain.Reservation, error) {
	s := rs.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.devices[res.DeviceID]; !ok {
		return domain.Reservation{}, domain.ErrNotFound
	}
	for _, existing := range s.reservations {
		if existing.DeviceID != res.DeviceID || existing.ReleasedAt != nil {
			continue
		}
		if existing.Overlaps(res) {
			return domain.Reservation{}, fmt.Errorf("%w: 既存の予約と時間帯が重なっている", domain.ErrConflict)
		}
	}
	s.reservations[res.ID] = res
	return res, nil
}

func (rs *ReservationStore) GetByID(_ context.Context, id string) (domain.Reservation, error) {
	rs.s.mu.Lock()
	defer rs.s.mu.Unlock()
	r, ok := rs.s.reservations[id]
	if !ok {
		return domain.Reservation{}, domain.ErrNotFound
	}
	return r, nil
}

func (rs *ReservationStore) ListActiveAndUpcoming(_ context.Context, now time.Time) ([]domain.Reservation, error) {
	rs.s.mu.Lock()
	defer rs.s.mu.Unlock()
	var out []domain.Reservation
	for _, r := range rs.s.reservations {
		if r.IsUpcomingOrActiveAt(now) {
			out = append(out, r)
		}
	}
	slices.SortFunc(out, func(a, b domain.Reservation) int { return a.StartsAt.Compare(b.StartsAt) })
	return out, nil
}

func (rs *ReservationStore) ListByDevice(_ context.Context, deviceID string, now time.Time) ([]domain.Reservation, error) {
	rs.s.mu.Lock()
	defer rs.s.mu.Unlock()
	var out []domain.Reservation
	for _, r := range rs.s.reservations {
		if r.DeviceID == deviceID && r.IsUpcomingOrActiveAt(now) {
			out = append(out, r)
		}
	}
	slices.SortFunc(out, func(a, b domain.Reservation) int { return a.StartsAt.Compare(b.StartsAt) })
	return out, nil
}

func (rs *ReservationStore) Release(_ context.Context, id string, now time.Time) (domain.Reservation, error) {
	rs.s.mu.Lock()
	defer rs.s.mu.Unlock()
	r, ok := rs.s.reservations[id]
	if !ok || r.ReleasedAt != nil {
		return domain.Reservation{}, domain.ErrNotFound
	}
	t := now
	r.ReleasedAt = &t
	rs.s.reservations[id] = r
	return r, nil
}
