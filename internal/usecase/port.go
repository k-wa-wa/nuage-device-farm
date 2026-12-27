package usecase

import (
	"context"
	"io"
	"net"
	"net/netip"
	"time"

	"github.com/k-wa-wa/nuage-device-farm/internal/domain"
)

// TokenVerifier は JWT-SVID を検証し、呼び出し元の SPIFFE ID (sub) を返す。
type TokenVerifier interface {
	Verify(ctx context.Context, rawToken string) (string, error)
}

// HealthCheckResult は中継役が返した死活監視の結果である。
type HealthCheckResult struct {
	Healthy   bool
	ErrorKind domain.HealthErrorKind
	Message   string
}

// RelayClient は予約サーバーから中継役（egress-gateway）を呼ぶポートである。
type RelayClient interface {
	CheckHealth(ctx context.Context, network, hostname, deviceType string) (HealthCheckResult, error)
	Discover(ctx context.Context, network string) ([]domain.DiscoveredDevice, error)
	DialForward(ctx context.Context, network, hostname, deviceType string, port int) (io.ReadWriteCloser, error)
}

// ForwardHub は貸出ごとの進行中の中継接続を管理し、返却・失効・予約開始時に即切断する。
type ForwardHub interface {
	Register(leaseID string, cancel context.CancelFunc) (unregister func())
	Disconnect(leaseID string) int
}

// DeviceRepository はデバイスの永続化ポートである。
type DeviceRepository interface {
	Create(ctx context.Context, d domain.Device) (domain.Device, error)
	GetByID(ctx context.Context, id string) (domain.Device, error)
	List(ctx context.Context) ([]domain.Device, error)
	Update(ctx context.Context, d domain.Device) (domain.Device, error)
	Delete(ctx context.Context, id string) error
	UpdateHealth(ctx context.Context, id string, status domain.HealthStatus, errKind domain.HealthErrorKind, msg string, checkedAt time.Time) error
	SetDisabled(ctx context.Context, id string, disabled bool, updatedAt time.Time) (domain.Device, error)
	SetNeedsAttention(ctx context.Context, id string, needs bool, reason string, updatedAt time.Time) (domain.Device, error)
}

// AcquireTxInput はトランザクション内で空き台を選んで貸出を作る入力である。
type AcquireTxInput struct {
	LeaseID        string
	App            string
	Branch         string
	RequestedTags  []string
	CallerSPIFFEID string
	RequestID      string
	SecretHash     []byte
	Now            time.Time
	IdleTTL        time.Duration
}

// AcquireTxResult は貸出トランザクションの結果である。
type AcquireTxResult struct {
	Lease  domain.Lease
	Device domain.Device
}

// LeaseRepository は貸出と順番待ちの永続化ポートである。
type LeaseRepository interface {
	TryAcquire(ctx context.Context, in AcquireTxInput) (AcquireTxResult, error)
	GetByID(ctx context.Context, id string) (domain.Lease, error)
	ListActive(ctx context.Context) ([]domain.Lease, error)
	ListRecent(ctx context.Context, limit int) ([]domain.Lease, error)
	Renew(ctx context.Context, id string, now time.Time, idleTTL time.Duration) (domain.Lease, error)
	TouchActivity(ctx context.Context, id string, now time.Time, idleTTL time.Duration) error
	EndLease(ctx context.Context, id string, status domain.LeaseStatus, reason domain.LeaseEndedReason, now time.Time, markNeedsAttention bool, attentionReason string) (domain.Lease, error)
	EndExpiredAndPreempted(ctx context.Context, now time.Time) ([]EndedLeaseEvent, error)
	ShortenActiveLeasesForReservation(ctx context.Context, deviceID string, startsAt time.Time, now time.Time) ([]EndedLeaseEvent, error)
	EndActiveLeasesForDevice(ctx context.Context, deviceID string, status domain.LeaseStatus, reason domain.LeaseEndedReason, now time.Time, markNeedsAttention bool, attentionReason string) ([]EndedLeaseEvent, error)

	Enqueue(ctx context.Context, entry domain.QueueEntry) (domain.QueueEntry, int, error)
	GetQueueEntry(ctx context.Context, id string) (domain.QueueEntry, int, error)
	FindLeaseByRequestID(ctx context.Context, callerSPIFFEID, requestID string) (domain.Lease, bool, error)
	RotateLeaseSecret(ctx context.Context, leaseID string, newSecretHash []byte, now time.Time) (domain.Lease, error)
	FindQueueByRequestID(ctx context.Context, callerSPIFFEID, requestID string) (domain.QueueEntry, int, bool, error)
	RotateQueueSecret(ctx context.Context, queueID string, newSecretHash []byte, now time.Time) (domain.QueueEntry, int, error)
	TouchQueueHeartbeat(ctx context.Context, queueID string, now time.Time) error
	ListWaitingQueue(ctx context.Context) ([]domain.QueueEntry, error)
	AssignWaitingQueue(ctx context.Context, now time.Time, waitTTL, claimTTL time.Duration) error
	ClaimAssignedQueue(ctx context.Context, queueID string, expectedSecretHash []byte, leaseID string, leaseSecretHash []byte, claimRequestID string, now time.Time, idleTTL time.Duration) (AcquireTxResult, error)
	CancelQueueEntry(ctx context.Context, queueID string, expectedSecretHash []byte, now time.Time) error
	ForceCancelQueueEntry(ctx context.Context, queueID string, now time.Time) error
}

// EndedLeaseEvent は終了した貸出（通信切断対象）である。
type EndedLeaseEvent struct {
	LeaseID  string
	DeviceID string
	Status   domain.LeaseStatus
	Reason   domain.LeaseEndedReason
}

// ReservationRepository は人間による予約の永続化ポートである。
type ReservationRepository interface {
	Create(ctx context.Context, r domain.Reservation) (domain.Reservation, error)
	GetByID(ctx context.Context, id string) (domain.Reservation, error)
	ListActiveAndUpcoming(ctx context.Context, now time.Time) ([]domain.Reservation, error)
	ListByDevice(ctx context.Context, deviceID string, now time.Time) ([]domain.Reservation, error)
	Release(ctx context.Context, id string, now time.Time) (domain.Reservation, error)
}

// Resolver は 5353/udp 直接問い合わせでホスト名を IP へ解決・探索するポート（中継役用）。
type Resolver interface {
	Resolve(ctx context.Context, hostname string) (netip.Addr, error)
	Invalidate(hostname string)
	Discover(ctx context.Context) ([]domain.DiscoveredDevice, error)
}

// TCPDialer は許可範囲・ポートを再検証してから TCP 接続を張るポート（中継役用）。
type TCPDialer interface {
	Dial(ctx context.Context, addr netip.Addr, deviceType string, port int) (net.Conn, error)
}

// HTTPProber は許可された URL に対する HTTP 死活監視を行うポート（中継役用）。
type HTTPProber interface {
	ProbeHTTP(ctx context.Context, addr netip.Addr, hostname, deviceType string, port int, path string) error
}
