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
	"time"

	"github.com/gorilla/websocket"

	"github.com/k-wa-wa/nuage-device-farm/internal/domain"
	"github.com/k-wa-wa/nuage-device-farm/internal/infra/spiffe"
	"github.com/k-wa-wa/nuage-device-farm/internal/usecase"
)

// Client は予約サーバーから中継役（egress-gateway）へ接続するクライアントである。
type Client struct {
	policy        domain.Policy
	jwtFile       string
	overrideURL   string
	httpClient    *http.Client
	wsDialer      *websocket.Dialer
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

// WSStream は WebSocket 接続を io.ReadWriteCloser として扱う。
type WSStream struct {
	conn   *websocket.Conn
	mu     sync.Mutex
	reader io.Reader
}

const (
	wsReadWait  = 60 * time.Second
	wsWriteWait = 10 * time.Second
)

// NewWSStream は WebSocket バイナリストリームを生成する。
func NewWSStream(conn *websocket.Conn) *WSStream {
	_ = conn.SetReadDeadline(time.Now().Add(wsReadWait))
	conn.SetPingHandler(func(appData string) error {
		_ = conn.SetReadDeadline(time.Now().Add(wsReadWait))
		return conn.WriteControl(websocket.PongMessage, []byte(appData), time.Now().Add(wsWriteWait))
	})
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(wsReadWait))
	})
	return &WSStream{conn: conn}
}

func (s *WSStream) Read(p []byte) (int, error) {
	for {
		if s.reader == nil {
			msgType, r, err := s.conn.NextReader()
			if err != nil {
				return 0, err
			}
			_ = s.conn.SetReadDeadline(time.Now().Add(wsReadWait))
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
	_ = s.conn.SetWriteDeadline(time.Now().Add(wsWriteWait))
	if err := s.conn.WriteMessage(websocket.BinaryMessage, p); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (s *WSStream) Close() error {
	s.mu.Lock()
	_ = s.conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
	s.mu.Unlock()
	return s.conn.Close()
}
