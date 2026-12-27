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
	"time"

	"github.com/gorilla/websocket"

	"github.com/k-wa-wa/nuage-device-farm/internal/domain"
	"github.com/k-wa-wa/nuage-device-farm/internal/usecase"
)

const (
	wsPingInterval = 20 * time.Second
	wsPongWait     = 60 * time.Second
	wsWriteWait    = 10 * time.Second
)

// Handler は中継役（egress-gateway）の HTTP / WebSocket ハンドラである。
type Handler struct {
	svc      *usecase.Relay
	network  string
	upgrader websocket.Upgrader
}

// NewRouter は中継役のルーティングを組み立てる。
func NewRouter(svc *usecase.Relay, network string) http.Handler {
	h := &Handler{
		svc:     svc,
		network: network,
		upgrader: websocket.Upgrader{
			CheckOrigin: func(*http.Request) bool { return true },
		},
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
	_ = wsConn.SetReadDeadline(time.Now().Add(wsPongWait))
	wsConn.SetPongHandler(func(string) error {
		return wsConn.SetReadDeadline(time.Now().Add(wsPongWait))
	})

	var wsWriteMu sync.Mutex
	go func() {
		ticker := time.NewTicker(wsPingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				wsWriteMu.Lock()
				_ = wsConn.SetWriteDeadline(time.Now().Add(wsWriteWait))
				err := wsConn.WriteMessage(websocket.PingMessage, nil)
				wsWriteMu.Unlock()
				if err != nil {
					cancel()
					return
				}
			}
		}
	}()

	done := make(chan struct{}, 2)

	// サーバー(WS) -> デバイス(TCP)
	go func() {
		defer func() { done <- struct{}{} }()
		for {
			msgType, data, readErr := wsConn.ReadMessage()
			if readErr != nil {
				cancel()
				return
			}
			if msgType != websocket.BinaryMessage || len(data) == 0 {
				continue
			}
			if _, writeErr := tcpConn.Write(data); writeErr != nil {
				cancel()
				return
			}
		}
	}()

	// デバイス(TCP) -> サーバー(WS)
	go func() {
		defer func() { done <- struct{}{} }()
		buf := make([]byte, 32*1024)
		for {
			n, readErr := tcpConn.Read(buf)
			if n > 0 {
				wsWriteMu.Lock()
				_ = wsConn.SetWriteDeadline(time.Now().Add(wsWriteWait))
				writeErr := wsConn.WriteMessage(websocket.BinaryMessage, buf[:n])
				wsWriteMu.Unlock()
				if writeErr != nil {
					cancel()
					return
				}
			}
			if readErr != nil {
				cancel()
				return
			}
		}
	}()

	<-done
}
