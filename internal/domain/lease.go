package domain

import "time"

// LeaseStatus は貸出の状態である。
type LeaseStatus string

const (
	LeaseActive    LeaseStatus = "active"
	LeaseReleased  LeaseStatus = "released"
	LeaseExpired   LeaseStatus = "expired"
	LeasePreempted LeaseStatus = "preempted"
)

// LeaseEndedReason は貸出終了の理由である。
type LeaseEndedReason string

const (
	LeaseEndNone               LeaseEndedReason = ""
	LeaseEndReleased           LeaseEndedReason = "released"
	LeaseEndIdleTimeout        LeaseEndedReason = "idle_timeout"
	LeaseEndReservationStarted LeaseEndedReason = "reservation_started"
	LeaseEndDeviceDeleted      LeaseEndedReason = "device_deleted"
	LeaseEndDeviceDisabled     LeaseEndedReason = "device_disabled"
)

// Lease はデバイスの貸出記録である。
// SecretHash には平文の秘密値ではなく SHA-256 ハッシュを保持する。
type Lease struct {
	ID             string
	DeviceID       string
	App            string
	Branch         string
	RequestedTags  []string
	CallerSPIFFEID string
	RequestID      string
	SecretHash     []byte
	Status         LeaseStatus
	EndedReason    LeaseEndedReason
	StartedAt      time.Time
	LastActivityAt time.Time
	ExpiresAt      time.Time
	EndedAt        *time.Time
}

// IsValidAt は指定時刻において貸出が有効かを返す。
func (l Lease) IsValidAt(now time.Time) bool {
	return l.Status == LeaseActive && now.Before(l.ExpiresAt)
}

// QueueStatus は順番待ちエントリの状態である。
type QueueStatus string

const (
	QueueWaiting   QueueStatus = "waiting"
	QueueAssigned  QueueStatus = "assigned"
	QueueClaimed   QueueStatus = "claimed"
	QueueCancelled QueueStatus = "cancelled"
	QueueExpired   QueueStatus = "expired"
)

// QueueEntry は空きが無いときの順番待ち記録である。
type QueueEntry struct {
	ID               string
	App              string
	Branch           string
	RequestedTags    []string
	CallerSPIFFEID   string
	RequestID        string
	QueueSecretHash  []byte
	Status           QueueStatus
	AssignedDeviceID *string
	HeartbeatAt      time.Time
	ClaimExpiresAt   *time.Time
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// ComputeLeaseExpiry はアイドルタイムアウトと次の予約開始時刻から有効期限を算出する。
func ComputeLeaseExpiry(now time.Time, idleTTL time.Duration, nextReservationStart *time.Time) time.Time {
	exp := now.Add(idleTTL)
	if nextReservationStart != nil && nextReservationStart.Before(exp) {
		return *nextReservationStart
	}
	return exp
}
