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
	"strings"
	"time"

	"github.com/k-wa-wa/nuage-device-farm/internal/domain"
)

// ServerOptions は予約サーバーユースケースの設定である。
type ServerOptions struct {
	Policy       domain.Policy
	Callers      domain.CallerAllowlist
	IdleTTL      time.Duration
	Now          func() time.Time
	ActivityStep time.Duration
}

// Server は予約サーバーのアプリケーション操作をまとめた構造体である。
type Server struct {
	policy       domain.Policy
	callers      domain.CallerAllowlist
	devices      DeviceRepository
	leases       LeaseRepository
	reservations ReservationRepository
	relay        RelayClient
	hub          ForwardHub
	verifier     TokenVerifier
	idleTTL      time.Duration
	activityStep time.Duration
	now          func() time.Time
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
	step := opts.ActivityStep
	if step <= 0 {
		step = 30 * time.Second
	}
	return &Server{
		policy:       opts.Policy,
		callers:      opts.Callers,
		devices:      devices,
		leases:       leases,
		reservations: reservations,
		relay:        relay,
		hub:          hub,
		verifier:     verifier,
		idleTTL:      ttl,
		activityStep: step,
		now:          nowFn,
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
		_ = s.leases.AssignWaitingQueue(ctx, s.now())
	}
	return checked, nil
}

// UpdateDevice はデバイス情報を更新する。
func (s *Server) UpdateDevice(ctx context.Context, id string, in DeviceInput) (domain.Device, error) {
	valid, err := s.validateDeviceInput(in)
	if err != nil {
		return domain.Device{}, err
	}
	cur, err := s.devices.GetByID(ctx, id)
	if err != nil {
		return domain.Device{}, err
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
	ended, err := s.leases.EndActiveLeasesForDevice(ctx, id, domain.LeasePreempted, domain.LeaseEndDeviceDeleted, now)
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
func (s *Server) SetDeviceDisabled(ctx context.Context, id string, disabled bool) (domain.Device, error) {
	now := s.now()
	dev, err := s.devices.SetDisabled(ctx, id, disabled, now)
	if err != nil {
		return domain.Device{}, err
	}
	if disabled {
		ended, err := s.leases.EndActiveLeasesForDevice(ctx, id, domain.LeasePreempted, domain.LeaseEndDeviceDisabled, now)
		if err != nil {
			return domain.Device{}, err
		}
		for _, ev := range ended {
			s.hub.Disconnect(ev.LeaseID)
		}
	} else {
		_ = s.leases.AssignWaitingQueue(ctx, now)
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
	_ = s.leases.AssignWaitingQueue(ctx, now)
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
	if updateErr := s.devices.UpdateHealth(ctx, dev.ID, status, errKind, msg, checkedAt); updateErr == nil {
		dev.HealthStatus = status
		dev.HealthErrorKind = errKind
		dev.HealthMessage = msg
		t := checkedAt
		dev.LastCheckedAt = &t
		dev.UpdatedAt = checkedAt
	}
	return dev
}

// RunHealthChecks は登録済みの全台に対して死活監視を実行する。
func (s *Server) RunHealthChecks(ctx context.Context) error {
	devs, err := s.devices.List(ctx)
	if err != nil {
		return err
	}
	for _, d := range devs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		s.checkDeviceHealth(ctx, d)
	}
	_ = s.leases.AssignWaitingQueue(ctx, s.now())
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
	if err := s.leases.AssignWaitingQueue(ctx, now); err != nil {
		return events, err
	}
	return events, nil
}

// AcquireInput は貸出要求の入力である。
type AcquireInput struct {
	App    string
	Branch string
	Tags   []string
	Caller domain.CallerIdentity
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

// AcquireLease は要求タグをすべて持つ空き台を 1 台借りる。
// 空きが無ければ順番待ちへ登録する。
func (s *Server) AcquireLease(ctx context.Context, in AcquireInput) (AcquireOutput, error) {
	app := strings.TrimSpace(in.App)
	branch := strings.TrimSpace(in.Branch)
	if app == "" || branch == "" {
		return AcquireOutput{}, fmt.Errorf("%w: app と branch は必須である", domain.ErrInvalidInput)
	}
	if !in.Caller.AllowsApp(app) {
		return AcquireOutput{}, fmt.Errorf("%w: アプリ %q の利用は許可されていない", domain.ErrForbidden, app)
	}
	tags := domain.NormalizeTags(in.Tags)
	now := s.now()

	// 先に失効・予約開始を確定しておく
	_, _ = s.Reconcile(ctx)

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
		QueueSecretHash: qHash,
		Status:          domain.QueueWaiting,
		CreatedAt:       now,
		UpdatedAt:       now,
	})
	if err != nil {
		return AcquireOutput{}, err
	}
	return AcquireOutput{
		Queued:        true,
		QueueEntry:    &entry,
		QueueSecret:   qSecret,
		QueuePosition: pos,
	}, nil
}

// GetQueueStatus は順番待ちエントリの状態を返す（秘密値必須）。
func (s *Server) GetQueueStatus(ctx context.Context, caller domain.CallerIdentity, queueID, queueSecret string) (domain.QueueEntry, int, error) {
	q, pos, err := s.leases.GetQueueEntry(ctx, queueID)
	if err != nil {
		return domain.QueueEntry{}, 0, err
	}
	if !verifySecret(q.QueueSecretHash, queueSecret) || !caller.AllowsApp(q.App) {
		return domain.QueueEntry{}, 0, domain.ErrForbidden
	}
	return q, pos, nil
}

// ClaimQueueEntry は割り当て済みの順番待ちを実貸出へ確定し、秘密値を返す。
func (s *Server) ClaimQueueEntry(ctx context.Context, caller domain.CallerIdentity, queueID, queueSecret string) (AcquireOutput, error) {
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
	res, err := s.leases.ClaimAssignedQueue(ctx, queueID, qHash, newID("lease"), leaseHash, s.now(), s.idleTTL)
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
	return s.leases.CancelQueueEntry(ctx, queueID, hashSecret(queueSecret), s.now())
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
		_, _ = s.Reconcile(ctx)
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
	_ = s.leases.AssignWaitingQueue(ctx, now)
	return l, nil
}

// ListActiveLeases は現在の貸出一覧を返す。
func (s *Server) ListActiveLeases(ctx context.Context) ([]domain.Lease, error) {
	return s.leases.ListActive(ctx)
}

// OpenForward は接続開始時に貸出・秘密値・許可ポートを検証し、中継役とのストリームを返す。
// 接続確立後は JWT の 5 分失効では切らず、貸出終了（返却・失効・予約開始）で cancel を呼んで切断する。
func (s *Server) OpenForward(
	ctx context.Context,
	caller domain.CallerIdentity,
	leaseID string,
	secret string,
	port int,
) (io.ReadWriteCloser, func(), func(), error) {
	lease, err := s.authorizeLease(ctx, caller, leaseID, secret)
	if err != nil {
		return nil, nil, nil, err
	}
	now := s.now()
	if !lease.IsValidAt(now) {
		_, _ = s.Reconcile(ctx)
		return nil, nil, nil, domain.ErrLeaseExpired
	}
	dev, err := s.devices.GetByID(ctx, lease.DeviceID)
	if err != nil {
		return nil, nil, nil, err
	}
	if dev.Disabled {
		return nil, nil, nil, fmt.Errorf("%w: デバイスは貸出停止中である", domain.ErrConflict)
	}
	if _, err := s.policy.ValidateTarget(dev.Hostname, dev.DeviceType, port); err != nil {
		return nil, nil, nil, err
	}

	remote, err := s.relay.DialForward(ctx, dev.Network, dev.Hostname, dev.DeviceType, port)
	if err != nil {
		return nil, nil, nil, err
	}

	var lastTouch = now
	touch := func() {
		t := s.now()
		if t.Sub(lastTouch) < s.activityStep {
			return
		}
		lastTouch = t
		if err := s.leases.TouchActivity(context.Background(), leaseID, t, s.idleTTL); err != nil {
			s.hub.Disconnect(leaseID)
		}
	}

	// 呼び出し側で cancel 可能なコンテキストを登録できるよう unregister クロージャを返す
	unregister := func() {}
	return remote, touch, unregister, nil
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
	_ = s.leases.AssignWaitingQueue(ctx, now)
	return created, nil
}

// ReleaseReservation は予約を終了・キャンセルする。
func (s *Server) ReleaseReservation(ctx context.Context, id string) (domain.Reservation, error) {
	now := s.now()
	r, err := s.reservations.Release(ctx, id, now)
	if err != nil {
		return domain.Reservation{}, err
	}
	_ = s.leases.AssignWaitingQueue(ctx, now)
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
