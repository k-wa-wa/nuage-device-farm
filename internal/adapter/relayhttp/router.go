package relayhttp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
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

// RouterOption は中継役 HTTP ルーターの任意設定である。
type RouterOption func(*Handler)

// WithWSKeepalive は WebSocket 中継の ping 送信間隔と無応答切断閾値を設定する。
func WithWSKeepalive(pingInterval, deadAfter time.Duration) RouterOption {
	return func(h *Handler) {
		if pingInterval > 0 {
			h.wsPingInterval = pingInterval
		}
		if deadAfter > 0 {
			h.wsDeadAfter = deadAfter
		}
	}
}

// Handler は中継役（egress-gateway）の HTTP / WebSocket ハンドラである。
type Handler struct {
	svc            *usecase.Relay
	network        string
	upgrader       websocket.Upgrader
	wsPingInterval time.Duration
	wsDeadAfter    time.Duration
}

// NewRouter は中継役のルーティングを組み立てる。
func NewRouter(svc *usecase.Relay, network string, opts ...RouterOption) http.Handler {
	h := &Handler{
		svc:     svc,
		network: network,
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
	mux.HandleFunc("GET /api/discover", h.handleDiscover)
	mux.HandleFunc("POST /api/check", h.handleCheck)
	mux.HandleFunc("GET /ws/forward", h.handleForward)
	return mux
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrUnauthorized):
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": err.Error()})
	case errors.Is(err, domain.ErrAuthUnavailable):
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error()})
	case errors.Is(err, domain.ErrForbidden):
		writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
	case errors.Is(err, domain.ErrPolicyDenied):
		writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
	case errors.Is(err, domain.ErrInvalidInput):
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
	case errors.Is(err, domain.ErrNotFound):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
	default:
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
	}
}

func (h *Handler) auth(w http.ResponseWriter, r *http.Request) bool {
	header := strings.TrimSpace(r.Header.Get("Authorization"))
	prefix, tok, ok := strings.Cut(header, " ")
	if !ok || !strings.EqualFold(prefix, "Bearer") || strings.TrimSpace(tok) == "" {
		writeErr(w, domain.ErrUnauthorized)
		return false
	}
	if _, err := h.svc.Authenticate(r.Context(), strings.TrimSpace(tok)); err != nil {
		writeErr(w, err)
		return false
	}
	return true
}

func (h *Handler) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (h *Handler) handleDiscover(w http.ResponseWriter, r *http.Request) {
	if !h.auth(w, r) {
		return
	}
	devs, err := h.svc.Discover(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	type item struct {
		Hostname string   `json:"hostname"`
		Services []string `json:"services"`
		Network  string   `json:"network"`
	}
	out := make([]item, 0, len(devs))
	for _, d := range devs {
		netName := d.Network
		if netName == "" {
			netName = h.network
		}
		out = append(out, item{Hostname: d.Hostname, Services: d.Services, Network: netName})
	}
	writeJSON(w, http.StatusOK, map[string]any{"devices": out})
}

type checkReq struct {
	Hostname   string `json:"hostname"`
	DeviceType string `json:"device_type"`
}

func (h *Handler) handleCheck(w http.ResponseWriter, r *http.Request) {
	if !h.auth(w, r) {
		return
	}
	var req checkReq
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<16))
	if err := dec.Decode(&req); err != nil {
		writeErr(w, domain.ErrInvalidInput)
		return
	}
	res, err := h.svc.CheckDeviceHealth(r.Context(), req.Hostname, req.DeviceType)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"healthy":    res.Healthy,
		"error_kind": string(res.ErrorKind),
		"message":    res.Message,
	})
}

func (h *Handler) handleForward(w http.ResponseWriter, r *http.Request) {
	if !h.auth(w, r) {
		return
	}
	host := r.URL.Query().Get("host")
	deviceType := r.URL.Query().Get("type")
	port, err := strconv.Atoi(r.URL.Query().Get("port"))
	if err != nil || port <= 0 || port > 65535 {
		writeErr(w, domain.ErrInvalidInput)
		return
	}

	tcpConn, err := h.svc.DialForward(r.Context(), host, deviceType, port)
	if err != nil {
		writeErr(w, err)
		return
	}

	wsConn, err := h.upgrader.Upgrade(w, r, nil)
	if err != nil {
		_ = tcpConn.Close()
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		cancel()
		_ = wsConn.Close()
		_ = tcpConn.Close()
	}()
	go func() {
		<-ctx.Done()
		_ = wsConn.Close()
		_ = tcpConn.Close()
	}()

	wsConn.SetReadLimit(1 << 20)

	var wsWriteMu sync.Mutex
	var lastAlive atomic.Int64
	var inTCPWrite atomic.Bool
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

	// 無通信時の接続維持のため ping を送り、同時に相手からの受信が途絶えた無応答接続を検知する。
	// デバイス側への書き込みで ReadMessage が止まっている間 (inTCPWrite) は誤切断しない。
	// 相手からの受信確認は wsWriteMu の空き状況に依存せず判定し、連続送信中の消失も検知する。
	go func() {
		ticker := time.NewTicker(h.wsPingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if !inTCPWrite.Load() && time.Since(time.Unix(0, lastAlive.Load())) >= h.wsDeadAfter {
					cancel()
					return
				}
				if !wsWriteMu.TryLock() {
					continue
				}
				_ = wsConn.SetWriteDeadline(time.Time{})
				err := wsConn.WriteMessage(websocket.PingMessage, nil)
				wsWriteMu.Unlock()
				if err != nil {
					cancel()
					return
				}
			}
		}
	}()

	var copyWG sync.WaitGroup
	var clientHalfClosed atomic.Bool
	var tcpEOF atomic.Bool
	var sentHalfClose atomic.Bool
	var gotClientAck atomic.Bool
	var ackSent atomic.Bool
	var ackStartOnce sync.Once
	// 受信側 goroutine で wsWriteMu.Lock() を待つと下り詰まり中に ping/pong を読めず誤切断されるため、
	// half-close-ack の送信は別 goroutine に任せる。
	sendHalfCloseAckAsync := func() {
		ackStartOnce.Do(func() {
			copyWG.Add(1)
			go func() {
				defer copyWG.Done()
				wsWriteMu.Lock()
				if ctx.Err() != nil {
					wsWriteMu.Unlock()
					return
				}
				_ = wsConn.SetWriteDeadline(time.Time{})
				werr := wsConn.WriteMessage(websocket.TextMessage, []byte(halfCloseAckControlMsg))
				wsWriteMu.Unlock()
				if werr != nil {
					cancel()
					return
				}
				ackSent.Store(true)
				if sentHalfClose.Load() && gotClientAck.Load() {
					cancel()
				}
			}()
		})
	}
	copyWG.Add(2)

	// サーバー(WS) -> デバイス(TCP)
	go func() {
		defer copyWG.Done()
		for {
			msgType, data, readErr := wsConn.ReadMessage()
			if readErr != nil {
				cancel()
				return
			}
			markAlive()
			if msgType == websocket.TextMessage && string(data) == halfCloseAckControlMsg {
				gotClientAck.Store(true)
				if clientHalfClosed.Load() && tcpEOF.Load() && ackSent.Load() {
					cancel()
					return
				}
				continue
			}
			if clientHalfClosed.Load() {
				continue
			}
			if msgType == websocket.TextMessage && string(data) == halfCloseControlMsg {
				if wc, ok := tcpConn.(writeCloser); ok {
					inTCPWrite.Store(true)
					err := wc.CloseWrite()
					markAlive()
					inTCPWrite.Store(false)
					if err != nil {
						cancel()
						return
					}
				}
				clientHalfClosed.Store(true)
				sendHalfCloseAckAsync()
				// 片方向終端後も Pong と切断および half-close-ack を検知できるよう ReadMessage を継続する
				continue
			}
			if msgType != websocket.BinaryMessage || len(data) == 0 {
				continue
			}
			inTCPWrite.Store(true)
			_, writeErr := tcpConn.Write(data)
			markAlive()
			inTCPWrite.Store(false)
			if writeErr != nil {
				cancel()
				return
			}
		}
	}()

	// デバイス(TCP) -> サーバー(WS)
	// WS への書き込み成功は相手の生存証拠にならないため、ここでは markAlive を呼ばない。
	// half-close 送信後は相手の half-close-ack を受信するまでソケットを閉じず、未配信データの消失を防ぐ。
	go func() {
		defer copyWG.Done()
		buf := make([]byte, 32*1024)
		for {
			n, readErr := tcpConn.Read(buf)
			if n > 0 {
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
					tcpEOF.Store(true)
					sentHalfClose.Store(true)
					wsWriteMu.Lock()
					_ = wsConn.SetWriteDeadline(time.Time{})
					werr := wsConn.WriteMessage(websocket.TextMessage, []byte(halfCloseControlMsg))
					wsWriteMu.Unlock()
					if werr != nil {
						cancel()
					}
					return
				}
				cancel()
				return
			}
		}
	}()

	copyWG.Wait()
}
