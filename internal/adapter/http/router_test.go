package httpadapter_test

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
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	httpadapter "github.com/k-wa-wa/nuage-device-farm/internal/adapter/http"
	"github.com/k-wa-wa/nuage-device-farm/internal/domain"
	"github.com/k-wa-wa/nuage-device-farm/internal/infra/hub"
	"github.com/k-wa-wa/nuage-device-farm/internal/infra/memory"
	"github.com/k-wa-wa/nuage-device-farm/internal/usecase"
)

type fixedVerifier struct{ sub string }

func (v fixedVerifier) Verify(context.Context, string) (string, error) { return v.sub, nil }

type blockingRelay struct {
	dialStarted chan struct{}
	dialRelease chan struct{}
	closed      atomic.Bool
}

func (r *blockingRelay) CheckHealth(context.Context, string, string, string) (usecase.HealthCheckResult, error) {
	return usecase.HealthCheckResult{Healthy: true, Message: "正常"}, nil
}
func (r *blockingRelay) Discover(context.Context, string) ([]domain.DiscoveredDevice, error) {
	return nil, nil
}
func (r *blockingRelay) DialForward(context.Context, string, string, string, int) (io.ReadWriteCloser, error) {
	if r.dialStarted != nil {
		select {
		case r.dialStarted <- struct{}{}:
		default:
		}
	}
	if r.dialRelease != nil {
		<-r.dialRelease
	}
	c1, c2 := net.Pipe()
	go func() {
		defer c2.Close()
		_, _ = io.Copy(c2, c2)
	}()
	return &trackingConn{Conn: c1, closed: &r.closed}, nil
}

type trackingConn struct {
	net.Conn
	closed *atomic.Bool
}

func (c *trackingConn) Close() error {
	c.closed.Store(true)
	return c.Conn.Close()
}

func newTestPolicy() domain.Policy {
	return domain.Policy{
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
}

func TestCSRFProtectionAndCallerAllowlist(t *testing.T) {
	callers, err := domain.NewCallerAllowlist([]domain.CallerIdentity{
		{SPIFFEID: "spiffe://nuage/host/atelier/device-farm", AllowedApps: []string{"vertfx"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	store := memory.NewStore()
	svc := usecase.NewServer(store, store.LeaseRepo(), store.ReservationRepo(), &blockingRelay{}, hub.New(), fixedVerifier{sub: "spiffe://nuage/host/evil/attacker"}, usecase.ServerOptions{
		Policy:  newTestPolicy(),
		Callers: callers,
		IdleTTL: 60 * time.Minute,
	})
	srv := httptest.NewServer(httpadapter.NewRouter(svc, ""))
	defer srv.Close()

	// 1. 他サイト Origin を拒否する
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/devices", bytes.NewBufferString(`{"name":"x","hostname":"x.local","device_type":"raspberry-pi-5","network":"lan","tags":[]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://evil.example")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-origin Origin, got %d", resp.StatusCode)
	}

	// 2. Sec-Fetch-Site: cross-site を拒否する
	req2, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/devices/d1/disable", nil)
	req2.Header.Set("Sec-Fetch-Site", "cross-site")
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-site Sec-Fetch-Site, got %d", resp2.StatusCode)
	}

	// 3. Content-Type が JSON でない POST を拒否する
	req3, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/devices", bytes.NewBufferString("name=x"))
	req3.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp3, err := http.DefaultClient.Do(req3)
	if err != nil {
		t.Fatal(err)
	}
	resp3.Body.Close()
	if resp3.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("expected 415 for form-urlencoded, got %d", resp3.StatusCode)
	}

	// 4. 許可リスト外の sub は 403 になる
	req4, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/leases/acquire", bytes.NewBufferString(`{"app":"vertfx","branch":"main","tags":["vertfx-pi"]}`))
	req4.Header.Set("Authorization", "Bearer valid-jwt")
	req4.Header.Set("Content-Type", "application/json")
	resp4, err := http.DefaultClient.Do(req4)
	if err != nil {
		t.Fatal(err)
	}
	resp4.Body.Close()
	if resp4.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for unauthorized sub, got %d", resp4.StatusCode)
	}
}

func TestOpenForwardDisconnectsWhenReleasedDuringConnect(t *testing.T) {
	relay := &blockingRelay{
		dialStarted: make(chan struct{}, 1),
		dialRelease: make(chan struct{}),
	}
	caller := domain.CallerIdentity{SPIFFEID: "spiffe://nuage/host/atelier/device-farm", AllowedApps: []string{"vertfx"}}
	callers, _ := domain.NewCallerAllowlist([]domain.CallerIdentity{caller})
	store := memory.NewStore()
	svc := usecase.NewServer(store, store.LeaseRepo(), store.ReservationRepo(), relay, hub.New(), fixedVerifier{sub: caller.SPIFFEID}, usecase.ServerOptions{
		Policy:  newTestPolicy(),
		Callers: callers,
		IdleTTL: 60 * time.Minute,
	})
	ctx := context.Background()
	if _, err := svc.CreateDevice(ctx, usecase.DeviceInput{
		Name: "pi-1", Hostname: "pi-1.local", DeviceType: "raspberry-pi-5", Tags: []string{"vertfx-pi"}, Network: "lan",
	}); err != nil {
		t.Fatal(err)
	}
	acq, err := svc.AcquireLease(ctx, usecase.AcquireInput{App: "vertfx", Branch: "race", Tags: []string{"vertfx-pi"}, Caller: caller})
	if err != nil {
		t.Fatal(err)
	}

	fctx, cancel := context.WithCancel(ctx)
	unreg := svc.RegisterForwardCancel(acq.Lease.ID, cancel)
	defer unreg()

	errCh := make(chan error, 1)
	go func() {
		_, _, err := svc.OpenForward(fctx, caller, acq.Lease.ID, acq.LeaseSecret, 22)
		errCh <- err
	}()

	<-relay.dialStarted
	// 接続確立中に返却を実行
	if _, err := svc.ReleaseLease(ctx, caller, acq.Lease.ID, acq.LeaseSecret); err != nil {
		t.Fatal(err)
	}
	close(relay.dialRelease)

	if err := <-errCh; err == nil {
		t.Fatal("expected OpenForward to fail when lease was released during dial")
	}
	if !relay.closed.Load() {
		t.Fatal("expected dialed remote connection to be closed")
	}
}

func TestFirstActivityExtendsLeaseEvenWithinActivityStep(t *testing.T) {
	var mu sync.Mutex
	curTime := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	now := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return curTime
	}
	advance := func(d time.Duration) {
		mu.Lock()
		curTime = curTime.Add(d)
		mu.Unlock()
	}

	caller := domain.CallerIdentity{SPIFFEID: "spiffe://nuage/host/atelier/device-farm", AllowedApps: []string{"vertfx"}}
	callers, _ := domain.NewCallerAllowlist([]domain.CallerIdentity{caller})
	store := memory.NewStore()
	svc := usecase.NewServer(store, store.LeaseRepo(), store.ReservationRepo(), &blockingRelay{}, hub.New(), fixedVerifier{sub: caller.SPIFFEID}, usecase.ServerOptions{
		Policy:       newTestPolicy(),
		Callers:      callers,
		IdleTTL:      60 * time.Second,
		ActivityStep: 30 * time.Second,
		Now:          now,
	})
	ctx := context.Background()
	if _, err := svc.CreateDevice(ctx, usecase.DeviceInput{
		Name: "pi-1", Hostname: "pi-1.local", DeviceType: "raspberry-pi-5", Tags: []string{"vertfx-pi"}, Network: "lan",
	}); err != nil {
		t.Fatal(err)
	}
	acq, err := svc.AcquireLease(ctx, usecase.AcquireInput{App: "vertfx", Branch: "keepalive", Tags: []string{"vertfx-pi"}, Caller: caller})
	if err != nil {
		t.Fatal(err)
	}

	// 期限 15 秒前に接続して、すぐ通信を流す
	advance(45 * time.Second)
	remote, touch, err := svc.OpenForward(ctx, caller, acq.Lease.ID, acq.LeaseSecret, 22)
	if err != nil {
		t.Fatal(err)
	}
	defer remote.Close()

	// 並列呼び出しでもデータ競合にならないこと
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			touch()
		}()
	}
	wg.Wait()

	// 元の期限（+15s）を超えて +25s 進めても失効していないこと
	advance(25 * time.Second)
	events, err := svc.Reconcile(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 0 {
		t.Fatalf("expected lease to be extended on first activity, got ended events: %+v", events)
	}
	_ = websocket.CloseNormalClosure
}

type bulkStreamRelay struct {
	data []byte
}

func (r *bulkStreamRelay) CheckHealth(context.Context, string, string, string) (usecase.HealthCheckResult, error) {
	return usecase.HealthCheckResult{Healthy: true, Message: "正常"}, nil
}
func (r *bulkStreamRelay) Discover(context.Context, string) ([]domain.DiscoveredDevice, error) {
	return nil, nil
}
func (r *bulkStreamRelay) DialForward(context.Context, string, string, string, int) (io.ReadWriteCloser, error) {
	c1, c2 := net.Pipe()
	go func() {
		defer c2.Close()
		_, _ = c2.Write(r.data)
	}()
	return c1, nil
}

func TestHandleForwardBackpressureDoesNotDropData(t *testing.T) {
	// 10 秒を超える背圧でも書き込み期限で切れずに全量届くことを確かめる
	payloadSize := 4 * 1024 * 1024
	payload := make([]byte, payloadSize)
	for i := range payload {
		payload[i] = byte(i % 251)
	}
	relay := &bulkStreamRelay{data: payload}

	caller := domain.CallerIdentity{SPIFFEID: "spiffe://nuage/host/atelier/device-farm", AllowedApps: []string{"vertfx"}}
	callers, err := domain.NewCallerAllowlist([]domain.CallerIdentity{caller})
	if err != nil {
		t.Fatal(err)
	}
	store := memory.NewStore()
	svc := usecase.NewServer(store, store.LeaseRepo(), store.ReservationRepo(), relay, hub.New(), fixedVerifier{sub: caller.SPIFFEID}, usecase.ServerOptions{
		Policy:  newTestPolicy(),
		Callers: callers,
		IdleTTL: 60 * time.Minute,
	})
	ctx := context.Background()
	if _, err := svc.CreateDevice(ctx, usecase.DeviceInput{
		Name: "pi-1", Hostname: "pi-1.local", DeviceType: "raspberry-pi-5", Tags: []string{"vertfx-pi"}, Network: "lan",
	}); err != nil {
		t.Fatal(err)
	}
	acq, err := svc.AcquireLease(ctx, usecase.AcquireInput{App: "vertfx", Branch: "backpressure", Tags: []string{"vertfx-pi"}, Caller: caller})
	if err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(httpadapter.NewRouter(svc, ""))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/v1/leases/" + acq.Lease.ID + "/forward?port=22"
	headers := http.Header{}
	headers.Set("Authorization", "Bearer valid.jwt.token")
	headers.Set("X-Lease-Secret", acq.LeaseSecret)
	wsConn, _, err := websocket.DefaultDialer.Dial(wsURL, headers)
	if err != nil {
		t.Fatalf("ws dial failed: %v", err)
	}
	defer wsConn.Close()

	// 最初のチャンクだけ受け取り、受け手が 11.5 秒停止する（旧 10 秒の書き込み期限を超える）
	var got bytes.Buffer
	_, first, err := wsConn.ReadMessage()
	if err != nil {
		t.Fatalf("first read failed: %v", err)
	}
	got.Write(first)

	time.Sleep(11500 * time.Millisecond)

	for got.Len() < len(payload) {
		msgType, chunk, err := wsConn.ReadMessage()
		if err != nil {
			t.Fatalf("read stopped early at %d/%d bytes: %v", got.Len(), len(payload), err)
		}
		if msgType == websocket.BinaryMessage {
			got.Write(chunk)
		}
	}
	if !bytes.Equal(got.Bytes(), payload) {
		t.Fatalf("payload mismatch: got %d bytes want %d bytes", got.Len(), len(payload))
	}
}

type silentCloseRelay struct {
	closed chan struct{}
	once   sync.Once
}

func (r *silentCloseRelay) CheckHealth(context.Context, string, string, string) (usecase.HealthCheckResult, error) {
	return usecase.HealthCheckResult{Healthy: true, Message: "正常"}, nil
}
func (r *silentCloseRelay) Discover(context.Context, string) ([]domain.DiscoveredDevice, error) {
	return nil, nil
}
func (r *silentCloseRelay) DialForward(context.Context, string, string, string, int) (io.ReadWriteCloser, error) {
	c1, c2 := net.Pipe()
	go func() {
		defer c2.Close()
		_, _ = io.Copy(io.Discard, c2)
	}()
	return &notifyCloseConn{Conn: c1, onClose: func() {
		r.once.Do(func() { close(r.closed) })
	}}, nil
}

type notifyCloseConn struct {
	net.Conn
	onClose func()
}

func (c *notifyCloseConn) Close() error {
	c.onClose()
	return c.Conn.Close()
}

func TestHandleForwardDisconnectsSilentClient(t *testing.T) {
	relay := &silentCloseRelay{closed: make(chan struct{})}
	caller := domain.CallerIdentity{SPIFFEID: "spiffe://nuage/host/atelier/device-farm", AllowedApps: []string{"vertfx"}}
	callers, err := domain.NewCallerAllowlist([]domain.CallerIdentity{caller})
	if err != nil {
		t.Fatal(err)
	}
	store := memory.NewStore()
	svc := usecase.NewServer(store, store.LeaseRepo(), store.ReservationRepo(), relay, hub.New(), fixedVerifier{sub: caller.SPIFFEID}, usecase.ServerOptions{
		Policy:  newTestPolicy(),
		Callers: callers,
		IdleTTL: 60 * time.Minute,
	})
	ctx := context.Background()
	if _, err := svc.CreateDevice(ctx, usecase.DeviceInput{
		Name: "pi-silent", Hostname: "pi-silent.local", DeviceType: "raspberry-pi-5", Tags: []string{"vertfx-pi"}, Network: "lan",
	}); err != nil {
		t.Fatal(err)
	}
	acq, err := svc.AcquireLease(ctx, usecase.AcquireInput{App: "vertfx", Branch: "silent", Tags: []string{"vertfx-pi"}, Caller: caller})
	if err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(httpadapter.NewRouter(svc, "", httpadapter.WithWSKeepalive(40*time.Millisecond, 140*time.Millisecond)))
	defer srv.Close()

	// Ingress 相当の TCP 中継を挟む（クライアント側を止めても TCP FIN は飛ばない）
	upstreamAddr := strings.TrimPrefix(srv.URL, "http://")
	proxyLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer proxyLn.Close()
	go func() {
		clientTCP, aerr := proxyLn.Accept()
		if aerr != nil {
			return
		}
		defer clientTCP.Close()
		upTCP, derr := net.Dial("tcp4", upstreamAddr)
		if derr != nil {
			return
		}
		defer upTCP.Close()
		done := make(chan struct{}, 2)
		go func() { _, _ = io.Copy(upTCP, clientTCP); done <- struct{}{} }()
		go func() { _, _ = io.Copy(clientTCP, upTCP); done <- struct{}{} }()
		<-done
	}()

	// 手動で WebSocket Upgrade を送り、その後 pong もデータも返さずに沈黙する
	rawConn, err := net.Dial("tcp4", proxyLn.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer rawConn.Close()
	var wsKeyBytes [16]byte
	if _, err := rand.Read(wsKeyBytes[:]); err != nil {
		t.Fatal(err)
	}
	wsKey := base64.StdEncoding.EncodeToString(wsKeyBytes[:])
	upgradeReq := "GET /api/v1/leases/" + acq.Lease.ID + "/forward?port=22 HTTP/1.1\r\n" +
		"Host: " + proxyLn.Addr().String() + "\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Key: " + wsKey + "\r\n" +
		"Sec-WebSocket-Version: 13\r\n" +
		"Authorization: Bearer valid.jwt.token\r\n" +
		"X-Lease-Secret: " + acq.LeaseSecret + "\r\n\r\n"
	if _, err := rawConn.Write([]byte(upgradeReq)); err != nil {
		t.Fatal(err)
	}
	respBuf := make([]byte, 1024)
	n, err := rawConn.Read(respBuf)
	if err != nil || !strings.Contains(string(respBuf[:n]), "101 Switching Protocols") {
		t.Fatalf("expected 101 upgrade, got %q err=%v", string(respBuf[:n]), err)
	}

	// 無応答のまま放置すると、サーバー側が無応答を検知してデバイス側接続を閉じる
	select {
	case <-relay.closed:
		// OK
	case <-time.After(2 * time.Second):
		t.Fatal("expected server to close device connection when client goes silent")
	}
}

type flakyTouchLeaseRepo struct {
	usecase.LeaseRepository
	mu          sync.Mutex
	errToReturn error
}

func (f *flakyTouchLeaseRepo) setErr(err error) {
	f.mu.Lock()
	f.errToReturn = err
	f.mu.Unlock()
}

func (f *flakyTouchLeaseRepo) TouchActivity(ctx context.Context, id string, now time.Time, idleTTL time.Duration) error {
	f.mu.Lock()
	err := f.errToReturn
	f.mu.Unlock()
	if err != nil {
		return err
	}
	return f.LeaseRepository.TouchActivity(ctx, id, now, idleTTL)
}

func TestTouchActivityTransientErrorKeepsConnectionsAliveAndExpiryDisconnects(t *testing.T) {
	caller := domain.CallerIdentity{SPIFFEID: "spiffe://nuage/host/atelier/device-farm", AllowedApps: []string{"vertfx"}}
	callers, err := domain.NewCallerAllowlist([]domain.CallerIdentity{caller})
	if err != nil {
		t.Fatal(err)
	}
	store := memory.NewStore()
	flaky := &flakyTouchLeaseRepo{LeaseRepository: store.LeaseRepo()}
	svc := usecase.NewServer(store, flaky, store.ReservationRepo(), &blockingRelay{}, hub.New(), fixedVerifier{sub: caller.SPIFFEID}, usecase.ServerOptions{
		Policy:       newTestPolicy(),
		Callers:      callers,
		IdleTTL:      60 * time.Minute,
		ActivityStep: time.Millisecond,
	})
	ctx := context.Background()
	if _, err := svc.CreateDevice(ctx, usecase.DeviceInput{
		Name: "pi-touch", Hostname: "pi-touch.local", DeviceType: "raspberry-pi-5", Tags: []string{"vertfx-pi"}, Network: "lan",
	}); err != nil {
		t.Fatal(err)
	}
	acq, err := svc.AcquireLease(ctx, usecase.AcquireInput{App: "vertfx", Branch: "touch", Tags: []string{"vertfx-pi"}, Caller: caller})
	if err != nil {
		t.Fatal(err)
	}

	ctx1, cancel1 := context.WithCancel(ctx)
	unreg1 := svc.RegisterForwardCancel(acq.Lease.ID, cancel1)
	defer unreg1()
	ctx2, cancel2 := context.WithCancel(ctx)
	unreg2 := svc.RegisterForwardCancel(acq.Lease.ID, cancel2)
	defer unreg2()

	r1, touch1, err := svc.OpenForward(ctx1, caller, acq.Lease.ID, acq.LeaseSecret, 22)
	if err != nil {
		t.Fatal(err)
	}
	defer r1.Close()

	// 1. 一時的な DB エラーではどちらの接続も切らない
	flaky.setErr(io.ErrUnexpectedEOF)
	touch1()
	if ctx1.Err() != nil || ctx2.Err() != nil {
		t.Fatal("expected connections to stay alive on transient TouchActivity error")
	}

	// 2. ErrLeaseExpired では確実に全接続を切る
	flaky.setErr(domain.ErrLeaseExpired)
	time.Sleep(2 * time.Millisecond)
	touch1()
	if ctx1.Err() == nil || ctx2.Err() == nil {
		t.Fatal("expected all connections to be disconnected on ErrLeaseExpired")
	}
}

func TestCreateReservationRejectsPastWindowAndAllowsTruncatedNow(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 30, 0, time.UTC)
	caller := domain.CallerIdentity{SPIFFEID: "spiffe://nuage/host/atelier/device-farm", AllowedApps: []string{"vertfx"}}
	callers, err := domain.NewCallerAllowlist([]domain.CallerIdentity{caller})
	if err != nil {
		t.Fatal(err)
	}
	store := memory.NewStore()
	svc := usecase.NewServer(store, store.LeaseRepo(), store.ReservationRepo(), &blockingRelay{}, hub.New(), fixedVerifier{sub: caller.SPIFFEID}, usecase.ServerOptions{
		Policy:  newTestPolicy(),
		Callers: callers,
		IdleTTL: 60 * time.Minute,
		Now:     func() time.Time { return now },
	})
	ctx := context.Background()
	dev, err := svc.CreateDevice(ctx, usecase.DeviceInput{
		Name: "pi-res", Hostname: "pi-res.local", DeviceType: "raspberry-pi-5", Tags: []string{"vertfx-pi"}, Network: "lan",
	})
	if err != nil {
		t.Fatal(err)
	}
	acq, err := svc.AcquireLease(ctx, usecase.AcquireInput{App: "vertfx", Branch: "active", Tags: []string{"vertfx-pi"}, Caller: caller})
	if err != nil {
		t.Fatal(err)
	}

	// 24〜23 時間前の予約は拒否され、貸出は有効なまま・要確認にならないこと
	pastStart := now.Add(-24 * time.Hour)
	pastEnd := now.Add(-23 * time.Hour)
	if _, err := svc.CreateReservation(ctx, usecase.ReservationInput{
		DeviceID: dev.ID, ReservedBy: "user", Mode: domain.ReservationWindow, StartsAt: pastStart, EndsAt: &pastEnd,
	}); err == nil {
		t.Fatal("expected past reservation window to be rejected")
	}
	gotLease, err := store.LeaseRepo().GetByID(ctx, acq.Lease.ID)
	if err != nil || gotLease.Status != domain.LeaseActive {
		t.Fatalf("expected active lease untouched, got status=%s err=%v", gotLease.Status, err)
	}
	gotDev, err := store.GetByID(ctx, dev.ID)
	if err != nil || gotDev.NeedsAttention {
		t.Fatalf("expected device not needs_attention, got %v err=%v", gotDev.NeedsAttention, err)
	}

	// 開始時刻が秒切り捨て（30 秒過去）でも終了が未来なら許可される
	truncStart := now.Truncate(time.Minute)
	futureEnd := now.Add(30 * time.Minute)
	if _, err := svc.CreateReservation(ctx, usecase.ReservationInput{
		DeviceID: dev.ID, ReservedBy: "user", Mode: domain.ReservationWindow, StartsAt: truncStart, EndsAt: &futureEnd,
	}); err != nil {
		t.Fatalf("expected reservation starting at truncated current minute to succeed, got %v", err)
	}
}

type failingHealthRelay struct {
	blockingRelay
	err error
}

func (r *failingHealthRelay) CheckHealth(context.Context, string, string, string) (usecase.HealthCheckResult, error) {
	return usecase.HealthCheckResult{}, r.err
}

func TestCheckDeviceHealthSeparatesRelayUnavailable(t *testing.T) {
	caller := domain.CallerIdentity{SPIFFEID: "spiffe://nuage/host/atelier/device-farm", AllowedApps: []string{"vertfx"}}
	callers, err := domain.NewCallerAllowlist([]domain.CallerIdentity{caller})
	if err != nil {
		t.Fatal(err)
	}
	store := memory.NewStore()
	svc := usecase.NewServer(store, store.LeaseRepo(), store.ReservationRepo(), &failingHealthRelay{err: io.ErrClosedPipe}, hub.New(), fixedVerifier{sub: caller.SPIFFEID}, usecase.ServerOptions{
		Policy:  newTestPolicy(),
		Callers: callers,
		IdleTTL: 60 * time.Minute,
	})
	dev, err := svc.CreateDevice(context.Background(), usecase.DeviceInput{
		Name: "pi-relay-err", Hostname: "pi-relay-err.local", DeviceType: "raspberry-pi-5", Tags: []string{"vertfx-pi"}, Network: "lan",
	})
	if err != nil {
		t.Fatal(err)
	}
	if dev.HealthStatus != domain.HealthDown || dev.HealthErrorKind != domain.HealthErrRelayUnavailable {
		t.Fatalf("expected down/relay_unavailable, got status=%s kind=%s", dev.HealthStatus, dev.HealthErrorKind)
	}
}

type streamingSilentRelay struct {
	closed chan struct{}
	once   sync.Once
}

func (r *streamingSilentRelay) CheckHealth(context.Context, string, string, string) (usecase.HealthCheckResult, error) {
	return usecase.HealthCheckResult{Healthy: true, Message: "正常"}, nil
}
func (r *streamingSilentRelay) Discover(context.Context, string) ([]domain.DiscoveredDevice, error) {
	return nil, nil
}
func (r *streamingSilentRelay) DialForward(context.Context, string, string, string, int) (io.ReadWriteCloser, error) {
	c1, c2 := net.Pipe()
	go func() {
		defer c2.Close()
		ticker := time.NewTicker(25 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-r.closed:
				return
			case <-ticker.C:
				if _, err := c2.Write([]byte("log-line\n")); err != nil {
					return
				}
			}
		}
	}()
	return &notifyCloseConn{Conn: c1, onClose: func() {
		r.once.Do(func() { close(r.closed) })
	}}, nil
}

func TestHandleForwardDisconnectsSilentClientWhileDeviceStreams(t *testing.T) {
	relay := &streamingSilentRelay{closed: make(chan struct{})}
	caller := domain.CallerIdentity{SPIFFEID: "spiffe://nuage/host/atelier/device-farm", AllowedApps: []string{"vertfx"}}
	callers, err := domain.NewCallerAllowlist([]domain.CallerIdentity{caller})
	if err != nil {
		t.Fatal(err)
	}
	store := memory.NewStore()
	svc := usecase.NewServer(store, store.LeaseRepo(), store.ReservationRepo(), relay, hub.New(), fixedVerifier{sub: caller.SPIFFEID}, usecase.ServerOptions{
		Policy:  newTestPolicy(),
		Callers: callers,
		IdleTTL: 60 * time.Minute,
	})
	ctx := context.Background()
	if _, err := svc.CreateDevice(ctx, usecase.DeviceInput{
		Name: "pi-stream-silent", Hostname: "pi-stream-silent.local", DeviceType: "raspberry-pi-5", Tags: []string{"vertfx-pi"}, Network: "lan",
	}); err != nil {
		t.Fatal(err)
	}
	acq, err := svc.AcquireLease(ctx, usecase.AcquireInput{App: "vertfx", Branch: "stream-silent", Tags: []string{"vertfx-pi"}, Caller: caller})
	if err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(httpadapter.NewRouter(svc, "", httpadapter.WithWSKeepalive(40*time.Millisecond, 160*time.Millisecond)))
	defer srv.Close()

	upstreamAddr := strings.TrimPrefix(srv.URL, "http://")
	proxyLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer proxyLn.Close()
	go func() {
		clientTCP, aerr := proxyLn.Accept()
		if aerr != nil {
			return
		}
		defer clientTCP.Close()
		upTCP, derr := net.Dial("tcp4", upstreamAddr)
		if derr != nil {
			return
		}
		defer upTCP.Close()
		done := make(chan struct{}, 2)
		go func() { _, _ = io.Copy(upTCP, clientTCP); done <- struct{}{} }()
		go func() { _, _ = io.Copy(clientTCP, upTCP); done <- struct{}{} }()
		<-done
	}()

	rawConn, err := net.Dial("tcp4", proxyLn.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer rawConn.Close()
	var wsKeyBytes [16]byte
	if _, err := rand.Read(wsKeyBytes[:]); err != nil {
		t.Fatal(err)
	}
	wsKey := base64.StdEncoding.EncodeToString(wsKeyBytes[:])
	upgradeReq := "GET /api/v1/leases/" + acq.Lease.ID + "/forward?port=22 HTTP/1.1\r\n" +
		"Host: " + proxyLn.Addr().String() + "\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Key: " + wsKey + "\r\n" +
		"Sec-WebSocket-Version: 13\r\n" +
		"Authorization: Bearer valid.jwt.token\r\n" +
		"X-Lease-Secret: " + acq.LeaseSecret + "\r\n\r\n"
	if _, err := rawConn.Write([]byte(upgradeReq)); err != nil {
		t.Fatal(err)
	}
	respBuf := make([]byte, 1024)
	n, err := rawConn.Read(respBuf)
	if err != nil || !strings.Contains(string(respBuf[:n]), "101 Switching Protocols") {
		t.Fatalf("expected 101 upgrade, got %q err=%v", string(respBuf[:n]), err)
	}

	// デバイスがログを流し続けていても、CLI からの応答が無ければ確実に切断される
	select {
	case <-relay.closed:
		// OK
	case <-time.After(2 * time.Second):
		t.Fatal("expected server to disconnect silent client even while device streams data")
	}
}

type slowWriteRelay struct {
	started chan struct{}
	release chan struct{}
	done    chan struct{}
	want    int
	got     bytes.Buffer
	mu      sync.Mutex
	once    sync.Once
}

func (r *slowWriteRelay) CheckHealth(context.Context, string, string, string) (usecase.HealthCheckResult, error) {
	return usecase.HealthCheckResult{Healthy: true, Message: "正常"}, nil
}
func (r *slowWriteRelay) Discover(context.Context, string) ([]domain.DiscoveredDevice, error) {
	return nil, nil
}
func (r *slowWriteRelay) DialForward(context.Context, string, string, string, int) (io.ReadWriteCloser, error) {
	c1, c2 := net.Pipe()
	go func() {
		defer c2.Close()
		defer close(r.done)
		r.once.Do(func() { close(r.started) })
		<-r.release
		buf := make([]byte, r.want)
		n, _ := io.ReadFull(c2, buf)
		r.mu.Lock()
		r.got.Write(buf[:n])
		r.mu.Unlock()
	}()
	return c1, nil
}

func TestHandleForwardDoesNotDisconnectDuringSlowDeviceWrite(t *testing.T) {
	payload := bytes.Repeat([]byte("S"), 256*1024)
	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan struct{})
	relay := &slowWriteRelay{started: started, release: release, done: done, want: len(payload)}
	caller := domain.CallerIdentity{SPIFFEID: "spiffe://nuage/host/atelier/device-farm", AllowedApps: []string{"vertfx"}}
	callers, err := domain.NewCallerAllowlist([]domain.CallerIdentity{caller})
	if err != nil {
		t.Fatal(err)
	}
	store := memory.NewStore()
	svc := usecase.NewServer(store, store.LeaseRepo(), store.ReservationRepo(), relay, hub.New(), fixedVerifier{sub: caller.SPIFFEID}, usecase.ServerOptions{
		Policy:  newTestPolicy(),
		Callers: callers,
		IdleTTL: 60 * time.Minute,
	})
	ctx := context.Background()
	if _, err := svc.CreateDevice(ctx, usecase.DeviceInput{
		Name: "pi-slow", Hostname: "pi-slow.local", DeviceType: "raspberry-pi-5", Tags: []string{"vertfx-pi"}, Network: "lan",
	}); err != nil {
		t.Fatal(err)
	}
	acq, err := svc.AcquireLease(ctx, usecase.AcquireInput{App: "vertfx", Branch: "slow-write", Tags: []string{"vertfx-pi"}, Caller: caller})
	if err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(httpadapter.NewRouter(svc, "", httpadapter.WithWSKeepalive(40*time.Millisecond, 120*time.Millisecond)))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/v1/leases/" + acq.Lease.ID + "/forward?port=22"
	headers := http.Header{
		"Authorization":  []string{"Bearer valid.jwt.token"},
		"X-Lease-Secret": []string{acq.LeaseSecret},
	}
	wsConn, _, err := websocket.DefaultDialer.Dial(wsURL, headers)
	if err != nil {
		t.Fatal(err)
	}
	defer wsConn.Close()

	// 1 回目の書き込みが remote.Write でブロックする
	if err := wsConn.WriteMessage(websocket.BinaryMessage, payload); err != nil {
		t.Fatal(err)
	}
	<-started
	// 死活閾値 (120ms) の 3 倍以上デバイス側を止める
	time.Sleep(400 * time.Millisecond)
	close(release)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("device did not finish reading after release")
	}
	relay.mu.Lock()
	gotLen := relay.got.Len()
	gotEqual := bytes.Equal(relay.got.Bytes(), payload)
	relay.mu.Unlock()
	if !gotEqual {
		t.Fatalf("expected all %d bytes delivered after slow write, got %d", len(payload), gotLen)
	}
}

type failNthGetLeaseRepo struct {
	usecase.LeaseRepository
	calls atomic.Int32
	fail  int32
}

func (f *failNthGetLeaseRepo) GetByID(ctx context.Context, id string) (domain.Lease, error) {
	if f.calls.Add(1) == f.fail {
		return domain.Lease{}, io.ErrUnexpectedEOF
	}
	return f.LeaseRepository.GetByID(ctx, id)
}

func TestOpenForwardTransientDBErrorDoesNotReturn410(t *testing.T) {
	caller := domain.CallerIdentity{SPIFFEID: "spiffe://nuage/host/atelier/device-farm", AllowedApps: []string{"vertfx"}}
	callers, err := domain.NewCallerAllowlist([]domain.CallerIdentity{caller})
	if err != nil {
		t.Fatal(err)
	}
	store := memory.NewStore()
	flaky := &failNthGetLeaseRepo{LeaseRepository: store.LeaseRepo(), fail: 0}
	svc := usecase.NewServer(store, flaky, store.ReservationRepo(), &blockingRelay{}, hub.New(), fixedVerifier{sub: caller.SPIFFEID}, usecase.ServerOptions{
		Policy:  newTestPolicy(),
		Callers: callers,
		IdleTTL: 60 * time.Minute,
	})
	ctx := context.Background()
	if _, err := svc.CreateDevice(ctx, usecase.DeviceInput{
		Name: "pi-recheck", Hostname: "pi-recheck.local", DeviceType: "raspberry-pi-5", Tags: []string{"vertfx-pi"}, Network: "lan",
	}); err != nil {
		t.Fatal(err)
	}
	acq, err := svc.AcquireLease(ctx, usecase.AcquireInput{App: "vertfx", Branch: "recheck", Tags: []string{"vertfx-pi"}, Caller: caller})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(httpadapter.NewRouter(svc, ""))
	defer srv.Close()

	// 1 回目 (authorizeLease) は通し、2 回目 (DialForward 後の再確認) だけ DB 一時エラーにする
	flaky.calls.Store(0)
	flaky.fail = 2

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/v1/leases/" + acq.Lease.ID + "/forward?port=22"
	headers := http.Header{
		"Authorization":  []string{"Bearer valid.jwt.token"},
		"X-Lease-Secret": []string{acq.LeaseSecret},
	}
	_, resp, err := websocket.DefaultDialer.Dial(wsURL, headers)
	if err == nil {
		t.Fatal("expected dial to fail on transient DB error")
	}
	if resp == nil || resp.StatusCode != http.StatusInternalServerError {
		code := 0
		if resp != nil {
			code = resp.StatusCode
		}
		t.Fatalf("expected 500 on transient DB error during OpenForward recheck, got %d (must not be 410)", code)
	}
}

type authUnavailableVerifier struct{}

func (authUnavailableVerifier) Verify(context.Context, string) (string, error) {
	return "", domain.ErrAuthUnavailable
}

func TestAuthenticateReturns503OnAuthUnavailable(t *testing.T) {
	caller := domain.CallerIdentity{SPIFFEID: "spiffe://nuage/host/atelier/device-farm", AllowedApps: []string{"vertfx"}}
	callers, err := domain.NewCallerAllowlist([]domain.CallerIdentity{caller})
	if err != nil {
		t.Fatal(err)
	}
	store := memory.NewStore()
	svc := usecase.NewServer(store, store.LeaseRepo(), store.ReservationRepo(), &blockingRelay{}, hub.New(), authUnavailableVerifier{}, usecase.ServerOptions{
		Policy:  newTestPolicy(),
		Callers: callers,
		IdleTTL: 60 * time.Minute,
	})
	srv := httptest.NewServer(httpadapter.NewRouter(svc, ""))
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/leases/acquire", bytes.NewBufferString(`{"app":"vertfx","branch":"main","tags":[]}`))
	req.Header.Set("Authorization", "Bearer some.jwt.token")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 for ErrAuthUnavailable, got %d", resp.StatusCode)
	}
}

func TestHandleForwardDoesNotDisconnectBlockedClientSendingPings(t *testing.T) {
	// デバイスが 4 MiB を流し、CLI の受け手が死活閾値 (150ms) の 3 倍以上読まなくても、
	// CLI 側からの定期 ping が届く限り誤切断されず全量届くこと。
	payloadSize := 4 * 1024 * 1024
	payload := make([]byte, payloadSize)
	for i := range payload {
		payload[i] = byte(i % 251)
	}
	relay := &bulkStreamRelay{data: payload}

	caller := domain.CallerIdentity{SPIFFEID: "spiffe://nuage/host/atelier/device-farm", AllowedApps: []string{"vertfx"}}
	callers, err := domain.NewCallerAllowlist([]domain.CallerIdentity{caller})
	if err != nil {
		t.Fatal(err)
	}
	store := memory.NewStore()
	svc := usecase.NewServer(store, store.LeaseRepo(), store.ReservationRepo(), relay, hub.New(), fixedVerifier{sub: caller.SPIFFEID}, usecase.ServerOptions{
		Policy:  newTestPolicy(),
		Callers: callers,
		IdleTTL: 60 * time.Minute,
	})
	ctx := context.Background()
	if _, err := svc.CreateDevice(ctx, usecase.DeviceInput{
		Name: "pi-bp-ping", Hostname: "pi-bp-ping.local", DeviceType: "raspberry-pi-5", Tags: []string{"vertfx-pi"}, Network: "lan",
	}); err != nil {
		t.Fatal(err)
	}
	acq, err := svc.AcquireLease(ctx, usecase.AcquireInput{App: "vertfx", Branch: "bp-ping", Tags: []string{"vertfx-pi"}, Caller: caller})
	if err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(httpadapter.NewRouter(svc, "", httpadapter.WithWSKeepalive(40*time.Millisecond, 150*time.Millisecond)))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/v1/leases/" + acq.Lease.ID + "/forward?port=22"
	headers := http.Header{
		"Authorization":  []string{"Bearer valid.jwt.token"},
		"X-Lease-Secret": []string{acq.LeaseSecret},
	}
	wsConn, _, err := websocket.DefaultDialer.Dial(wsURL, headers)
	if err != nil {
		t.Fatal(err)
	}
	defer wsConn.Close()

	stopPing := make(chan struct{})
	pingDone := make(chan struct{})
	go func() {
		defer close(pingDone)
		ticker := time.NewTicker(40 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopPing:
				return
			case <-ticker.C:
				_ = wsConn.WriteControl(websocket.PingMessage, nil, time.Now().Add(time.Second))
			}
		}
	}()

	var got bytes.Buffer
	_, first, err := wsConn.ReadMessage()
	if err != nil {
		close(stopPing)
		<-pingDone
		t.Fatalf("first read failed: %v", err)
	}
	got.Write(first)

	// 死活閾値 (150ms) を大きく超える 500ms だけ受け手を止める
	time.Sleep(500 * time.Millisecond)

	for got.Len() < len(payload) {
		msgType, chunk, err := wsConn.ReadMessage()
		if err != nil {
			close(stopPing)
			<-pingDone
			t.Fatalf("read stopped early at %d/%d bytes: %v", got.Len(), len(payload), err)
		}
		if msgType == websocket.BinaryMessage {
			got.Write(chunk)
		}
	}
	close(stopPing)
	<-pingDone
	if !bytes.Equal(got.Bytes(), payload) {
		t.Fatalf("payload mismatch: got %d bytes want %d bytes", got.Len(), len(payload))
	}
}

func TestClaimQueuePrefersBodyRequestIDOverHeader(t *testing.T) {
	caller := domain.CallerIdentity{SPIFFEID: "spiffe://nuage/host/atelier/device-farm", AllowedApps: []string{"vertfx"}}
	callers, err := domain.NewCallerAllowlist([]domain.CallerIdentity{caller})
	if err != nil {
		t.Fatal(err)
	}
	store := memory.NewStore()
	svc := usecase.NewServer(store, store.LeaseRepo(), store.ReservationRepo(), &blockingRelay{}, hub.New(), fixedVerifier{sub: caller.SPIFFEID}, usecase.ServerOptions{
		Policy:  newTestPolicy(),
		Callers: callers,
		IdleTTL: 60 * time.Minute,
	})
	ctx := context.Background()
	if _, err := svc.CreateDevice(ctx, usecase.DeviceInput{
		Name: "pi-claim", Hostname: "pi-claim.local", DeviceType: "raspberry-pi-5", Tags: []string{"vertfx-pi"}, Network: "lan",
	}); err != nil {
		t.Fatal(err)
	}
	holder, err := svc.AcquireLease(ctx, usecase.AcquireInput{App: "vertfx", Branch: "holder", Tags: []string{"vertfx-pi"}, Caller: caller})
	if err != nil || holder.Queued {
		t.Fatalf("holder acquire failed: %v", err)
	}
	queued, err := svc.AcquireLease(ctx, usecase.AcquireInput{App: "vertfx", Branch: "waiter", Tags: []string{"vertfx-pi"}, Caller: caller})
	if err != nil || !queued.Queued {
		t.Fatalf("waiter should be queued: %v", err)
	}
	if _, err := svc.ReleaseLease(ctx, caller, holder.Lease.ID, holder.LeaseSecret); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(httpadapter.NewRouter(svc, ""))
	defer srv.Close()

	claimOnce := func(headerReqID string) *http.Response {
		req, _ := http.NewRequest(
			http.MethodPost,
			srv.URL+"/api/v1/queue/"+queued.QueueEntry.ID+"/claim",
			bytes.NewBufferString(`{"request_id":"stable-claim-id"}`),
		)
		req.Header.Set("Authorization", "Bearer valid.jwt.token")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Queue-Secret", queued.QueueSecret)
		req.Header.Set("X-Request-Id", headerReqID)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	resp1 := claimOnce("proxy-generated-id-1")
	resp1.Body.Close()
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("first claim failed: status=%d", resp1.StatusCode)
	}
	// Envoy などが X-Request-Id を書き換えても、本文の request_id で冪等になること
	resp2 := claimOnce("proxy-generated-id-2")
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("second claim with rewritten X-Request-Id should be 200 idempotent, got %d", resp2.StatusCode)
	}
}
