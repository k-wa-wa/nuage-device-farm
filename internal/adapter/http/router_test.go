package httpadapter_test

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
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
