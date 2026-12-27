package relayclient

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"github.com/k-wa-wa/nuage-device-farm/internal/domain"
	"github.com/k-wa-wa/nuage-device-farm/internal/infra/spiffe"
	"github.com/k-wa-wa/nuage-device-farm/internal/usecase"
)

// Client は予約サーバーから中継役（egress-gateway）へ接続するクライアントである。
type Client struct {
	policy      domain.Policy
	jwtFile     string
	overrideURL string
	httpClient  *http.Client
	wsDialer    *websocket.Dialer
}

// NewClient は中継役クライアントを生成する。
func NewClient(policy domain.Policy, jwtFile, overrideURL string) *Client {
	return &Client{
		policy:      policy,
		jwtFile:     strings.TrimSpace(jwtFile),
		overrideURL: strings.TrimRight(strings.TrimSpace(overrideURL), "/"),
		httpClient:  &http.Client{Timeout: 15 * time.Second},
		wsDialer: &websocket.Dialer{
			HandshakeTimeout: 10 * time.Second,
		},
	}
}

func (c *Client) baseURL(network string) (string, error) {
	if c.overrideURL != "" {
		return c.overrideURL, nil
	}
	spec, ok := c.policy.Networks[network]
	if !ok || spec.RelayURL == "" {
		return "", fmt.Errorf("%w: ネットワーク %q の中継役 URL が未設定である", domain.ErrNotFound, network)
	}
	return strings.TrimRight(spec.RelayURL, "/"), nil
}

func (c *Client) authHeader() (http.Header, error) {
	tok, err := spiffe.ReadTokenFile(c.jwtFile)
	if err != nil {
		return nil, err
	}
	h := http.Header{}
	h.Set("Authorization", "Bearer "+tok)
	return h, nil
}

type checkReq struct {
	Hostname   string `json:"hostname"`
	DeviceType string `json:"device_type"`
}

type checkResp struct {
	Healthy   bool   `json:"healthy"`
	ErrorKind string `json:"error_kind"`
	Message   string `json:"message"`
}

// CheckHealth は中継役に死活監視を依頼する。
func (c *Client) CheckHealth(ctx context.Context, network, hostname, deviceType string) (usecase.HealthCheckResult, error) {
	base, err := c.baseURL(network)
	if err != nil {
		return usecase.HealthCheckResult{}, err
	}
	headers, err := c.authHeader()
	if err != nil {
		return usecase.HealthCheckResult{}, err
	}
	payload, err := json.Marshal(checkReq{Hostname: hostname, DeviceType: deviceType})
	if err != nil {
		return usecase.HealthCheckResult{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/check", bytes.NewReader(payload))
	if err != nil {
		return usecase.HealthCheckResult{}, err
	}
	req.Header = headers
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return usecase.HealthCheckResult{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return usecase.HealthCheckResult{}, fmt.Errorf("中継役の死活監視が失敗した (status=%d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var out checkResp
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return usecase.HealthCheckResult{}, err
	}
	return usecase.HealthCheckResult{
		Healthy:   out.Healthy,
		ErrorKind: domain.HealthErrorKind(out.ErrorKind),
		Message:   out.Message,
	}, nil
}

type discoverResp struct {
	Devices []struct {
		Hostname string   `json:"hostname"`
		Services []string `json:"services"`
		Network  string   `json:"network"`
	} `json:"devices"`
}

// Discover は中継役に同じ網の機器候補探索を依頼する。
func (c *Client) Discover(ctx context.Context, network string) ([]domain.DiscoveredDevice, error) {
	base, err := c.baseURL(network)
	if err != nil {
		return nil, err
	}
	headers, err := c.authHeader()
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/discover", nil)
	if err != nil {
		return nil, err
	}
	req.Header = headers

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("中継役の機器探索が失敗した (status=%d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var out discoverResp
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	res := make([]domain.DiscoveredDevice, 0, len(out.Devices))
	for _, d := range out.Devices {
		netName := d.Network
		if netName == "" {
			netName = network
		}
		res = append(res, domain.DiscoveredDevice{
			Hostname: d.Hostname,
			Services: d.Services,
			Network:  netName,
		})
	}
	return res, nil
}

// DialForward は中継役への WebSocket 中継接続を開き、バイナリストリームを返す。
func (c *Client) DialForward(ctx context.Context, network, hostname, deviceType string, port int) (io.ReadWriteCloser, error) {
	base, err := c.baseURL(network)
	if err != nil {
		return nil, err
	}
	u, err := url.Parse(base)
	if err != nil {
		return nil, err
	}
	switch u.Scheme {
	case "https":
		u.Scheme = "wss"
	default:
		u.Scheme = "ws"
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/ws/forward"
	q := u.Query()
	q.Set("host", hostname)
	q.Set("type", deviceType)
	q.Set("port", strconv.Itoa(port))
	u.RawQuery = q.Encode()

	headers, err := c.authHeader()
	if err != nil {
		return nil, err
	}
	conn, resp, err := c.wsDialer.DialContext(ctx, u.String(), headers)
	if err != nil {
		if resp != nil {
			defer resp.Body.Close()
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
			return nil, fmt.Errorf("中継役接続に失敗した (status=%d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
		}
		return nil, err
	}
	return NewWSStream(conn), nil
}

// HalfCloseControlMessage は WebSocket 上で TCP の片方向終端（CloseWrite）を伝える制御テキストである。
const HalfCloseControlMessage = "half-close"

// HalfCloseAckControlMessage は相手の片方向終端を受信し終えたことを伝える制御テキストである。
const HalfCloseAckControlMessage = "half-close-ack"

const defaultWSStreamPingInterval = 15 * time.Second

// WSStream は WebSocket 接続を io.ReadWriteCloser として扱う。
// CloseWrite にも対応し、片方向終端とその完了確認（half-close-ack）を相手側へ伝える。
type WSStream struct {
	conn           *websocket.Conn
	mu             sync.Mutex
	reader         io.Reader
	eof            bool
	halfCloseSent  atomic.Bool
	peerHalfClosed atomic.Bool
	ackReceived    atomic.Bool
	ackCh          chan struct{}
	ackOnce        sync.Once
	pongCh         chan string
	closed         chan struct{}
	closeOnce      sync.Once
}

// NewWSStream は WebSocket バイナリストリームを生成する。
// 背圧による切断を防ぐため、データ読み書きおよび pong 応答には期限を付けない。
// 送信が詰まっている間に ping が届いても受信を止めないよう、pong 応答は別 goroutine へ逃がし、
// 送信中であれば省く。さらに定期 ping を送り、サーバー→CLI 側が詰まっていても中継役へ生存を伝える。
func NewWSStream(conn *websocket.Conn) *WSStream {
	return NewWSStreamWithPingInterval(conn, defaultWSStreamPingInterval)
}

// NewWSStreamWithPingInterval は ping 間隔を指定して WSStream を生成する。
func NewWSStreamWithPingInterval(conn *websocket.Conn, pingInterval time.Duration) *WSStream {
	if pingInterval <= 0 {
		pingInterval = defaultWSStreamPingInterval
	}
	s := &WSStream{
		conn:   conn,
		ackCh:  make(chan struct{}),
		pongCh: make(chan string, 1),
		closed: make(chan struct{}),
	}
	conn.SetPingHandler(func(appData string) error {
		select {
		case s.pongCh <- appData:
		default:
		}
		return nil
	})
	go func() {
		ticker := time.NewTicker(pingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-s.closed:
				return
			case data := <-s.pongCh:
				if !s.mu.TryLock() {
					continue
				}
				_ = s.conn.SetWriteDeadline(time.Time{})
				err := s.conn.WriteControl(websocket.PongMessage, []byte(data), time.Time{})
				s.mu.Unlock()
				if err != nil {
					_ = s.Close()
					return
				}
			case <-ticker.C:
				if !s.mu.TryLock() {
					continue
				}
				_ = s.conn.SetWriteDeadline(time.Time{})
				err := s.conn.WriteControl(websocket.PingMessage, nil, time.Time{})
				s.mu.Unlock()
				if err != nil {
					_ = s.Close()
					return
				}
			}
		}
	}()
	return s
}

func (s *WSStream) Read(p []byte) (int, error) {
	if s.eof {
		return 0, io.EOF
	}
	for {
		if s.reader == nil {
			msgType, r, err := s.conn.NextReader()
			if err != nil {
				return 0, err
			}
			if msgType == websocket.TextMessage {
				ctrl, err := io.ReadAll(io.LimitReader(r, 64))
				if err == nil {
					switch string(ctrl) {
					case HalfCloseControlMessage:
						s.peerHalfClosed.Store(true)
						s.mu.Lock()
						_ = s.conn.SetWriteDeadline(time.Time{})
						_ = s.conn.WriteMessage(websocket.TextMessage, []byte(HalfCloseAckControlMessage))
						s.mu.Unlock()
						s.eof = true
						return 0, io.EOF
					case HalfCloseAckControlMessage:
						s.markAckReceived()
						continue
					}
				}
				continue
			}
			if msgType != websocket.BinaryMessage {
				continue
			}
			s.reader = r
		}
		n, err := s.reader.Read(p)
		if err == io.EOF {
			s.reader = nil
			if n > 0 {
				return n, nil
			}
			continue
		}
		return n, err
	}
}

func (s *WSStream) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = s.conn.SetWriteDeadline(time.Time{})
	if err := s.conn.WriteMessage(websocket.BinaryMessage, p); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (s *WSStream) markAckReceived() {
	s.ackReceived.Store(true)
	s.ackOnce.Do(func() {
		close(s.ackCh)
	})
}

// CloseWrite は送信側の終端（TCP FIN 相当）を WebSocket の制御テキストで伝える。
func (s *WSStream) CloseWrite() error {
	s.halfCloseSent.Store(true)
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = s.conn.SetWriteDeadline(time.Time{})
	return s.conn.WriteMessage(websocket.TextMessage, []byte(HalfCloseControlMessage))
}

// WaitHalfCloseAck は Read が io.EOF を返した後に呼び出し、送信済み half-close に対する
// 相手の完了確認（half-close-ack）または接続終了まで読み続ける。
// Read と同時に呼び出してはならない。
func (s *WSStream) WaitHalfCloseAck() {
	if !s.halfCloseSent.Load() || s.ackReceived.Load() {
		return
	}
	for {
		select {
		case <-s.closed:
			return
		case <-s.ackCh:
			return
		default:
		}
		msgType, r, err := s.conn.NextReader()
		if err != nil {
			return
		}
		if msgType == websocket.TextMessage {
			ctrl, rerr := io.ReadAll(io.LimitReader(r, 64))
			if rerr == nil && string(ctrl) == HalfCloseAckControlMessage {
				s.markAckReceived()
				return
			}
			continue
		}
		_, _ = io.Copy(io.Discard, r)
	}
}

// Close は送信側のロック (s.mu) を待たず即座に下位接続を閉じ、詰まった Write を解除する。
func (s *WSStream) Close() error {
	s.closeOnce.Do(func() {
		close(s.closed)
	})
	return s.conn.Close()
}
