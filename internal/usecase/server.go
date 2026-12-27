package usecase

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/k-wa-wa/nuage-device-farm/internal/domain"
)

// ServerOptions は予約サーバーユースケースの設定である。
type ServerOptions struct {
	Policy        domain.Policy
	Callers       domain.CallerAllowlist
	IdleTTL       time.Duration
	QueueWaitTTL  time.Duration
	QueueClaimTTL time.Duration
	Now           func() time.Time
	ActivityStep  time.Duration
	Logger        *slog.Logger
}

// Server は予約サーバーのアプリケーション操作をまとめた構造体である。
type Server struct {
	policy        domain.Policy
	callers       domain.CallerAllowlist
	devices       DeviceRepository
	leases        LeaseRepository
	reservations  ReservationRepository
	relay         RelayClient
	hub           ForwardHub
	verifier      TokenVerifier
	idleTTL       time.Duration
	queueWaitTTL  time.Duration
	queueClaimTTL time.Duration
	activityStep  time.Duration
	now           func() time.Time
	logger        *slog.Logger
}

// NewServer は予約サーバーのユースケース層を生成する。
func NewServer(
	devices DeviceRepository,
	leases LeaseRepository,
	reservations ReservationRepository,
	relay RelayClient,
	hub ForwardHub,
	verifier TokenVerifier,
	opts ServerOptions,
) *Server {
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	ttl := opts.IdleTTL
	if ttl <= 0 {
		ttl = 60 * time.Minute
	}
	waitTTL := opts.QueueWaitTTL
	if waitTTL <= 0 {
		waitTTL = 5 * time.Minute
	}
	claimTTL := opts.QueueClaimTTL
	if claimTTL <= 0 {
		claimTTL = 2 * time.Minute
	}
	step := opts.ActivityStep
	if step <= 0 {
		step = 30 * time.Second
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &Server{
		policy:        opts.Policy,
		callers:       opts.Callers,
		devices:       devices,
		leases:        leases,
		reservations:  reservations,
		relay:         relay,
		hub:           hub,
		verifier:      verifier,
		idleTTL:       ttl,
		queueWaitTTL:  waitTTL,
		queueClaimTTL: claimTTL,
		activityStep:  step,
		now:           nowFn,
		logger:        logger,
	}
}

func (s *Server) assignWaitingQueue(ctx context.Context, now time.Time) {
	if err := s.leases.AssignWaitingQueue(ctx, now, s.queueWaitTTL, s.queueClaimTTL); err != nil {
		s.logger.Error("順番待ちの割当に失敗した", "err", err)
	}
}

func (s *Server) reconcileBestEffort(ctx context.Context) {
	if _, err := s.Reconcile(ctx); err != nil {
		s.logger.Error("貸出調整に失敗した", "err", err)
	}
}

// Policy は画面表示用の許可情報（編集不可）を返す。
func (s *Server) Policy() domain.Policy {
	return s.policy
}

// Authenticate は JWT-SVID を検証し、許可リストにある呼び出し元を返す。
func (s *Server) Authenticate(ctx context.Context, rawToken string) (domain.CallerIdentity, error) {
	sub, err := s.verifier.Verify(ctx, rawToken)
	if err != nil {
		if errors.Is(err, domain.ErrAuthUnavailable) {
			return domain.CallerIdentity{}, err
		}
		return domain.CallerIdentity{}, fmt.Errorf("%w: %v", domain.ErrUnauthorized, err)
	}
	id, ok := s.callers.Lookup(sub)
	if !ok {
		return domain.CallerIdentity{}, fmt.Errorf("%w: 呼び出し元 %s は許可されていない", domain.ErrForbidden, sub)
	}
	return id, nil
}

// DeviceView は一覧表示用に計算済みのデバイス情報である。
type DeviceView struct {
	Device            domain.Device
	State             domain.DeviceState
	ActiveLease       *domain.Lease
	ActiveReservation *domain.Reservation
	Reservations      []domain.Reservation
}

// Overview は全台の状態・進行中貸出・予約表・順番待ち一覧を返す。
// 秘密値ハッシュは UI/API 出力には含めない（adapter 層 DTO でも除外する）。
func (s *Server) Overview(ctx context.Context) ([]DeviceView, []domain.QueueEntry, error) {
	now := s.now()
	devs, err := s.devices.List(ctx)
	if err != nil {
		return nil, nil, err
	}
	leases, err := s.leases.ListActive(ctx)
	if err != nil {
		return nil, nil, err
	}
	reservations, err := s.reservations.ListActiveAndUpcoming(ctx, now)
	if err != nil {
		return nil, nil, err
	}
	queue, err := s.leases.ListWaitingQueue(ctx)
	if err != nil {
		return nil, nil, err
	}

	leaseByDev := make(map[string]domain.Lease, len(leases))
	for _, l := range leases {
		leaseByDev[l.DeviceID] = l
	}
	resByDev := make(map[string][]domain.Reservation)
	for _, r := range reservations {
		resByDev[r.DeviceID] = append(resByDev[r.DeviceID], r)
	}

	views := make([]DeviceView, 0, len(devs))
	for _, d := range devs {
		var activeLease *domain.Lease
		if l, ok := leaseByDev[d.ID]; ok {
			copyL := l
			activeLease = &copyL
		}
		devRes := resByDev[d.ID]
		var activeRes *domain.Reservation
		for i := range devRes {
			if devRes[i].IsActiveAt(now) {
				copyR := devRes[i]
				activeRes = &copyR
				break
			}
		}
		state := d.ComputeState(activeLease != nil, activeRes != nil)
		views = append(views, DeviceView{
			Device:            d,
			State:             state,
			ActiveLease:       activeLease,
			ActiveReservation: activeRes,
			Reservations:      devRes,
		})
	}
	return views, queue, nil
}

// DeviceInput はデバイス登録・編集の入力である。IP アドレスは含まない。
type DeviceInput struct {
	Name       string
	Hostname   string
	DeviceType string
	Tags       []string
	Network    string
}

func (s *Server) validateDeviceInput(in DeviceInput) (DeviceInput, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return DeviceInput{}, fmt.Errorf("%w: デバイス名が空である", domain.ErrInvalidInput)
	}
	hostname, err := s.policy.ValidateHostname(in.Hostname)
	if err != nil {
		return DeviceInput{}, err
	}
	deviceType := strings.TrimSpace(in.DeviceType)
	if _, ok := s.policy.DeviceTypes[deviceType]; !ok {
		return DeviceInput{}, fmt.Errorf("%w: 未許可のデバイスタイプ %q", domain.ErrPolicyDenied, deviceType)
	}
	network := strings.TrimSpace(in.Network)
	if network == "" {
		return DeviceInput{}, fmt.Errorf("%w: ネットワーク名が空である", domain.ErrInvalidInput)
	}
	if len(s.policy.Networks) > 0 {
		if _, ok := s.policy.Networks[network]; !ok {
			return DeviceInput{}, fmt.Errorf("%w: 未定義のネットワーク %q", domain.ErrInvalidInput, network)
		}
	}
	return DeviceInput{
		Name:       name,
		Hostname:   hostname,
		DeviceType: deviceType,
		Tags:       domain.NormalizeTags(in.Tags),
		Network:    network,
	}, nil
}

// CreateDevice はデバイスを登録し、即座に接続確認を試みる。
// 接続できなくても「停止中」として登録を完了させる。
func (s *Server) CreateDevice(ctx context.Context, in DeviceInput) (domain.Device, error) {
	valid, err := s.validateDeviceInput(in)
	if err != nil {
		return domain.Device{}, err
	}
	now := s.now()
	dev := domain.Device{
		ID:           newID("dev"),
		Name:         valid.Name,
		Hostname:     valid.Hostname,
		DeviceType:   valid.DeviceType,
		Tags:         valid.Tags,
		Network:      valid.Network,
		HealthStatus: domain.HealthUnknown,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	created, err := s.devices.Create(ctx, dev)
	if err != nil {
		return domain.Device{}, err
	}

	// 登録時の接続確認。失敗してもエラーにはせず、結果だけを保存する。
	checked := s.checkDeviceHealth(ctx, created)
	if checked.HealthStatus == domain.HealthHealthy {
		s.assignWaitingQueue(ctx, s.now())
	}
	return checked, nil
}

// UpdateDevice はデバイス情報を更新する。
// 貸出中にホスト名・デバイスタイプ・所属ネットワークを変更することは拒む。
func (s *Server) UpdateDevice(ctx context.Context, id string, in DeviceInput) (domain.Device, error) {
	valid, err := s.validateDeviceInput(in)
	if err != nil {
		return domain.Device{}, err
	}
	cur, err := s.devices.GetByID(ctx, id)
	if err != nil {
		return domain.Device{}, err
	}
	connChanged := cur.Hostname != valid.Hostname || cur.DeviceType != valid.DeviceType || cur.Network != valid.Network
	if connChanged {
		activeLeases, err := s.leases.ListActive(ctx)
		if err != nil {
			return domain.Device{}, err
		}
		for _, l := range activeLeases {
			if l.DeviceID == id {
				return domain.Device{}, fmt.Errorf("%w: 貸出中のためホスト名・デバイスタイプ・所属ネットワークは変更できない", domain.ErrConflict)
			}
		}
	}
	cur.Name = valid.Name
	cur.Hostname = valid.Hostname
	cur.DeviceType = valid.DeviceType
	cur.Tags = valid.Tags
	cur.Network = valid.Network
	cur.UpdatedAt = s.now()
	updated, err := s.devices.Update(ctx, cur)
	if err != nil {
		return domain.Device{}, err
	}
	return s.checkDeviceHealth(ctx, updated), nil
}

// DeleteDeviceImpact は削除前に影響する貸出・予約件数である。
type DeleteDeviceImpact struct {
	ActiveLeases       int
	ActiveReservations int
}

// DeleteDevice はデバイスを削除する。
// 貸出中または有効な予約がある台は force=false のとき ErrConflict を返す。
func (s *Server) DeleteDevice(ctx context.Context, id string, force bool) (DeleteDeviceImpact, error) {
	if _, err := s.devices.GetByID(ctx, id); err != nil {
		return DeleteDeviceImpact{}, err
	}
	now := s.now()
	activeLeases, err := s.leases.ListActive(ctx)
	if err != nil {
		return DeleteDeviceImpact{}, err
	}
	leaseCount := 0
	for _, l := range activeLeases {
		if l.DeviceID == id {
			leaseCount++
		}
	}
	resList, err := s.reservations.ListByDevice(ctx, id, now)
	if err != nil {
		return DeleteDeviceImpact{}, err
	}
	impact := DeleteDeviceImpact{
		ActiveLeases:       leaseCount,
		ActiveReservations: len(resList),
	}
	if (impact.ActiveLeases > 0 || impact.ActiveReservations > 0) && !force {
		return impact, fmt.Errorf("%w: 貸出中(%d件)または予約あり(%d件)のため確認が必要である", domain.ErrConflict, impact.ActiveLeases, impact.ActiveReservations)
	}
	ended, err := s.leases.EndActiveLeasesForDevice(ctx, id, domain.LeasePreempted, domain.LeaseEndDeviceDeleted, now, false, "")
	if err != nil {
		return impact, err
	}
	for _, ev := range ended {
		s.hub.Disconnect(ev.LeaseID)
	}
	if err := s.devices.Delete(ctx, id); err != nil {
		return impact, err
	}
	return impact, nil
}

// SetDeviceDisabled は「貸出を止める / 再開する」を切り替える。
// 貸出停止で進行中の貸出を切断した場合は、借り手の後始末が未確認のため「要確認」にする。
func (s *Server) SetDeviceDisabled(ctx context.Context, id string, disabled bool) (domain.Device, error) {
	now := s.now()
	dev, err := s.devices.SetDisabled(ctx, id, disabled, now)
	if err != nil {
		return domain.Device{}, err
	}
	if disabled {
		ended, err := s.leases.EndActiveLeasesForDevice(
			ctx,
			id,
			domain.LeasePreempted,
			domain.LeaseEndDeviceDisabled,
			now,
			true,
			"貸出停止に伴い返却前に終了したため確認が必要",
		)
		if err != nil {
			return domain.Device{}, err
		}
		for _, ev := range ended {
			s.hub.Disconnect(ev.LeaseID)
		}
		if len(ended) > 0 {
			dev.NeedsAttention = true
			dev.AttentionReason = "貸出停止に伴い返却前に終了したため確認が必要"
		}
	} else {
		s.assignWaitingQueue(ctx, now)
	}
	return dev, nil
}

// AcknowledgeDevice は「要確認」を解除する。
func (s *Server) AcknowledgeDevice(ctx context.Context, id string) (domain.Device, error) {
	now := s.now()
	dev, err := s.devices.SetNeedsAttention(ctx, id, false, "", now)
	if err != nil {
		return domain.Device{}, err
	}
	s.assignWaitingQueue(ctx, now)
	return dev, nil
}

// DiscoverDevices は指定された網の候補機器を中継役経由で探索する。
func (s *Server) DiscoverDevices(ctx context.Context, network string) ([]domain.DiscoveredDevice, error) {
	netName := strings.TrimSpace(network)
	if netName == "" {
		return nil, fmt.Errorf("%w: ネットワーク名が空である", domain.ErrInvalidInput)
	}
	if len(s.policy.Networks) > 0 {
		if _, ok := s.policy.Networks[netName]; !ok {
			return nil, fmt.Errorf("%w: 未定義のネットワーク %q", domain.ErrInvalidInput, netName)
		}
	}
	return s.relay.Discover(ctx, netName)
}

func (s *Server) checkDeviceHealth(ctx context.Context, dev domain.Device) domain.Device {
	checkedAt := s.now()
	res, err := s.relay.CheckHealth(ctx, dev.Network, dev.Hostname, dev.DeviceType)
	status := domain.HealthDown
	errKind := domain.HealthErrUnreachable
	msg := ""
	if err != nil {
		errKind = domain.HealthErrRelayUnavailable
		msg = err.Error()
	} else if res.Healthy {
		status = domain.HealthHealthy
		errKind = domain.HealthErrNone
		msg = res.Message
	} else {
		errKind = res.ErrorKind
		if errKind == "" {
			errKind = domain.HealthErrUnreachable
		}
		msg = res.Message
	}
	if updateErr := s.devices.UpdateHealth(ctx, dev.ID, status, errKind, msg, checkedAt); updateErr != nil {
		s.logger.Error("死活監視結果の保存に失敗した", "device_id", dev.ID, "err", updateErr)
	} else {
		dev.HealthStatus = status
		dev.HealthErrorKind = errKind
		dev.HealthMessage = msg
		t := checkedAt
		dev.LastCheckedAt = &t
		dev.UpdatedAt = checkedAt
	}
	return dev
}

// RunHealthChecks は登録済みの全台に対して死活監視を並列実行する。
func (s *Server) RunHealthChecks(ctx context.Context) error {
	devs, err := s.devices.List(ctx)
	if err != nil {
		return err
	}
	const maxConcurrency = 8
	sem := make(chan struct{}, maxConcurrency)
	var wg sync.WaitGroup
	for _, d := range devs {
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		go func(dev domain.Device) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			s.checkDeviceHealth(ctx, dev)
		}(d)
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.leases.AssignWaitingQueue(ctx, s.now(), s.queueWaitTTL, s.queueClaimTTL); err != nil {
		s.logger.Error("死活監視後の順番待ち割当に失敗した", "err", err)
		return err
	}
	return nil
}

// Reconcile は失効・予約開始による貸出終了・通信切断・順番待ち割当を実行する。
func (s *Server) Reconcile(ctx context.Context) ([]EndedLeaseEvent, error) {
	now := s.now()
	events, err := s.leases.EndExpiredAndPreempted(ctx, now)
	if err != nil {
		return nil, err
	}
	for _, ev := range events {
		s.hub.Disconnect(ev.LeaseID)
	}
	if err := s.leases.AssignWaitingQueue(ctx, now, s.queueWaitTTL, s.queueClaimTTL); err != nil {
		return events, err
	}
	return events, nil
}

// AcquireInput は貸出要求の入力である。
type AcquireInput struct {
	App       string
	Branch    string
	Tags      []string
	RequestID string
	Caller    domain.CallerIdentity
}

// AcquireOutput は貸出または順番待ち登録の結果である。
type AcquireOutput struct {
	Queued        bool
	Lease         *domain.Lease
	Device        *domain.Device
	LeaseSecret   string
	QueueEntry    *domain.QueueEntry
	QueueSecret   string
	QueuePosition int
}

func (s *Server) tryReplayAcquire(ctx context.Context, caller domain.CallerIdentity, requestID string, now time.Time) (AcquireOutput, bool, error) {
	if requestID == "" {
		return AcquireOutput{}, false, nil
	}
	l, found, err := s.leases.FindLeaseByRequestID(ctx, caller.SPIFFEID, requestID)
	if err != nil {
		return AcquireOutput{}, false, err
	}
	if found {
		if !l.IsValidAt(now) {
			return AcquireOutput{}, true, fmt.Errorf("%w: 同じ要求 ID の貸出は既に終了している", domain.ErrConflict)
		}
		secret, secretHash, err := generateSecret()
		if err != nil {
			return AcquireOutput{}, true, err
		}
		rotated, err := s.leases.RotateLeaseSecret(ctx, l.ID, secretHash, now)
		if err != nil {
			return AcquireOutput{}, true, err
		}
		dev, err := s.devices.GetByID(ctx, rotated.DeviceID)
		if err != nil {
			return AcquireOutput{}, true, err
		}
		return AcquireOutput{
			Lease:       &rotated,
			Device:      &dev,
			LeaseSecret: secret,
		}, true, nil
	}

	q, _, qFound, err := s.leases.FindQueueByRequestID(ctx, caller.SPIFFEID, requestID)
	if err != nil {
		return AcquireOutput{}, false, err
	}
	if qFound {
		if q.Status != domain.QueueWaiting && q.Status != domain.QueueAssigned {
			return AcquireOutput{}, true, fmt.Errorf("%w: 同じ要求 ID の順番待ちは既に終了している (%s)", domain.ErrConflict, q.Status)
		}
		qSecret, qHash, err := generateSecret()
		if err != nil {
			return AcquireOutput{}, true, err
		}
		rotated, pos, err := s.leases.RotateQueueSecret(ctx, q.ID, qHash, now)
		if err != nil {
			return AcquireOutput{}, true, err
		}
		return AcquireOutput{
			Queued:        true,
			QueueEntry:    &rotated,
			QueueSecret:   qSecret,
			QueuePosition: pos,
		}, true, nil
	}
	return AcquireOutput{}, false, nil
}

// AcquireLease は要求タグをすべて持つ空き台を 1 台借りる。
// 空きが無ければ順番待ちへ登録する。
// RequestID が指定され、同じ呼び出し元からの再送だった場合は既存の貸出または順番待ちを返す（秘密値は再発行する）。
func (s *Server) AcquireLease(ctx context.Context, in AcquireInput) (AcquireOutput, error) {
	app := strings.TrimSpace(in.App)
	branch := strings.TrimSpace(in.Branch)
	if app == "" || branch == "" {
		return AcquireOutput{}, fmt.Errorf("%w: app と branch は必須である", domain.ErrInvalidInput)
	}
	if !in.Caller.AllowsApp(app) {
		return AcquireOutput{}, fmt.Errorf("%w: アプリ %q の利用は許可されていない", domain.ErrForbidden, app)
	}
	requestID := strings.TrimSpace(in.RequestID)
	tags := domain.NormalizeTags(in.Tags)
	now := s.now()

	if replay, ok, err := s.tryReplayAcquire(ctx, in.Caller, requestID, now); ok || err != nil {
		return replay, err
	}

	// 先に失効・予約開始を確定しておく
	s.reconcileBestEffort(ctx)

	secret, secretHash, err := generateSecret()
	if err != nil {
		return AcquireOutput{}, err
	}
	res, err := s.leases.TryAcquire(ctx, AcquireTxInput{
		LeaseID:        newID("lease"),
		App:            app,
		Branch:         branch,
		RequestedTags:  tags,
		CallerSPIFFEID: in.Caller.SPIFFEID,
		RequestID:      requestID,
		SecretHash:     secretHash,
		Now:            now,
		IdleTTL:        s.idleTTL,
	})
	if err == nil {
		return AcquireOutput{
			Lease:       &res.Lease,
			Device:      &res.Device,
			LeaseSecret: secret,
		}, nil
	}
	if errors.Is(err, domain.ErrConflict) && requestID != "" {
		if replay, ok, rerr := s.tryReplayAcquire(ctx, in.Caller, requestID, now); ok || rerr != nil {
			return replay, rerr
		}
	}
	if !errors.Is(err, domain.ErrNoDeviceReady) {
		return AcquireOutput{}, err
	}

	qSecret, qHash, err := generateSecret()
	if err != nil {
		return AcquireOutput{}, err
	}
	entry, pos, err := s.leases.Enqueue(ctx, domain.QueueEntry{
		ID:              newID("queue"),
		App:             app,
		Branch:          branch,
		RequestedTags:   tags,
		CallerSPIFFEID:  in.Caller.SPIFFEID,
		RequestID:       requestID,
		QueueSecretHash: qHash,
		Status:          domain.QueueWaiting,
		HeartbeatAt:     now,
		CreatedAt:       now,
		UpdatedAt:       now,
	})
	if err != nil {
		if errors.Is(err, domain.ErrConflict) && requestID != "" {
			if replay, ok, rerr := s.tryReplayAcquire(ctx, in.Caller, requestID, now); ok || rerr != nil {
				return replay, rerr
			}
		}
		return AcquireOutput{}, err
	}
	return AcquireOutput{
		Queued:        true,
		QueueEntry:    &entry,
		QueueSecret:   qSecret,
		QueuePosition: pos,
	}, nil
}

// GetQueueStatus は順番待ちエントリの状態を返し、生存確認時刻を更新する（秘密値必須）。
func (s *Server) GetQueueStatus(ctx context.Context, caller domain.CallerIdentity, queueID, queueSecret string) (domain.QueueEntry, int, error) {
	q, pos, err := s.leases.GetQueueEntry(ctx, queueID)
	if err != nil {
		return domain.QueueEntry{}, 0, err
	}
	if !verifySecret(q.QueueSecretHash, queueSecret) || !caller.AllowsApp(q.App) {
		return domain.QueueEntry{}, 0, domain.ErrForbidden
	}
	now := s.now()
	if q.Status == domain.QueueWaiting {
		if err := s.leases.TouchQueueHeartbeat(ctx, queueID, now); err != nil {
			s.logger.Error("順番待ちの生存確認更新に失敗した", "queue_id", queueID, "err", err)
		} else {
			q.HeartbeatAt = now
		}
	}
	return q, pos, nil
}

// ClaimQueueEntry は割り当て済みの順番待ちを実貸出へ確定し、秘密値を返す。
// claimRequestID が指定された場合、応答喪失後の同一要求による再送で貸出の秘密値を再発行して返す。
func (s *Server) ClaimQueueEntry(ctx context.Context, caller domain.CallerIdentity, queueID, queueSecret, claimRequestID string) (AcquireOutput, error) {
	q, _, err := s.leases.GetQueueEntry(ctx, queueID)
	if err != nil {
		return AcquireOutput{}, err
	}
	if !caller.AllowsApp(q.App) {
		return AcquireOutput{}, domain.ErrForbidden
	}
	qHash := hashSecret(queueSecret)
	leaseSecret, leaseHash, err := generateSecret()
	if err != nil {
		return AcquireOutput{}, err
	}
	res, err := s.leases.ClaimAssignedQueue(ctx, queueID, qHash, newID("lease"), leaseHash, strings.TrimSpace(claimRequestID), s.now(), s.idleTTL)
	if err != nil {
		return AcquireOutput{}, err
	}
	return AcquireOutput{
		Lease:       &res.Lease,
		Device:      &res.Device,
		LeaseSecret: leaseSecret,
	}, nil
}

// CancelQueueEntry は順番待ちを取り消す。
func (s *Server) CancelQueueEntry(ctx context.Context, caller domain.CallerIdentity, queueID, queueSecret string) error {
	q, _, err := s.leases.GetQueueEntry(ctx, queueID)
	if err != nil {
		return err
	}
	if !caller.AllowsApp(q.App) {
		return domain.ErrForbidden
	}
	now := s.now()
	if err := s.leases.CancelQueueEntry(ctx, queueID, hashSecret(queueSecret), now); err != nil {
		return err
	}
	s.assignWaitingQueue(ctx, now)
	return nil
}

// ForceCancelQueueEntry は管理画面から順番待ちを取り消す。
func (s *Server) ForceCancelQueueEntry(ctx context.Context, queueID string) error {
	now := s.now()
	if err := s.leases.ForceCancelQueueEntry(ctx, queueID, now); err != nil {
		return err
	}
	s.assignWaitingQueue(ctx, now)
	return nil
}

// LeaseDetail は CLI の forward 事前検証・監視用の貸出情報である。
type LeaseDetail struct {
	Lease        domain.Lease
	Device       domain.Device
	AllowedPorts []int
}

// GetLeaseDetail は呼び出し元と秘密値を検証した上で貸出詳細を返す。
func (s *Server) GetLeaseDetail(ctx context.Context, caller domain.CallerIdentity, leaseID, secret string) (LeaseDetail, error) {
	lease, err := s.authorizeLease(ctx, caller, leaseID, secret)
	if err != nil {
		return LeaseDetail{}, err
	}
	dev, err := s.devices.GetByID(ctx, lease.DeviceID)
	if err != nil {
		return LeaseDetail{}, err
	}
	var allowed []int
	if dt, ok := s.policy.DeviceTypes[dev.DeviceType]; ok {
		allowed = append([]int(nil), dt.AllowedPorts...)
	}
	return LeaseDetail{
		Lease:        lease,
		Device:       dev,
		AllowedPorts: allowed,
	}, nil
}

func (s *Server) authorizeLease(ctx context.Context, caller domain.CallerIdentity, leaseID, secret string) (domain.Lease, error) {
	l, err := s.leases.GetByID(ctx, leaseID)
	if err != nil {
		return domain.Lease{}, err
	}
	if !caller.AllowsApp(l.App) {
		return domain.Lease{}, fmt.Errorf("%w: アプリ %q の操作権限が無い", domain.ErrForbidden, l.App)
	}
	if !verifySecret(l.SecretHash, secret) {
		return domain.Lease{}, fmt.Errorf("%w: 貸出の秘密値が一致しない", domain.ErrForbidden)
	}
	return l, nil
}

// RenewLease は貸出を延長する。
func (s *Server) RenewLease(ctx context.Context, caller domain.CallerIdentity, leaseID, secret string) (domain.Lease, error) {
	if _, err := s.authorizeLease(ctx, caller, leaseID, secret); err != nil {
		return domain.Lease{}, err
	}
	now := s.now()
	l, err := s.leases.Renew(ctx, leaseID, now, s.idleTTL)
	if errors.Is(err, domain.ErrLeaseExpired) {
		s.reconcileBestEffort(ctx)
	}
	return l, err
}

// ReleaseLease は貸出を正常返却し、進行中の通信を切断して順番待ちを進める。
func (s *Server) ReleaseLease(ctx context.Context, caller domain.CallerIdentity, leaseID, secret string) (domain.Lease, error) {
	if _, err := s.authorizeLease(ctx, caller, leaseID, secret); err != nil {
		return domain.Lease{}, err
	}
	now := s.now()
	l, err := s.leases.EndLease(ctx, leaseID, domain.LeaseReleased, domain.LeaseEndReleased, now, false, "")
	if err != nil {
		return domain.Lease{}, err
	}
	s.hub.Disconnect(leaseID)
	s.assignWaitingQueue(ctx, now)
	return l, nil
}

// ListActiveLeases は現在の貸出一覧を返す。
func (s *Server) ListActiveLeases(ctx context.Context) ([]domain.Lease, error) {
	return s.leases.ListActive(ctx)
}

// OpenForward は接続開始時に貸出・秘密値・許可ポートを検証し、中継役とのストリームを返す。
// 呼び出し側は OpenForward を呼ぶ前に RegisterForwardCancel を済ませること。
// 接続確立後に貸出の有効性を再検証し、返却・失効・予約開始との競合による取りこぼしを防ぐ。
// 接続確立後は JWT の 5 分失効では切らず、貸出終了で cancel を呼んで切断する。
func (s *Server) OpenForward(
	ctx context.Context,
	caller domain.CallerIdentity,
	leaseID string,
	secret string,
	port int,
) (io.ReadWriteCloser, func(), error) {
	lease, err := s.authorizeLease(ctx, caller, leaseID, secret)
	if err != nil {
		return nil, nil, err
	}
	now := s.now()
	if !lease.IsValidAt(now) {
		s.reconcileBestEffort(ctx)
		return nil, nil, domain.ErrLeaseExpired
	}
	dev, err := s.devices.GetByID(ctx, lease.DeviceID)
	if err != nil {
		return nil, nil, err
	}
	if dev.Disabled {
		return nil, nil, fmt.Errorf("%w: デバイスは貸出停止中である", domain.ErrConflict)
	}
	if _, err := s.policy.ValidateTarget(dev.Hostname, dev.DeviceType, port); err != nil {
		return nil, nil, err
	}

	remote, err := s.relay.DialForward(ctx, dev.Network, dev.Hostname, dev.DeviceType, port)
	if err != nil {
		return nil, nil, err
	}

	// 中継接続の確立中に返却・失効・停止・設定変更が起きていないか確かめ直す。
	if ctx.Err() != nil {
		_ = remote.Close()
		return nil, nil, domain.ErrLeaseExpired
	}
	recheck, err := s.leases.GetByID(ctx, leaseID)
	if err != nil {
		_ = remote.Close()
		return nil, nil, err
	}
	if !recheck.IsValidAt(s.now()) {
		_ = remote.Close()
		s.reconcileBestEffort(context.Background())
		return nil, nil, domain.ErrLeaseExpired
	}
	recheckDev, err := s.devices.GetByID(ctx, recheck.DeviceID)
	if err != nil {
		_ = remote.Close()
		return nil, nil, err
	}
	if recheckDev.Disabled || recheckDev.Hostname != dev.Hostname || recheckDev.DeviceType != dev.DeviceType {
		_ = remote.Close()
		return nil, nil, fmt.Errorf("%w: デバイスの状態が変わったため接続できない", domain.ErrConflict)
	}

	var (
		touchMu   sync.Mutex
		touched   bool
		lastTouch time.Time
	)
	const touchActivityTimeout = 5 * time.Second
	touch := func() {
		t := s.now()
		touchMu.Lock()
		if touched && t.Sub(lastTouch) < s.activityStep {
			touchMu.Unlock()
			return
		}
		touched = true
		lastTouch = t
		touchMu.Unlock()
		touchCtx, touchCancel := context.WithTimeout(context.Background(), touchActivityTimeout)
		defer touchCancel()
		if err := s.leases.TouchActivity(touchCtx, leaseID, t, s.idleTTL); err != nil {
			if errors.Is(err, domain.ErrLeaseExpired) || errors.Is(err, domain.ErrNotFound) {
				s.hub.Disconnect(leaseID)
				return
			}
			s.logger.Warn("貸出の最終操作時刻の更新に失敗した（接続は維持する）", "lease_id", leaseID, "err", err)
		}
	}

	return remote, touch, nil
}

// RegisterForwardCancel は貸出 ID に紐づく中継キャンセル関数を ForwardHub へ登録する。
func (s *Server) RegisterForwardCancel(leaseID string, cancel context.CancelFunc) func() {
	return s.hub.Register(leaseID, cancel)
}

// ReservationInput は人間による予約作成の入力である。
type ReservationInput struct {
	DeviceID   string
	ReservedBy string
	Note       string
	Mode       domain.ReservationMode
	StartsAt   time.Time
	EndsAt     *time.Time
}

// CreateReservation は予約を作成する。重なる予約は拒否し、既存貸出の上限を予約開始時刻に合わせる。
func (s *Server) CreateReservation(ctx context.Context, in ReservationInput) (domain.Reservation, error) {
	by := strings.TrimSpace(in.ReservedBy)
	if by == "" {
		return domain.Reservation{}, fmt.Errorf("%w: 予約者名は必須である", domain.ErrInvalidInput)
	}
	if _, err := s.devices.GetByID(ctx, in.DeviceID); err != nil {
		return domain.Reservation{}, err
	}
	now := s.now()
	startsAt := in.StartsAt
	if startsAt.IsZero() {
		startsAt = now
	}
	mode := in.Mode
	if mode == "" {
		mode = domain.ReservationWindow
	}
	var endsAt *time.Time
	switch mode {
	case domain.ReservationWindow:
		if in.EndsAt == nil || !in.EndsAt.After(startsAt) {
			return domain.Reservation{}, fmt.Errorf("%w: 終了時刻は開始時刻より後である必要がある", domain.ErrInvalidInput)
		}
		if !in.EndsAt.After(now) {
			return domain.Reservation{}, fmt.Errorf("%w: 過去の時間帯は予約できない", domain.ErrInvalidInput)
		}
		t := *in.EndsAt
		endsAt = &t
	case domain.ReservationUntilReleased:
		endsAt = nil
	default:
		return domain.Reservation{}, fmt.Errorf("%w: 不正な予約モード %q", domain.ErrInvalidInput, mode)
	}

	res := domain.Reservation{
		ID:         newID("res"),
		DeviceID:   in.DeviceID,
		ReservedBy: by,
		Note:       strings.TrimSpace(in.Note),
		Mode:       mode,
		StartsAt:   startsAt,
		EndsAt:     endsAt,
		CreatedAt:  now,
	}
	created, err := s.reservations.Create(ctx, res)
	if err != nil {
		return domain.Reservation{}, err
	}

	ended, err := s.leases.ShortenActiveLeasesForReservation(ctx, created.DeviceID, created.StartsAt, now)
	if err != nil {
		return created, err
	}
	for _, ev := range ended {
		s.hub.Disconnect(ev.LeaseID)
	}
	s.assignWaitingQueue(ctx, now)
	return created, nil
}

// ReleaseReservation は予約を終了・キャンセルする。
func (s *Server) ReleaseReservation(ctx context.Context, id string) (domain.Reservation, error) {
	now := s.now()
	r, err := s.reservations.Release(ctx, id, now)
	if err != nil {
		return domain.Reservation{}, err
	}
	s.assignWaitingQueue(ctx, now)
	return r, nil
}

// ListReservations は現在および今後の予約を返す。
func (s *Server) ListReservations(ctx context.Context) ([]domain.Reservation, error) {
	return s.reservations.ListActiveAndUpcoming(ctx, s.now())
}

func generateSecret() (string, []byte, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", nil, err
	}
	encoded := base64.RawURLEncoding.EncodeToString(raw[:])
	return encoded, hashSecret(encoded), nil
}

func hashSecret(secret string) []byte {
	sum := sha256.Sum256([]byte(secret))
	return sum[:]
}

func verifySecret(expectedHash []byte, secret string) bool {
	if secret == "" || len(expectedHash) == 0 {
		return false
	}
	got := hashSecret(secret)
	return subtle.ConstantTimeCompare(expectedHash, got) == 1
}

func newID(prefix string) string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return prefix + "_" + hex.EncodeToString(b[:])
}
