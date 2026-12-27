package httpadapter

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"github.com/k-wa-wa/nuage-device-farm/internal/domain"
	"github.com/k-wa-wa/nuage-device-farm/internal/usecase"
)

const (
	defaultWSPingInterval  = 20 * time.Second
	defaultWSDeadAfter     = 60 * time.Second
	halfCloseControlMsg    = "half-close"
	halfCloseAckControlMsg = "half-close-ack"
)

type writeCloser interface {
	CloseWrite() error
}

type halfCloseAckWaiter interface {
	WaitHalfCloseAck()
}

// RouterOption は予約サーバー HTTP ルーターの任意設定である。
type RouterOption func(*ServerHandler)

// WithWSKeepalive は WebSocket 中継の ping 送信間隔と無応答切断閾値を設定する。
func WithWSKeepalive(pingInterval, deadAfter time.Duration) RouterOption {
	return func(h *ServerHandler) {
		if pingInterval > 0 {
			h.wsPingInterval = pingInterval
		}
		if deadAfter > 0 {
			h.wsDeadAfter = deadAfter
		}
	}
}

// ServerHandler は予約サーバーの HTTP / WebSocket ハンドラである。
type ServerHandler struct {
	svc            *usecase.Server
	staticDir      string
	upgrader       websocket.Upgrader
	wsPingInterval time.Duration
	wsDeadAfter    time.Duration
}

// NewRouter は予約サーバーのルーティングを組み立てる。
func NewRouter(svc *usecase.Server, staticDir string, opts ...RouterOption) http.Handler {
	h := &ServerHandler{
		svc:       svc,
		staticDir: strings.TrimSpace(staticDir),
		upgrader: websocket.Upgrader{
			CheckOrigin: func(*http.Request) bool { return true },
		},
		wsPingInterval: defaultWSPingInterval,
		wsDeadAfter:    defaultWSDeadAfter,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(h)
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", h.handleHealth)
	mux.HandleFunc("GET /api/v1/policy", h.handlePolicy)
	mux.HandleFunc("GET /api/v1/overview", h.handleOverview)

	// デバイス管理（Web UI: ログインなし、CSRF 対策付き）
	mux.HandleFunc("GET /api/v1/devices", h.handleListDevices)
	mux.HandleFunc("POST /api/v1/devices", h.withUIProtection(true, h.handleCreateDevice))
	mux.HandleFunc("PUT /api/v1/devices/{id}", h.withUIProtection(true, h.handleUpdateDevice))
	mux.HandleFunc("DELETE /api/v1/devices/{id}", h.withUIProtection(false, h.handleDeleteDevice))
	mux.HandleFunc("POST /api/v1/devices/{id}/disable", h.withUIProtection(false, h.handleSetDisabled(true)))
	mux.HandleFunc("POST /api/v1/devices/{id}/enable", h.withUIProtection(false, h.handleSetDisabled(false)))
	mux.HandleFunc("POST /api/v1/devices/{id}/acknowledge", h.withUIProtection(false, h.handleAcknowledge))
	mux.HandleFunc("GET /api/v1/discover", h.handleDiscover)

	// 人間による予約・順番待ち管理（Web UI: ログインなし、CSRF 対策付き）
	mux.HandleFunc("GET /api/v1/reservations", h.handleListReservations)
	mux.HandleFunc("POST /api/v1/reservations", h.withUIProtection(true, h.handleCreateReservation))
	mux.HandleFunc("DELETE /api/v1/reservations/{id}", h.withUIProtection(false, h.handleReleaseReservation))
	mux.HandleFunc("POST /api/v1/reservations/{id}/release", h.withUIProtection(false, h.handleReleaseReservation))
	mux.HandleFunc("DELETE /api/v1/admin/queue/{id}", h.withUIProtection(false, h.handleAdminCancelQueue))

	// 機械向け（CLI: SPIFFE JWT-SVID 必須）
	mux.HandleFunc("GET /api/v1/leases", h.handleListLeases)
	mux.HandleFunc("GET /api/v1/leases/{id}", h.handleGetLease)
	mux.HandleFunc("POST /api/v1/leases/acquire", h.handleAcquireLease)
	mux.HandleFunc("POST /api/v1/leases/{id}/renew", h.handleRenewLease)
	mux.HandleFunc("POST /api/v1/leases/{id}/release", h.handleReleaseLease)
	mux.HandleFunc("GET /api/v1/leases/{id}/forward", h.handleForward)

	mux.HandleFunc("GET /api/v1/queue/{id}", h.handleGetQueue)
	mux.HandleFunc("POST /api/v1/queue/{id}/claim", h.handleClaimQueue)
	mux.HandleFunc("DELETE /api/v1/queue/{id}", h.handleCancelQueue)

	if h.staticDir != "" {
		mux.HandleFunc("GET /", h.handleStatic)
	}
	return mux
}

func (h *ServerHandler) withUIProtection(requireJSON bool, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if secFetch := strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")); strings.EqualFold(secFetch, "cross-site") {
			writeJSON(w, http.StatusForbidden, errorResponse{Error: "他サイトからの操作は拒否された", Code: "csrf_rejected"})
			return
		}
		if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
			u, err := url.Parse(origin)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || !strings.EqualFold(u.Host, r.Host) {
				writeJSON(w, http.StatusForbidden, errorResponse{Error: "送信元が一致しないため操作を拒否した", Code: "csrf_rejected"})
				return
			}
		}
		if requireJSON {
			ct := strings.TrimSpace(r.Header.Get("Content-Type"))
			mediaType, _, err := mime.ParseMediaType(ct)
			if err != nil || mediaType != "application/json" {
				writeJSON(w, http.StatusUnsupportedMediaType, errorResponse{Error: "Content-Type は application/json が必要である", Code: "invalid_content_type"})
				return
			}
		}
		next(w, r)
	}
}

func (h *ServerHandler) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (h *ServerHandler) handlePolicy(w http.ResponseWriter, _ *http.Request) {
	p := h.svc.Policy()
	type dtInfo struct {
		AllowedPorts []int `json:"allowed_ports"`
	}
	dts := make(map[string]dtInfo, len(p.DeviceTypes))
	for k, v := range p.DeviceTypes {
		dts[k] = dtInfo{AllowedPorts: v.AllowedPorts}
	}
	cidrs := make([]string, 0, len(p.AllowedCIDRs))
	for _, c := range p.AllowedCIDRs {
		cidrs = append(cidrs, c.String())
	}
	nets := make([]string, 0, len(p.Networks))
	for k := range p.Networks {
		nets = append(nets, k)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"allowed_suffixes": p.AllowedSuffixes,
		"allowed_cidrs":    cidrs,
		"networks":         nets,
		"device_types":     dts,
	})
}

func (h *ServerHandler) handleOverview(w http.ResponseWriter, r *http.Request) {
	views, queue, err := h.svc.Overview(r.Context())
	if err != nil {
		writeDomainError(w, err)
		return
	}
	outDevices := make([]DeviceViewDTO, 0, len(views))
	for _, v := range views {
		dto := DeviceViewDTO{
			Device:       toDeviceDTO(v.Device),
			State:        string(v.State),
			Reservations: make([]ReservationDTO, 0, len(v.Reservations)),
		}
		if v.ActiveLease != nil {
			l := toLeaseDTO(*v.ActiveLease)
			dto.ActiveLease = &l
		}
		if v.ActiveReservation != nil {
			res := toReservationDTO(*v.ActiveReservation)
			dto.ActiveReservation = &res
		}
		for _, res := range v.Reservations {
			dto.Reservations = append(dto.Reservations, toReservationDTO(res))
		}
		outDevices = append(outDevices, dto)
	}
	outQueue := make([]QueueDTO, 0, len(queue))
	for i, q := range queue {
		outQueue = append(outQueue, toQueueDTO(q, i+1))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"devices": outDevices,
		"queue":   outQueue,
	})
}

func (h *ServerHandler) handleListDevices(w http.ResponseWriter, r *http.Request) {
	views, _, err := h.svc.Overview(r.Context())
	if err != nil {
		writeDomainError(w, err)
		return
	}
	out := make([]DeviceViewDTO, 0, len(views))
	for _, v := range views {
		dto := DeviceViewDTO{
			Device:       toDeviceDTO(v.Device),
			State:        string(v.State),
			Reservations: make([]ReservationDTO, 0, len(v.Reservations)),
		}
		if v.ActiveLease != nil {
			l := toLeaseDTO(*v.ActiveLease)
			dto.ActiveLease = &l
		}
		if v.ActiveReservation != nil {
			res := toReservationDTO(*v.ActiveReservation)
			dto.ActiveReservation = &res
		}
		for _, res := range v.Reservations {
			dto.Reservations = append(dto.Reservations, toReservationDTO(res))
		}
		out = append(out, dto)
	}
	writeJSON(w, http.StatusOK, map[string]any{"devices": out})
}

type deviceRequest struct {
	Name       string   `json:"name"`
	Hostname   string   `json:"hostname"`
	DeviceType string   `json:"device_type"`
	Tags       []string `json:"tags"`
	Network    string   `json:"network"`
}

func (h *ServerHandler) handleCreateDevice(w http.ResponseWriter, r *http.Request) {
	var req deviceRequest
	if err := decodeJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: "リクエスト JSON が不正である: " + err.Error(), Code: "invalid_json"})
		return
	}
	dev, err := h.svc.CreateDevice(r.Context(), usecase.DeviceInput{
		Name:       req.Name,
		Hostname:   req.Hostname,
		DeviceType: req.DeviceType,
		Tags:       req.Tags,
		Network:    req.Network,
	})
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, toDeviceDTO(dev))
}

func (h *ServerHandler) handleUpdateDevice(w http.ResponseWriter, r *http.Request) {
	var req deviceRequest
	if err := decodeJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: "リクエスト JSON が不正である: " + err.Error(), Code: "invalid_json"})
		return
	}
	dev, err := h.svc.UpdateDevice(r.Context(), r.PathValue("id"), usecase.DeviceInput{
		Name:       req.Name,
		Hostname:   req.Hostname,
		DeviceType: req.DeviceType,
		Tags:       req.Tags,
		Network:    req.Network,
	})
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toDeviceDTO(dev))
}

func (h *ServerHandler) handleDeleteDevice(w http.ResponseWriter, r *http.Request) {
	force := r.URL.Query().Get("force") == "true"
	impact, err := h.svc.DeleteDevice(r.Context(), r.PathValue("id"), force)
	if err != nil {
		if impact.ActiveLeases > 0 || impact.ActiveReservations > 0 {
			writeJSON(w, http.StatusConflict, map[string]any{
				"error":               err.Error(),
				"code":                "confirm_required",
				"active_leases":       impact.ActiveLeases,
				"active_reservations": impact.ActiveReservations,
			})
			return
		}
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true})
}

func (h *ServerHandler) handleSetDisabled(disabled bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		dev, err := h.svc.SetDeviceDisabled(r.Context(), r.PathValue("id"), disabled)
		if err != nil {
			writeDomainError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, toDeviceDTO(dev))
	}
}

func (h *ServerHandler) handleAcknowledge(w http.ResponseWriter, r *http.Request) {
	dev, err := h.svc.AcknowledgeDevice(r.Context(), r.PathValue("id"))
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toDeviceDTO(dev))
}

func (h *ServerHandler) handleDiscover(w http.ResponseWriter, r *http.Request) {
	network := r.URL.Query().Get("network")
	if network == "" {
		for k := range h.svc.Policy().Networks {
			network = k
			break
		}
	}
	found, err := h.svc.DiscoverDevices(r.Context(), network)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	type item struct {
		Hostname string   `json:"hostname"`
		Services []string `json:"services"`
		Network  string   `json:"network"`
	}
	out := make([]item, 0, len(found))
	for _, d := range found {
		out = append(out, item{Hostname: d.Hostname, Services: d.Services, Network: d.Network})
	}
	writeJSON(w, http.StatusOK, map[string]any{"devices": out})
}

func (h *ServerHandler) handleListReservations(w http.ResponseWriter, r *http.Request) {
	list, err := h.svc.ListReservations(r.Context())
	if err != nil {
		writeDomainError(w, err)
		return
	}
	out := make([]ReservationDTO, 0, len(list))
	for _, res := range list {
		out = append(out, toReservationDTO(res))
	}
	writeJSON(w, http.StatusOK, map[string]any{"reservations": out})
}

type createReservationRequest struct {
	DeviceID   string     `json:"device_id"`
	ReservedBy string     `json:"reserved_by"`
	Note       string     `json:"note"`
	Mode       string     `json:"mode"`
	StartsAt   time.Time  `json:"starts_at"`
	EndsAt     *time.Time `json:"ends_at"`
}

func (h *ServerHandler) handleCreateReservation(w http.ResponseWriter, r *http.Request) {
	var req createReservationRequest
	if err := decodeJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: "リクエスト JSON が不正である: " + err.Error(), Code: "invalid_json"})
		return
	}
	res, err := h.svc.CreateReservation(r.Context(), usecase.ReservationInput{
		DeviceID:   req.DeviceID,
		ReservedBy: req.ReservedBy,
		Note:       req.Note,
		Mode:       domain.ReservationMode(req.Mode),
		StartsAt:   req.StartsAt,
		EndsAt:     req.EndsAt,
	})
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, toReservationDTO(res))
}

func (h *ServerHandler) handleReleaseReservation(w http.ResponseWriter, r *http.Request) {
	res, err := h.svc.ReleaseReservation(r.Context(), r.PathValue("id"))
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toReservationDTO(res))
}

func (h *ServerHandler) handleAdminCancelQueue(w http.ResponseWriter, r *http.Request) {
	if err := h.svc.ForceCancelQueueEntry(r.Context(), r.PathValue("id")); err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"cancelled": true})
}

func (h *ServerHandler) handleGetLease(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.authCaller(w, r)
	if !ok {
		return
	}
	secret := strings.TrimSpace(r.Header.Get("X-Lease-Secret"))
	detail, err := h.svc.GetLeaseDetail(r.Context(), caller, r.PathValue("id"), secret)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"lease":         toLeaseDTO(detail.Lease),
		"device":        toDeviceDTO(detail.Device),
		"allowed_ports": detail.AllowedPorts,
	})
}

func (h *ServerHandler) handleListLeases(w http.ResponseWriter, r *http.Request) {
	list, err := h.svc.ListActiveLeases(r.Context())
	if err != nil {
		writeDomainError(w, err)
		return
	}
	out := make([]LeaseDTO, 0, len(list))
	for _, l := range list {
		out = append(out, toLeaseDTO(l))
	}
	writeJSON(w, http.StatusOK, map[string]any{"leases": out})
}

func (h *ServerHandler) authCaller(w http.ResponseWriter, r *http.Request) (domain.CallerIdentity, bool) {
	tok, err := extractBearer(r)
	if err != nil {
		writeDomainError(w, err)
		return domain.CallerIdentity{}, false
	}
	caller, err := h.svc.Authenticate(r.Context(), tok)
	if err != nil {
		writeDomainError(w, err)
		return domain.CallerIdentity{}, false
	}
	return caller, true
}

type acquireRequest struct {
	App       string   `json:"app"`
	Branch    string   `json:"branch"`
	Tags      []string `json:"tags"`
	RequestID string   `json:"request_id"`
}

func (h *ServerHandler) handleAcquireLease(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.authCaller(w, r)
	if !ok {
		return
	}
	var req acquireRequest
	if err := decodeJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: "リクエスト JSON が不正である: " + err.Error(), Code: "invalid_json"})
		return
	}
	reqID := strings.TrimSpace(req.RequestID)
	if reqID == "" {
		reqID = strings.TrimSpace(r.Header.Get("X-Request-Id"))
	}
	out, err := h.svc.AcquireLease(r.Context(), usecase.AcquireInput{
		App:       req.App,
		Branch:    req.Branch,
		Tags:      req.Tags,
		RequestID: reqID,
		Caller:    caller,
	})
	if err != nil {
		writeDomainError(w, err)
		return
	}
	if out.Queued {
		writeJSON(w, http.StatusAccepted, map[string]any{
			"status":       "queued",
			"queue":        toQueueDTO(*out.QueueEntry, out.QueuePosition),
			"queue_secret": out.QueueSecret,
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":       "leased",
		"lease":        toLeaseDTO(*out.Lease),
		"device":       toDeviceDTO(*out.Device),
		"lease_secret": out.LeaseSecret,
	})
}

func (h *ServerHandler) handleRenewLease(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.authCaller(w, r)
	if !ok {
		return
	}
	secret := strings.TrimSpace(r.Header.Get("X-Lease-Secret"))
	l, err := h.svc.RenewLease(r.Context(), caller, r.PathValue("id"), secret)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"lease": toLeaseDTO(l)})
}

func (h *ServerHandler) handleReleaseLease(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.authCaller(w, r)
	if !ok {
		return
	}
	secret := strings.TrimSpace(r.Header.Get("X-Lease-Secret"))
	l, err := h.svc.ReleaseLease(r.Context(), caller, r.PathValue("id"), secret)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"lease": toLeaseDTO(l)})
}

func (h *ServerHandler) handleGetQueue(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.authCaller(w, r)
	if !ok {
		return
	}
	secret := strings.TrimSpace(r.Header.Get("X-Queue-Secret"))
	q, pos, err := h.svc.GetQueueStatus(r.Context(), caller, r.PathValue("id"), secret)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"queue": toQueueDTO(q, pos)})
}

func (h *ServerHandler) handleClaimQueue(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.authCaller(w, r)
	if !ok {
		return
	}
	secret := strings.TrimSpace(r.Header.Get("X-Queue-Secret"))
	var claimReqID string
	if r.Body != nil {
		var body struct {
			RequestID string `json:"request_id"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err == nil {
			claimReqID = strings.TrimSpace(body.RequestID)
		}
	}
	if claimReqID == "" {
		claimReqID = strings.TrimSpace(r.Header.Get("X-Request-Id"))
	}
	out, err := h.svc.ClaimQueueEntry(r.Context(), caller, r.PathValue("id"), secret, claimReqID)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":       "leased",
		"lease":        toLeaseDTO(*out.Lease),
		"device":       toDeviceDTO(*out.Device),
		"lease_secret": out.LeaseSecret,
	})
}

func (h *ServerHandler) handleCancelQueue(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.authCaller(w, r)
	if !ok {
		return
	}
	secret := strings.TrimSpace(r.Header.Get("X-Queue-Secret"))
	if err := h.svc.CancelQueueEntry(r.Context(), caller, r.PathValue("id"), secret); err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"cancelled": true})
}

func (h *ServerHandler) handleForward(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.authCaller(w, r)
	if !ok {
		return
	}
	leaseID := r.PathValue("id")
	secret := strings.TrimSpace(r.Header.Get("X-Lease-Secret"))
	port, err := strconv.Atoi(r.URL.Query().Get("port"))
	if err != nil || port <= 0 || port > 65535 {
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: "port クエリが不正である", Code: "invalid_port"})
		return
	}

	// 中継役への接続確立中に返却・失効が起きても確実に切断できるよう先に登録する
	ctx, cancel := context.WithCancel(r.Context())
	unregister := h.svc.RegisterForwardCancel(leaseID, cancel)
	defer func() {
		unregister()
		cancel()
	}()

	remote, touch, err := h.svc.OpenForward(ctx, caller, leaseID, secret, port)
	if err != nil {
		writeDomainError(w, err)
		return
	}

	wsConn, err := h.upgrader.Upgrade(w, r, nil)
	if err != nil {
		_ = remote.Close()
		return
	}
	defer func() {
		_ = wsConn.Close()
		_ = remote.Close()
	}()
	if ctx.Err() != nil {
		return
	}

	wsConn.SetReadLimit(1 << 20)

	var wsWriteMu sync.Mutex
	var lastAlive atomic.Int64
	var inRemoteWrite atomic.Bool
	var wsClosed atomic.Bool
	markAlive := func() {
		lastAlive.Store(time.Now().UnixNano())
	}
	markAlive()

	wsConn.SetPongHandler(func(string) error {
		markAlive()
		return nil
	})
	wsConn.SetPingHandler(func(appData string) error {
		markAlive()
		if !wsWriteMu.TryLock() {
			return nil
		}
		defer wsWriteMu.Unlock()
		_ = wsConn.SetWriteDeadline(time.Time{})
		return wsConn.WriteControl(websocket.PongMessage, []byte(appData), time.Time{})
	})

	go func() {
		<-ctx.Done()
		_ = wsConn.Close()
		_ = remote.Close()
	}()

	// 無通信 SSH が途中のプロキシに切られないよう ping を送り、同時に相手からの受信が途絶えた無応答接続を検知する。
	// 中継役側への書き込みで ReadMessage が止まっている間 (inRemoteWrite) は誤切断しない。
	// 相手からの受信確認は wsWriteMu の空き状況に依存せず判定し、連続送信中の消失も検知する。
	go func() {
		ticker := time.NewTicker(h.wsPingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if wsClosed.Load() {
					return
				}
				if !inRemoteWrite.Load() && time.Since(time.Unix(0, lastAlive.Load())) >= h.wsDeadAfter {
					cancel()
					return
				}
				if !wsWriteMu.TryLock() {
					continue
				}
				if wsClosed.Load() {
					wsWriteMu.Unlock()
					return
				}
				_ = wsConn.SetWriteDeadline(time.Time{})
				err := wsConn.WriteMessage(websocket.PingMessage, nil)
				wsWriteMu.Unlock()
				if err != nil {
					if wsClosed.Load() {
						return
					}
					cancel()
					return
				}
			}
		}
	}()

	var copyWG sync.WaitGroup
	var clientHalfClosed atomic.Bool
	var remoteEOF atomic.Bool
	var sentHalfClose atomic.Bool
	var gotClientAck atomic.Bool
	var ackSent atomic.Bool
	var ackStartOnce sync.Once
	remoteReadDone := make(chan struct{})
	remoteCloseWriteDone := make(chan struct{})
	var remoteCloseWriteOnce sync.Once
	var remoteWaitOnce sync.Once
	closeRemoteCloseWrite := func() {
		remoteCloseWriteOnce.Do(func() {
			close(remoteCloseWriteDone)
		})
	}
	// 受信側 goroutine で wsWriteMu.Lock() を待つと下り詰まり中に ping/pong を読めず誤切断されるため、
	// half-close-ack の送信は別 goroutine に任せる。
	sendHalfCloseAckAsync := func() {
		ackStartOnce.Do(func() {
			copyWG.Add(1)
			go func() {
				defer copyWG.Done()
				wsWriteMu.Lock()
				if ctx.Err() != nil || wsClosed.Load() {
					wsWriteMu.Unlock()
					return
				}
				_ = wsConn.SetWriteDeadline(time.Time{})
				werr := wsConn.WriteMessage(websocket.TextMessage, []byte(halfCloseAckControlMsg))
				wsWriteMu.Unlock()
				if werr != nil {
					if !wsClosed.Load() {
						cancel()
					}
					return
				}
				ackSent.Store(true)
				if sentHalfClose.Load() && gotClientAck.Load() {
					wsClosed.Store(true)
					_ = wsConn.Close()
				}
			}()
		})
	}
	// 中継役側も half-close 送信後は相手の half-close-ack を受け取るまで閉じない。
	// remote.Read が終わった後にだけ WaitHalfCloseAck を呼び、NextReader の競合を避ける。
	startRemoteWait := func() {
		remoteWaitOnce.Do(func() {
			copyWG.Add(1)
			go func() {
				defer copyWG.Done()
				select {
				case <-remoteReadDone:
				case <-ctx.Done():
					return
				}
				select {
				case <-remoteCloseWriteDone:
				case <-ctx.Done():
					return
				}
				if waiter, ok := remote.(halfCloseAckWaiter); ok {
					waiter.WaitHalfCloseAck()
				}
				_ = remote.Close()
			}()
		})
	}
	copyWG.Add(2)

	// CLI(WS) -> 中継役(remote)
	go func() {
		defer copyWG.Done()
		for {
			msgType, data, readErr := wsConn.ReadMessage()
			if readErr != nil {
				if wsClosed.Load() || (clientHalfClosed.Load() && sentHalfClose.Load()) {
					return
				}
				cancel()
				return
			}
			markAlive()
			if msgType == websocket.TextMessage && string(data) == halfCloseAckControlMsg {
				gotClientAck.Store(true)
				if clientHalfClosed.Load() && remoteEOF.Load() && ackSent.Load() {
					wsClosed.Store(true)
					_ = wsConn.Close()
					return
				}
				continue
			}
			if clientHalfClosed.Load() {
				continue
			}
			if msgType == websocket.TextMessage && string(data) == halfCloseControlMsg {
				if wc, ok := remote.(writeCloser); ok {
					inRemoteWrite.Store(true)
					err := wc.CloseWrite()
					markAlive()
					inRemoteWrite.Store(false)
					if err != nil {
						cancel()
						return
					}
				}
				clientHalfClosed.Store(true)
				closeRemoteCloseWrite()
				startRemoteWait()
				sendHalfCloseAckAsync()
				// 片方向終端後も Pong と切断および half-close-ack を検知できるよう ReadMessage を継続する
				continue
			}
			if msgType != websocket.BinaryMessage || len(data) == 0 {
				continue
			}
			touch()
			inRemoteWrite.Store(true)
			_, writeErr := remote.Write(data)
			markAlive()
			inRemoteWrite.Store(false)
			if writeErr != nil {
				cancel()
				return
			}
		}
	}()

	// 中継役(remote) -> CLI(WS)
	// WS への書き込み成功は CLI の生存証拠にならないため markAlive を呼ばない。
	// touch も直近で CLI の生存が確認できているときだけ呼び、CLI 消失後の貸出延長を防ぐ。
	// half-close 送信後は相手の half-close-ack を受信するまで wsConn を閉じず、未配信データの消失を防ぐ。
	go func() {
		defer copyWG.Done()
		defer close(remoteReadDone)
		buf := make([]byte, 32*1024)
		for {
			n, readErr := remote.Read(buf)
			if n > 0 {
				if time.Since(time.Unix(0, lastAlive.Load())) < h.wsDeadAfter {
					touch()
				}
				wsWriteMu.Lock()
				_ = wsConn.SetWriteDeadline(time.Time{})
				writeErr := wsConn.WriteMessage(websocket.BinaryMessage, buf[:n])
				wsWriteMu.Unlock()
				if writeErr != nil {
					cancel()
					return
				}
			}
			if readErr != nil {
				if errors.Is(readErr, io.EOF) {
					remoteEOF.Store(true)
					sentHalfClose.Store(true)
					wsWriteMu.Lock()
					_ = wsConn.SetWriteDeadline(time.Time{})
					werr := wsConn.WriteMessage(websocket.TextMessage, []byte(halfCloseControlMsg))
					wsWriteMu.Unlock()
					if werr != nil {
						cancel()
						return
					}
					startRemoteWait()
					return
				}
				cancel()
				return
			}
		}
	}()

	copyWG.Wait()
}

func (h *ServerHandler) handleStatic(w http.ResponseWriter, r *http.Request) {
	reqPath := filepath.Clean(r.URL.Path)
	if strings.HasPrefix(reqPath, "/api/") {
		writeJSON(w, http.StatusNotFound, errorResponse{Error: "not found", Code: "not_found"})
		return
	}
	target := filepath.Join(h.staticDir, reqPath)
	if !strings.HasPrefix(target, filepath.Clean(h.staticDir)) {
		http.NotFound(w, r)
		return
	}
	if info, err := os.Stat(target); err == nil && !info.IsDir() {
		http.ServeFile(w, r, target)
		return
	}
	http.ServeFile(w, r, filepath.Join(h.staticDir, "index.html"))
}
