package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/k-wa-wa/nuage-device-farm/internal/infra/spiffe"
)

// 終了コード定義（スクリプト向け）
const (
	ExitOK          = 0
	ExitError       = 1
	ExitUsage       = 2
	ExitQueued      = 3
	ExitAuth        = 4
	ExitConflict    = 5
	ExitInterrupted = 130
)

// APIError はサーバーから返った HTTP エラーである。
type APIError struct {
	Status int
	Code   string
	Msg    string
}

func (e *APIError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("API エラー (%d %s): %s", e.Status, e.Code, e.Msg)
	}
	return fmt.Sprintf("API エラー (%d): %s", e.Status, e.Msg)
}

// ExitCodeForError はエラーを CLI 終了コードへ対応づける。
func ExitCodeForError(err error) int {
	if errors.Is(err, context.Canceled) {
		return ExitInterrupted
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		switch apiErr.Status {
		case http.StatusUnauthorized, http.StatusForbidden:
			return ExitAuth
		case http.StatusNotFound, http.StatusConflict, http.StatusGone:
			return ExitConflict
		case http.StatusBadRequest:
			return ExitUsage
		}
	}
	return ExitError
}

// Client は予約サーバーを呼ぶ CLI 用 HTTP / WebSocket クライアントである。
type Client struct {
	baseURL    string
	jwtFile    string
	httpClient *http.Client
	wsDialer   *websocket.Dialer
}

// NewClient は CLI クライアントを生成する。
func NewClient(baseURL, jwtFile string) (*Client, error) {
	u := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if u == "" {
		return nil, errors.New("サーバー URL (--server または DEVICE_FARM_SERVER_URL) が未設定である")
	}
	parsed, err := url.Parse(u)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return nil, fmt.Errorf("サーバー URL %q が不正である", u)
	}
	return &Client{
		baseURL:    u,
		jwtFile:    strings.TrimSpace(jwtFile),
		httpClient: &http.Client{Timeout: 30 * time.Second},
		wsDialer:   &websocket.Dialer{HandshakeTimeout: 10 * time.Second},
	}, nil
}

func (c *Client) requireJWT() (string, error) {
	return spiffe.ReadTokenFile(c.jwtFile)
}

func (c *Client) doJSON(ctx context.Context, method, path string, needAuth bool, extraHeaders map[string]string, reqBody any, dst any) (int, error) {
	var bodyReader io.Reader
	if reqBody != nil {
		b, err := json.Marshal(reqBody)
		if err != nil {
			return 0, err
		}
		bodyReader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bodyReader)
	if err != nil {
		return 0, err
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if needAuth {
		tok, err := c.requireJWT()
		if err != nil {
			return 0, err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	for k, v := range extraHeaders {
		if v != "" {
			req.Header.Set(k, v)
		}
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return resp.StatusCode, err
	}
	if resp.StatusCode >= 400 {
		var e struct {
			Error string `json:"error"`
			Code  string `json:"code"`
		}
		if json.Unmarshal(raw, &e) == nil && e.Error != "" {
			return resp.StatusCode, &APIError{Status: resp.StatusCode, Code: e.Code, Msg: e.Error}
		}
		return resp.StatusCode, &APIError{Status: resp.StatusCode, Msg: strings.TrimSpace(string(raw))}
	}
	if dst != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, dst); err != nil {
			return resp.StatusCode, err
		}
	}
	return resp.StatusCode, nil
}

// AcquireResponse は acquire API の応答である。
type AcquireResponse struct {
	Status      string         `json:"status"`
	Lease       *LeaseInfo     `json:"lease,omitempty"`
	Device      *DeviceInfo    `json:"device,omitempty"`
	LeaseSecret string         `json:"lease_secret,omitempty"`
	Queue       *QueueInfo     `json:"queue,omitempty"`
	QueueSecret string         `json:"queue_secret,omitempty"`
}

// DeviceInfo は CLI が表示するデバイス情報である。
type DeviceInfo struct {
	ID              string   `json:"id"`
	Name            string   `json:"name"`
	Hostname        string   `json:"hostname"`
	DeviceType      string   `json:"device_type"`
	Tags            []string `json:"tags"`
	Network         string   `json:"network"`
	HealthStatus    string   `json:"health_status"`
	HealthErrorKind string   `json:"health_error_kind"`
}

// LeaseInfo は CLI が表示する貸出情報である。
type LeaseInfo struct {
	ID             string     `json:"id"`
	DeviceID       string     `json:"device_id"`
	App            string     `json:"app"`
	Branch         string     `json:"branch"`
	RequestedTags  []string   `json:"requested_tags"`
	Status         string     `json:"status"`
	EndedReason    string     `json:"ended_reason,omitempty"`
	StartedAt      time.Time  `json:"started_at"`
	LastActivityAt time.Time  `json:"last_activity_at"`
	ExpiresAt      time.Time  `json:"expires_at"`
	EndedAt        *time.Time `json:"ended_at,omitempty"`
}

// QueueInfo は順番待ち情報である。
type QueueInfo struct {
	ID               string     `json:"id"`
	App              string     `json:"app"`
	Branch           string     `json:"branch"`
	RequestedTags    []string   `json:"requested_tags"`
	Status           string     `json:"status"`
	AssignedDeviceID *string    `json:"assigned_device_id,omitempty"`
	Position         int        `json:"position,omitempty"`
	HeartbeatAt      time.Time  `json:"heartbeat_at"`
	ClaimExpiresAt   *time.Time `json:"claim_expires_at,omitempty"`
}

// LeaseDetailResponse は貸出詳細 API の応答である。
type LeaseDetailResponse struct {
	Lease        LeaseInfo  `json:"lease"`
	Device       DeviceInfo `json:"device"`
	AllowedPorts []int      `json:"allowed_ports"`
}

// OverviewResponse は list コマンド向けの一覧応答である。
type OverviewResponse struct {
	Devices []struct {
		Device            DeviceInfo `json:"device"`
		State             string     `json:"state"`
		ActiveLease       *LeaseInfo `json:"active_lease,omitempty"`
		ActiveReservation *struct {
			ID         string     `json:"id"`
			ReservedBy string     `json:"reserved_by"`
			Mode       string     `json:"mode"`
			StartsAt   time.Time  `json:"starts_at"`
			EndsAt     *time.Time `json:"ends_at,omitempty"`
		} `json:"active_reservation,omitempty"`
	} `json:"devices"`
	Queue []QueueInfo `json:"queue"`
}

// Acquire は貸出を要求する。
func (c *Client) Acquire(ctx context.Context, app, branch string, tags []string) (AcquireResponse, error) {
	var out AcquireResponse
	_, err := c.doJSON(ctx, http.MethodPost, "/api/v1/leases/acquire", true, nil, map[string]any{
		"app":    app,
		"branch": branch,
		"tags":   tags,
	}, &out)
	return out, err
}

// GetQueue は順番待ち状態を取得する。
func (c *Client) GetQueue(ctx context.Context, queueID, queueSecret string) (QueueInfo, error) {
	var resp struct {
		Queue QueueInfo `json:"queue"`
	}
	_, err := c.doJSON(ctx, http.MethodGet, "/api/v1/queue/"+url.PathEscape(queueID), true, map[string]string{
		"X-Queue-Secret": queueSecret,
	}, nil, &resp)
	return resp.Queue, err
}

// ClaimQueue は割り当て済み順番待ちを貸出として確定する。
func (c *Client) ClaimQueue(ctx context.Context, queueID, queueSecret string) (AcquireResponse, error) {
	var out AcquireResponse
	_, err := c.doJSON(ctx, http.MethodPost, "/api/v1/queue/"+url.PathEscape(queueID)+"/claim", true, map[string]string{
		"X-Queue-Secret": queueSecret,
	}, nil, &out)
	return out, err
}

// CancelQueue は順番待ちを取り消す。
func (c *Client) CancelQueue(ctx context.Context, queueID, queueSecret string) error {
	_, err := c.doJSON(ctx, http.MethodDelete, "/api/v1/queue/"+url.PathEscape(queueID), true, map[string]string{
		"X-Queue-Secret": queueSecret,
	}, nil, nil)
	return err
}

// GetLease は貸出の有効性・デバイス・許可ポートを取得する。
func (c *Client) GetLease(ctx context.Context, leaseID, secret string) (LeaseDetailResponse, error) {
	var out LeaseDetailResponse
	_, err := c.doJSON(ctx, http.MethodGet, "/api/v1/leases/"+url.PathEscape(leaseID), true, map[string]string{
		"X-Lease-Secret": secret,
	}, nil, &out)
	return out, err
}

// Renew は貸出を延長する。
func (c *Client) Renew(ctx context.Context, leaseID, secret string) (LeaseInfo, error) {
	var resp struct {
		Lease LeaseInfo `json:"lease"`
	}
	_, err := c.doJSON(ctx, http.MethodPost, "/api/v1/leases/"+url.PathEscape(leaseID)+"/renew", true, map[string]string{
		"X-Lease-Secret": secret,
	}, nil, &resp)
	return resp.Lease, err
}

// Release は貸出を返却する。
func (c *Client) Release(ctx context.Context, leaseID, secret string) (LeaseInfo, error) {
	var resp struct {
		Lease LeaseInfo `json:"lease"`
	}
	_, err := c.doJSON(ctx, http.MethodPost, "/api/v1/leases/"+url.PathEscape(leaseID)+"/release", true, map[string]string{
		"X-Lease-Secret": secret,
	}, nil, &resp)
	return resp.Lease, err
}

// List は全台の状態と順番待ち一覧を取得する。
func (c *Client) List(ctx context.Context) (OverviewResponse, error) {
	var out OverviewResponse
	_, err := c.doJSON(ctx, http.MethodGet, "/api/v1/overview", false, nil, nil, &out)
	return out, err
}

// DialForwardWS は予約サーバーの WebSocket ポートフォワードを開く。
func (c *Client) DialForwardWS(ctx context.Context, leaseID, secret string, remotePort int) (*websocket.Conn, error) {
	tok, err := c.requireJWT()
	if err != nil {
		return nil, err
	}
	u, err := url.Parse(c.baseURL)
	if err != nil {
		return nil, err
	}
	if u.Scheme == "https" {
		u.Scheme = "wss"
	} else {
		u.Scheme = "ws"
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/api/v1/leases/" + url.PathEscape(leaseID) + "/forward"
	q := u.Query()
	q.Set("port", strconv.Itoa(remotePort))
	u.RawQuery = q.Encode()

	headers := http.Header{}
	headers.Set("Authorization", "Bearer "+tok)
	headers.Set("X-Lease-Secret", secret)

	conn, resp, err := c.wsDialer.DialContext(ctx, u.String(), headers)
	if err != nil {
		if resp != nil {
			defer resp.Body.Close()
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			var e struct {
				Error string `json:"error"`
				Code  string `json:"code"`
			}
			if json.Unmarshal(raw, &e) == nil && e.Error != "" {
				return nil, &APIError{Status: resp.StatusCode, Code: e.Code, Msg: e.Error}
			}
			return nil, &APIError{Status: resp.StatusCode, Msg: strings.TrimSpace(string(raw))}
		}
		return nil, err
	}
	return conn, nil
}

// BridgeTCPAndWS はローカル TCP 接続と WebSocket 接続のバイト列を双方向に中継する。
// 背圧による切断を防ぐため、データ読み書きおよび pong 応答には期限を付けない。
// 送信が詰まっている間に ping が届いても受信を止めないよう、pong 応答は別 goroutine へ逃がし、
// 送信中であれば省く。
func BridgeTCPAndWS(ctx context.Context, tcpConn io.ReadWriteCloser, wsConn *websocket.Conn) error {
	bctx, cancel := context.WithCancel(ctx)
	defer func() {
		cancel()
		_ = tcpConn.Close()
		_ = wsConn.Close()
	}()
	go func() {
		<-bctx.Done()
		_ = tcpConn.Close()
		_ = wsConn.Close()
	}()

	pongCh := make(chan string, 1)
	wsConn.SetPingHandler(func(appData string) error {
		select {
		case pongCh <- appData:
		default:
		}
		return nil
	})

	var wsWriteMu sync.Mutex
	errCh := make(chan error, 2)

	go func() {
		for {
			select {
			case <-bctx.Done():
				return
			case data := <-pongCh:
				if !wsWriteMu.TryLock() {
					continue
				}
				_ = wsConn.SetWriteDeadline(time.Time{})
				err := wsConn.WriteControl(websocket.PongMessage, []byte(data), time.Time{})
				wsWriteMu.Unlock()
				if err != nil {
					cancel()
					return
				}
			}
		}
	}()

	// TCP -> WS
	go func() {
		buf := make([]byte, 32*1024)
		for {
			n, err := tcpConn.Read(buf)
			if n > 0 {
				wsWriteMu.Lock()
				_ = wsConn.SetWriteDeadline(time.Time{})
				werr := wsConn.WriteMessage(websocket.BinaryMessage, buf[:n])
				wsWriteMu.Unlock()
				if werr != nil {
					errCh <- werr
					cancel()
					return
				}
			}
			if err != nil {
				errCh <- err
				cancel()
				return
			}
		}
	}()

	// WS -> TCP
	go func() {
		for {
			msgType, data, err := wsConn.ReadMessage()
			if err != nil {
				errCh <- err
				cancel()
				return
			}
			if msgType != websocket.BinaryMessage || len(data) == 0 {
				continue
			}
			if _, werr := tcpConn.Write(data); werr != nil {
				errCh <- werr
				cancel()
				return
			}
		}
	}()

	err := <-errCh
	if errors.Is(err, io.EOF) || errors.Is(bctx.Err(), context.Canceled) {
		return nil
	}
	return err
}
