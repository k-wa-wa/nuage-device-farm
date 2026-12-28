package relayhttp_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/k-wa-wa/nuage-device-farm/internal/adapter/relayhttp"
	"github.com/k-wa-wa/nuage-device-farm/internal/domain"
	"github.com/k-wa-wa/nuage-device-farm/internal/infra/relayclient"
	"github.com/k-wa-wa/nuage-device-farm/internal/infra/tcpdial"
	"github.com/k-wa-wa/nuage-device-farm/internal/usecase"
)

type staticSubVerifier struct{ sub string }

func (v staticSubVerifier) Verify(context.Context, string) (string, error) { return v.sub, nil }

type staticResolver struct{ addr netip.Addr }

func (r staticResolver) Resolve(context.Context, string) (netip.Addr, error) { return r.addr, nil }
func (r staticResolver) Invalidate(string)                                   {}
func (r staticResolver) Discover(context.Context) ([]domain.DiscoveredDevice, error) {
	return []domain.DiscoveredDevice{{Hostname: "pi-1.local", Network: "lan"}}, nil
}

type trackingDialer struct {
	inner  usecase.TCPDialer
	closed chan struct{}
	once   sync.Once
}

func (d *trackingDialer) Dial(ctx context.Context, addr netip.Addr, deviceType string, port int) (net.Conn, error) {
	c, err := d.inner.Dial(ctx, addr, deviceType, port)
	if err != nil {
		return nil, err
	}
	return &closeNotifyTCP{Conn: c, onClose: func() {
		d.once.Do(func() { close(d.closed) })
	}}, nil
}

type closeNotifyTCP struct {
	net.Conn
	onClose func()
}

func (c *closeNotifyTCP) Close() error {
	c.onClose()
	return c.Conn.Close()
}

func (c *closeNotifyTCP) CloseWrite() error {
	if wc, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return wc.CloseWrite()
	}
	return nil
}

func TestRelayHTTPAuthPolicyHalfCloseAndSilentDrop(t *testing.T) {
	echoLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echoLn.Close()
	echoPort := echoLn.Addr().(*net.TCPAddr).Port
	go func() {
		for {
			c, err := echoLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()

	policy := domain.Policy{
		AllowedSuffixes: []string{".local"},
		AllowedCIDRs:    []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")},
		Networks: map[string]domain.NetworkPolicySpec{
			"lan": {Name: "lan", MDNSScanCIDR: netip.MustParsePrefix("127.0.0.1/32")},
		},
		DeviceTypes: map[string]domain.DeviceTypePolicy{
			"raspberry-pi-5": {
				AllowedPorts: []int{echoPort},
				HealthChecks: []domain.HealthCheckSpec{{Type: domain.HealthCheckTCP, Port: echoPort}},
			},
		},
	}

	const allowedSub = "spiffe://nuage/ns/nuage-device-farm/sa/device-farm-server"
	dialer := &trackingDialer{
		inner:  tcpdial.NewDialer(policy, 2*time.Second),
		closed: make(chan struct{}),
	}
	svc := usecase.NewRelay(policy, []string{allowedSub}, staticSubVerifier{sub: allowedSub}, staticResolver{addr: netip.MustParseAddr("127.0.0.1")}, dialer, nil)
	srv := httptest.NewServer(relayhttp.NewRouter(svc, "lan", relayhttp.WithWSKeepalive(40*time.Millisecond, 140*time.Millisecond)))
	defer srv.Close()

	// 1. Authorization ヘッダ無しは 401
	resp, err := http.Get(srv.URL + "/api/discover")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without auth header, got %d", resp.StatusCode)
	}

	// 2. 許可外ポートは 403
	reqBad, _ := http.NewRequest(http.MethodGet, srv.URL+"/ws/forward?host=pi-1.local&type=raspberry-pi-5&port=9999", nil)
	reqBad.Header.Set("Authorization", "Bearer ok")
	respBad, err := http.DefaultClient.Do(reqBad)
	if err != nil {
		t.Fatal(err)
	}
	respBad.Body.Close()
	if respBad.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for disallowed port, got %d", respBad.StatusCode)
	}

	// 3. 1 MiB の half-close エコー往復が全量届く
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws/forward?host=pi-1.local&type=raspberry-pi-5&port=" + strings.TrimSpace(itoa(echoPort))
	headers := http.Header{"Authorization": []string{"Bearer ok"}}
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, headers)
	if err != nil {
		t.Fatalf("ws dial failed: %v", err)
	}
	stream := relayclient.NewWSStream(conn)
	defer stream.Close()

	payload := bytes.Repeat([]byte("R"), 1024*1024)
	writeErr := make(chan error, 1)
	go func() {
		if _, werr := stream.Write(payload); werr != nil {
			writeErr <- werr
			return
		}
		writeErr <- stream.CloseWrite()
	}()
	got, err := io.ReadAll(stream)
	if err != nil {
		t.Fatalf("read after half-close failed: %v", err)
	}
	if werr := <-writeErr; werr != nil {
		t.Fatalf("write/CloseWrite failed: %v", werr)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("echo mismatch: got %d bytes want %d bytes", len(got), len(payload))
	}

	// 4. 相手が無応答ならデバイス側 TCP 接続を閉じる
	dialer2 := &trackingDialer{
		inner:  tcpdial.NewDialer(policy, 2*time.Second),
		closed: make(chan struct{}),
	}
	svc2 := usecase.NewRelay(policy, []string{allowedSub}, staticSubVerifier{sub: allowedSub}, staticResolver{addr: netip.MustParseAddr("127.0.0.1")}, dialer2, nil)
	srv2 := httptest.NewServer(relayhttp.NewRouter(svc2, "lan", relayhttp.WithWSKeepalive(40*time.Millisecond, 140*time.Millisecond)))
	defer srv2.Close()

	rawAddr := strings.TrimPrefix(srv2.URL, "http://")
	rawConn, err := net.Dial("tcp4", rawAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer rawConn.Close()
	var wsKeyBytes [16]byte
	if _, err := rand.Read(wsKeyBytes[:]); err != nil {
		t.Fatal(err)
	}
	wsKey := base64.StdEncoding.EncodeToString(wsKeyBytes[:])
	upgrade := "GET /ws/forward?host=pi-1.local&type=raspberry-pi-5&port=" + itoa(echoPort) + " HTTP/1.1\r\n" +
		"Host: " + rawAddr + "\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Key: " + wsKey + "\r\n" +
		"Sec-WebSocket-Version: 13\r\n" +
		"Authorization: Bearer ok\r\n\r\n"
	if _, err := rawConn.Write([]byte(upgrade)); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 1024)
	n, err := rawConn.Read(buf)
	if err != nil || !strings.Contains(string(buf[:n]), "101 Switching Protocols") {
		t.Fatalf("expected 101, got %q err=%v", string(buf[:n]), err)
	}
	select {
	case <-dialer2.closed:
		// OK
	case <-time.After(2 * time.Second):
		t.Fatal("expected relay to close device TCP connection when peer is silent")
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [16]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

type unavailableVerifier struct{}

func (unavailableVerifier) Verify(context.Context, string) (string, error) {
	return "", domain.ErrAuthUnavailable
}

func TestRelayHTTPAuthUnavailableReturns503(t *testing.T) {
	policy := domain.Policy{
		AllowedSuffixes: []string{".local"},
		AllowedCIDRs:    []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")},
		Networks: map[string]domain.NetworkPolicySpec{
			"lan": {Name: "lan", MDNSScanCIDR: netip.MustParsePrefix("127.0.0.1/32")},
		},
		DeviceTypes: map[string]domain.DeviceTypePolicy{
			"raspberry-pi-5": {
				AllowedPorts: []int{22},
				HealthChecks: []domain.HealthCheckSpec{{Type: domain.HealthCheckTCP, Port: 22}},
			},
		},
	}
	const allowedSub = "spiffe://nuage/ns/nuage-device-farm/sa/device-farm-server"
	svc := usecase.NewRelay(policy, []string{allowedSub}, unavailableVerifier{}, staticResolver{addr: netip.MustParseAddr("127.0.0.1")}, tcpdial.NewDialer(policy, time.Second), nil)
	srv := httptest.NewServer(relayhttp.NewRouter(svc, "lan"))
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/discover", nil)
	req.Header.Set("Authorization", "Bearer ok")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when JWKS unavailable, got %d", resp.StatusCode)
	}
}

func TestRelayHTTPHalfClosePreservesDelayedReadAcrossPings(t *testing.T) {
	const totalBytes = 5 * 1024 * 1024
	payload := make([]byte, totalBytes)
	for i := range payload {
		payload[i] = byte(i % 251)
	}

	devLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer devLn.Close()
	devPort := devLn.Addr().(*net.TCPAddr).Port
	go func() {
		conn, aerr := devLn.Accept()
		if aerr != nil {
			return
		}
		defer conn.Close()
		// クライアントからの送信終了（EOF）を確認してから 5 MiB を返して EOF する
		_, _ = io.Copy(io.Discard, conn)
		_, _ = conn.Write(payload)
	}()

	policy := domain.Policy{
		AllowedSuffixes: []string{".local"},
		AllowedCIDRs:    []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")},
		Networks: map[string]domain.NetworkPolicySpec{
			"lan": {Name: "lan", MDNSScanCIDR: netip.MustParsePrefix("127.0.0.1/32")},
		},
		DeviceTypes: map[string]domain.DeviceTypePolicy{
			"raspberry-pi-5": {
				AllowedPorts: []int{devPort},
				HealthChecks: []domain.HealthCheckSpec{{Type: domain.HealthCheckTCP, Port: devPort}},
			},
		},
	}
	const allowedSub = "spiffe://nuage/ns/nuage-device-farm/sa/device-farm-server"
	dialer := tcpdial.NewDialer(policy, 2*time.Second)
	svc := usecase.NewRelay(policy, []string{allowedSub}, staticSubVerifier{sub: allowedSub}, staticResolver{addr: netip.MustParseAddr("127.0.0.1")}, dialer, nil)
	srv := httptest.NewServer(relayhttp.NewRouter(svc, "lan", relayhttp.WithWSKeepalive(40*time.Millisecond, 200*time.Millisecond)))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws/forward?host=pi-1.local&type=raspberry-pi-5&port=" + itoa(devPort)
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, http.Header{"Authorization": []string{"Bearer ok"}})
	if err != nil {
		t.Fatal(err)
	}
	stream := relayclient.NewWSStreamWithPingInterval(conn, 35*time.Millisecond)
	defer stream.Close()

	// 先に送信を終える
	if err := stream.CloseWrite(); err != nil {
		t.Fatalf("CloseWrite failed: %v", err)
	}
	// 定期 ping を複数回またいで読み取りを遅らせる
	time.Sleep(220 * time.Millisecond)

	got, err := io.ReadAll(stream)
	if err != nil {
		t.Fatalf("read after delayed half-close failed: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("delayed half-close payload mismatch: got %d bytes want %d bytes", len(got), len(payload))
	}
	stream.WaitHalfCloseAck()
}

func TestRelayHTTPHalfCloseWhileDownlinkBackpressured(t *testing.T) {
	// デバイスが 40 MiB を送って下りが詰まってからサーバー側が CloseWrite し、
	// 死活閾値を大きく超える間読まずに待っても誤切断されず全量届くことを検証する。
	const totalBytes = 40 * 1024 * 1024
	payload := make([]byte, totalBytes)
	for i := range payload {
		payload[i] = byte(i % 251)
	}

	devLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer devLn.Close()
	devPort := devLn.Addr().(*net.TCPAddr).Port
	go func() {
		conn, aerr := devLn.Accept()
		if aerr != nil {
			return
		}
		defer conn.Close()
		_, _ = conn.Write(payload)
		_, _ = io.Copy(io.Discard, conn)
	}()

	policy := domain.Policy{
		AllowedSuffixes: []string{".local"},
		AllowedCIDRs:    []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")},
		Networks: map[string]domain.NetworkPolicySpec{
			"lan": {Name: "lan", MDNSScanCIDR: netip.MustParsePrefix("127.0.0.1/32")},
		},
		DeviceTypes: map[string]domain.DeviceTypePolicy{
			"raspberry-pi-5": {
				AllowedPorts: []int{devPort},
				HealthChecks: []domain.HealthCheckSpec{{Type: domain.HealthCheckTCP, Port: devPort}},
			},
		},
	}
	const allowedSub = "spiffe://nuage/ns/nuage-device-farm/sa/device-farm-server"
	dialer := tcpdial.NewDialer(policy, 2*time.Second)
	svc := usecase.NewRelay(policy, []string{allowedSub}, staticSubVerifier{sub: allowedSub}, staticResolver{addr: netip.MustParseAddr("127.0.0.1")}, dialer, nil)
	srv := httptest.NewServer(relayhttp.NewRouter(svc, "lan", relayhttp.WithWSKeepalive(50*time.Millisecond, 200*time.Millisecond)))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws/forward?host=pi-1.local&type=raspberry-pi-5&port=" + itoa(devPort)
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, http.Header{"Authorization": []string{"Bearer ok"}})
	if err != nil {
		t.Fatal(err)
	}
	stream := relayclient.NewWSStreamWithPingInterval(conn, 40*time.Millisecond)
	defer stream.Close()

	time.Sleep(150 * time.Millisecond)
	if err := stream.CloseWrite(); err != nil {
		t.Fatalf("CloseWrite failed: %v", err)
	}
	time.Sleep(800 * time.Millisecond)

	got, err := io.ReadAll(stream)
	if err != nil {
		t.Fatalf("read after backpressured half-close failed: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("backpressured half-close mismatch: got %d bytes want %d bytes", len(got), len(payload))
	}
	stream.WaitHalfCloseAck()
}
