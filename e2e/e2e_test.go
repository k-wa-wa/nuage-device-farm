package e2e_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	httpadapter "github.com/k-wa-wa/nuage-device-farm/internal/adapter/http"
	"github.com/k-wa-wa/nuage-device-farm/internal/adapter/relayhttp"
	"github.com/k-wa-wa/nuage-device-farm/internal/cli"
	"github.com/k-wa-wa/nuage-device-farm/internal/domain"
	"github.com/k-wa-wa/nuage-device-farm/internal/infra/hub"
	"github.com/k-wa-wa/nuage-device-farm/internal/infra/mdns"
	"github.com/k-wa-wa/nuage-device-farm/internal/infra/memory"
	"github.com/k-wa-wa/nuage-device-farm/internal/infra/relayclient"
	"github.com/k-wa-wa/nuage-device-farm/internal/infra/spiffe"
	"github.com/k-wa-wa/nuage-device-farm/internal/infra/tcpdial"
	"github.com/k-wa-wa/nuage-device-farm/internal/usecase"
)

type testEnv struct {
	serverURL   string
	relayURL    string
	echoPort    int
	cliJWTFile  string
	srvJWTFile  string
	sign        func(sub, aud string, exp time.Time) string
	svc         *usecase.Server
	store       *memory.Store
	advanceTime func(time.Duration)
	now         func() time.Time
	mdnsHosts   *sync.Map
	close       func()
}

func setupTestEnv(t *testing.T) *testEnv {
	t.Helper()

	var timeMu sync.Mutex
	curTime := time.Now().UTC().Truncate(time.Second)
	nowFn := func() time.Time {
		timeMu.Lock()
		defer timeMu.Unlock()
		return curTime
	}
	advance := func(d time.Duration) {
		timeMu.Lock()
		curTime = curTime.Add(d)
		timeMu.Unlock()
	}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	xb := make([]byte, 32)
	yb := make([]byte, 32)
	key.PublicKey.X.FillBytes(xb)
	key.PublicKey.Y.FillBytes(yb)
	jwksSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []map[string]any{{
				"kty": "EC", "kid": "e2e-kid", "use": "sig", "alg": "ES256", "crv": "P-256",
				"x": base64.RawURLEncoding.EncodeToString(xb),
				"y": base64.RawURLEncoding.EncodeToString(yb),
			}},
		})
	}))

	sign := func(sub, aud string, exp time.Time) string {
		tok := jwt.NewWithClaims(jwt.SigningMethodES256, jwt.RegisteredClaims{
			Subject:   sub,
			Audience:  jwt.ClaimStrings{aud},
			ExpiresAt: jwt.NewNumericDate(exp),
		})
		tok.Header["kid"] = "e2e-kid"
		s, err := tok.SignedString(key)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}

	tmpDir := t.TempDir()
	cliJWT := filepath.Join(tmpDir, "cli.jwt")
	srvJWT := filepath.Join(tmpDir, "srv.jwt")
	if err := os.WriteFile(cliJWT, []byte(sign("spiffe://nuage/host/atelier/device-farm", "device-farm", nowFn().Add(2*time.Hour))), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srvJWT, []byte(sign("spiffe://nuage/ns/nuage-device-farm/sa/device-farm-server", "device-farm-relay", nowFn().Add(2*time.Hour))), 0o600); err != nil {
		t.Fatal(err)
	}

	// 偽デバイス TCP エコーサーバー
	echoLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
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

	// 模擬 mDNS 応答サーバー
	var hosts sync.Map
	hosts.Store("fake-pi-1.local", net.ParseIP("127.0.0.1").To4())
	hosts.Store("fake-pi-2.local", net.ParseIP("127.0.0.1").To4())
	mdnsConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	mdnsPort := mdnsConn.LocalAddr().(*net.UDPAddr).Port
	go func() {
		buf := make([]byte, 2048)
		for {
			n, addr, err := mdnsConn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			if n < 12 {
				continue
			}
			txID := binary.BigEndian.Uint16(buf[0:2])
			qName, next, ok := decodeSimple(buf[:n], 12)
			if !ok || next+4 > n {
				continue
			}
			qType := binary.BigEndian.Uint16(buf[next : next+2])
			if qType == 1 {
				if ipAny, found := hosts.Load(qName); found {
					ip := ipAny.(net.IP)
					_, _ = mdnsConn.WriteToUDP(buildAResp(txID, qName, ip), addr)
				}
			}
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
	callers, err := domain.NewCallerAllowlist([]domain.CallerIdentity{
		{SPIFFEID: "spiffe://nuage/host/atelier/device-farm", AllowedApps: []string{"vertfx"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	resolver := mdns.NewResolver(
		policy,
		netip.MustParsePrefix("127.0.0.1/32"),
		mdns.WithPort(mdnsPort),
		mdns.WithTimeout(200*time.Millisecond),
		mdns.WithNetworkName("lan"),
		mdns.WithScanHosts([]netip.Addr{netip.MustParseAddr("127.0.0.1")}),
	)
	dialer := tcpdial.NewDialer(policy, 2*time.Second)
	relayVerifier := spiffe.NewVerifier(jwksSrv.URL, "device-farm-relay", spiffe.WithNowFunc(nowFn))
	relaySvc := usecase.NewRelay(policy, []string{"spiffe://nuage/ns/nuage-device-farm/sa/device-farm-server"}, relayVerifier, resolver, dialer, dialer)
	relaySrv := httptest.NewServer(relayhttp.NewRouter(relaySvc, "lan"))

	store := memory.NewStore()
	srvVerifier := spiffe.NewVerifier(jwksSrv.URL, "device-farm", spiffe.WithNowFunc(nowFn))
	rc := relayclient.NewClient(policy, srvJWT, relaySrv.URL)
	fwdHub := hub.New()
	svc := usecase.NewServer(store, store.LeaseRepo(), store.ReservationRepo(), rc, fwdHub, srvVerifier, usecase.ServerOptions{
		Policy:  policy,
		Callers: callers,
		IdleTTL: 60 * time.Minute,
		Now:     nowFn,
	})
	apiSrv := httptest.NewServer(httpadapter.NewRouter(svc, ""))

	return &testEnv{
		serverURL:   apiSrv.URL,
		relayURL:    relaySrv.URL,
		echoPort:    echoPort,
		cliJWTFile:  cliJWT,
		srvJWTFile:  srvJWT,
		sign:        sign,
		svc:         svc,
		store:       store,
		advanceTime: advance,
		now:         nowFn,
		mdnsHosts:   &hosts,
		close: func() {
			apiSrv.Close()
			relaySrv.Close()
			_ = mdnsConn.Close()
			_ = echoLn.Close()
			jwksSrv.Close()
		},
	}
}

func TestEndToEnd_RegisterAcquireForwardRelease(t *testing.T) {
	env := setupTestEnv(t)
	defer env.close()

	ctx := context.Background()
	dev, err := env.svc.CreateDevice(ctx, usecase.DeviceInput{
		Name:       "pi-1",
		Hostname:   "fake-pi-1.local",
		DeviceType: "raspberry-pi-5",
		Tags:       []string{"vertfx-pi"},
		Network:    "lan",
	})
	if err != nil {
		t.Fatalf("CreateDevice failed: %v", err)
	}
	if dev.HealthStatus != domain.HealthHealthy {
		t.Fatalf("expected healthy device, got %s (%s: %s)", dev.HealthStatus, dev.HealthErrorKind, dev.HealthMessage)
	}

	// 1. 借りる (CLI 経由)
	client, err := cli.NewClient(env.serverURL, env.cliJWTFile)
	if err != nil {
		t.Fatal(err)
	}
	acq, err := client.Acquire(ctx, "vertfx", "feat/looper", []string{"vertfx-pi"})
	if err != nil {
		t.Fatalf("Acquire failed: %v", err)
	}
	if acq.Status != "leased" || acq.Lease == nil || acq.LeaseSecret == "" {
		t.Fatalf("unexpected acquire response: %+v", acq)
	}

	// 2. WebSocket 中継経由で偽デバイスと TCP バイト列を往復
	wsConn, err := client.DialForwardWS(ctx, acq.Lease.ID, acq.LeaseSecret, env.echoPort)
	if err != nil {
		t.Fatalf("DialForwardWS failed: %v", err)
	}
	c1, c2 := net.Pipe()
	bridgeCtx, cancelBridge := context.WithCancel(ctx)
	defer cancelBridge()
	bridgeDone := make(chan error, 1)
	go func() {
		bridgeDone <- cli.BridgeTCPAndWS(bridgeCtx, c2, wsConn)
	}()

	msg := []byte("hello-device-farm-tcp-relay")
	if _, err := c1.Write(msg); err != nil {
		t.Fatalf("write failed: %v", err)
	}
	got := make([]byte, len(msg))
	if _, err := io.ReadFull(c1, got); err != nil {
		t.Fatalf("read failed: %v", err)
	}
	if !bytes.Equal(msg, got) {
		t.Fatalf("echo mismatch: got %q want %q", got, msg)
	}

	// 3. 許可外ポートは拒否されること
	if _, err := client.DialForwardWS(ctx, acq.Lease.ID, acq.LeaseSecret, 9999); err == nil {
		t.Fatal("expected disallowed port to be rejected")
	}

	// 4. 秘密値違いは拒否されること
	if _, err := client.DialForwardWS(ctx, acq.Lease.ID, "wrong-secret", env.echoPort); err == nil {
		t.Fatal("expected wrong lease secret to be rejected")
	}

	// 5. 返却で進行中の通信が切断されること
	if _, err := client.Release(ctx, acq.Lease.ID, acq.LeaseSecret); err != nil {
		t.Fatalf("Release failed: %v", err)
	}
	select {
	case <-bridgeDone:
		// OK: 返却によって接続が切れた
	case <-time.After(2 * time.Second):
		cancelBridge()
		t.Fatal("expected active forward connection to be closed on release")
	}
	_ = c1.Close()
}

func TestConcurrentAcquireNoDoubleLease(t *testing.T) {
	env := setupTestEnv(t)
	defer env.close()

	ctx := context.Background()
	_, err := env.svc.CreateDevice(ctx, usecase.DeviceInput{
		Name:       "pi-only",
		Hostname:   "fake-pi-1.local",
		DeviceType: "raspberry-pi-5",
		Tags:       []string{"vertfx-pi"},
		Network:    "lan",
	})
	if err != nil {
		t.Fatal(err)
	}

	caller := domain.CallerIdentity{SPIFFEID: "spiffe://nuage/host/atelier/device-farm", AllowedApps: []string{"vertfx"}}
	var leasedCount atomic.Int32
	var queuedCount atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out, err := env.svc.AcquireLease(ctx, usecase.AcquireInput{
				App:    "vertfx",
				Branch: "parallel",
				Tags:   []string{"vertfx-pi"},
				Caller: caller,
			})
			if err != nil {
				t.Errorf("AcquireLease failed: %v", err)
				return
			}
			if out.Queued {
				queuedCount.Add(1)
			} else {
				leasedCount.Add(1)
			}
		}()
	}
	wg.Wait()
	if leasedCount.Load() != 1 || queuedCount.Load() != 9 {
		t.Fatalf("expected 1 leased and 9 queued, got leased=%d queued=%d", leasedCount.Load(), queuedCount.Load())
	}
}

func TestReservationEndsLeaseAndExpiryMarksNeedsAttention(t *testing.T) {
	env := setupTestEnv(t)
	defer env.close()

	ctx := context.Background()
	dev, err := env.svc.CreateDevice(ctx, usecase.DeviceInput{
		Name:       "pi-1",
		Hostname:   "fake-pi-1.local",
		DeviceType: "raspberry-pi-5",
		Tags:       []string{"vertfx-pi"},
		Network:    "lan",
	})
	if err != nil {
		t.Fatal(err)
	}
	caller := domain.CallerIdentity{SPIFFEID: "spiffe://nuage/host/atelier/device-farm", AllowedApps: []string{"vertfx"}}

	// 1. 失効で「要確認」になり、解除されるまで貸されない
	acq, err := env.svc.AcquireLease(ctx, usecase.AcquireInput{
		App: "vertfx", Branch: "expire-test", Tags: []string{"vertfx-pi"}, Caller: caller,
	})
	if err != nil || acq.Queued {
		t.Fatalf("acquire failed: %+v err=%v", acq, err)
	}
	env.advanceTime(61 * time.Minute)
	if _, err := env.svc.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	after, err := env.store.GetByID(ctx, dev.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !after.NeedsAttention {
		t.Fatal("expected device to be marked needs_attention after expiry")
	}
	acq2, err := env.svc.AcquireLease(ctx, usecase.AcquireInput{
		App: "vertfx", Branch: "blocked", Tags: []string{"vertfx-pi"}, Caller: caller,
	})
	if err != nil || !acq2.Queued {
		t.Fatalf("expected needs_attention device not to be leased, got queued=%v err=%v", acq2.Queued, err)
	}

	// 要確認を解除すると、先ほど順番待ちに入った acq2 へ自動割当される。Claim できることと、さらに予約で短縮・終了することを確認する。
	if _, err := env.svc.AcknowledgeDevice(ctx, dev.ID); err != nil {
		t.Fatal(err)
	}
	acq3, err := env.svc.ClaimQueueEntry(ctx, caller, acq2.QueueEntry.ID, acq2.QueueSecret, "")
	if err != nil {
		t.Fatalf("expected queued entry to be assigned and claimable after acknowledge, got %v", err)
	}

	// 2. 予約の開始時刻で貸出の上限が短縮され、開始時刻に達すると終了する
	resStart := env.now().Add(15 * time.Minute)
	resEnd := resStart.Add(30 * time.Minute)
	_, err = env.svc.CreateReservation(ctx, usecase.ReservationInput{
		DeviceID:   dev.ID,
		ReservedBy: "k-wa-wa",
		Mode:       domain.ReservationWindow,
		StartsAt:   resStart,
		EndsAt:     &resEnd,
	})
	if err != nil {
		t.Fatalf("CreateReservation failed: %v", err)
	}
	shortened, err := env.store.LeaseRepo().GetByID(ctx, acq3.Lease.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !shortened.ExpiresAt.Equal(resStart) {
		t.Fatalf("expected lease expiry shortened to %v, got %v", resStart, shortened.ExpiresAt)
	}
	// 重なる予約は拒否される
	if _, err := env.svc.CreateReservation(ctx, usecase.ReservationInput{
		DeviceID:   dev.ID,
		ReservedBy: "other",
		Mode:       domain.ReservationWindow,
		StartsAt:   resStart.Add(5 * time.Minute),
		EndsAt:     &resEnd,
	}); err == nil {
		t.Fatal("expected overlapping reservation to be rejected")
	}

	env.advanceTime(15 * time.Minute)
	events, err := env.svc.Reconcile(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Reason != domain.LeaseEndReservationStarted {
		t.Fatalf("expected reservation_started preemption event, got %+v", events)
	}
}

func TestOfflineDNSNotFoundSeparatedAndRelayRejectsDisallowed(t *testing.T) {
	env := setupTestEnv(t)
	defer env.close()

	ctx := context.Background()
	missing, err := env.svc.CreateDevice(ctx, usecase.DeviceInput{
		Name:       "missing",
		Hostname:   "unknown-pi.local",
		DeviceType: "raspberry-pi-5",
		Tags:       []string{"vertfx-pi"},
		Network:    "lan",
	})
	if err != nil {
		t.Fatal(err)
	}
	if missing.HealthStatus != domain.HealthDown || missing.HealthErrorKind != domain.HealthErrDNSNotFound {
		t.Fatalf("expected dns_not_found, got status=%s kind=%s", missing.HealthStatus, missing.HealthErrorKind)
	}

	// 未認可の呼び出し元 JWT で中継役を呼ぶと 403 になる
	badTok := env.sign("spiffe://nuage/ns/evil/sa/attacker", "device-farm-relay", env.now().Add(5*time.Minute))
	req, _ := http.NewRequest(http.MethodGet, env.relayURL+"/api/discover", nil)
	req.Header.Set("Authorization", "Bearer "+badTok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 from relay for unauthorized sub, got %d", resp.StatusCode)
	}

	// 正当なサーバー JWT でも許可外ポート・許可外ドメインは中継役が拒否する
	srvTok, _ := os.ReadFile(env.srvJWTFile)
	wsURL := env.relayURL + "/ws/forward?host=example.com&type=raspberry-pi-5&port=22"
	req2, _ := http.NewRequest(http.MethodGet, wsURL, nil)
	req2.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(srvTok)))
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 from relay for disallowed host, got %d", resp2.StatusCode)
	}

	// 許可された .local ホストでも許可外ポートは中継役が 403 で拒否する
	wsURLPort := env.relayURL + "/ws/forward?host=fake-pi-1.local&type=raspberry-pi-5&port=9999"
	req3, _ := http.NewRequest(http.MethodGet, wsURLPort, nil)
	req3.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(srvTok)))
	resp3, err := http.DefaultClient.Do(req3)
	if err != nil {
		t.Fatal(err)
	}
	resp3.Body.Close()
	if resp3.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 from relay for disallowed port, got %d", resp3.StatusCode)
	}
}

func decodeSimple(msg []byte, off int) (string, int, bool) {
	var labels []string
	cur := off
	for cur < len(msg) {
		l := int(msg[cur])
		if l == 0 {
			return strings.ToLower(strings.Join(labels, ".")), cur + 1, true
		}
		cur++
		if cur+l > len(msg) {
			return "", 0, false
		}
		labels = append(labels, string(msg[cur:cur+l]))
		cur += l
	}
	return "", 0, false
}

func TestEndToEnd_HalfClosePreservesEcho(t *testing.T) {
	env := setupTestEnv(t)
	defer env.close()

	ctx := context.Background()
	if _, err := env.svc.CreateDevice(ctx, usecase.DeviceInput{
		Name: "pi-hc", Hostname: "fake-pi-1.local", DeviceType: "raspberry-pi-5", Tags: []string{"vertfx-pi"}, Network: "lan",
	}); err != nil {
		t.Fatal(err)
	}
	client, err := cli.NewClient(env.serverURL, env.cliJWTFile)
	if err != nil {
		t.Fatal(err)
	}
	acq, err := client.Acquire(ctx, "vertfx", "feat/half-close", []string{"vertfx-pi"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = client.Release(ctx, acq.Lease.ID, acq.LeaseSecret)
	}()

	wsConn, err := client.DialForwardWS(ctx, acq.Lease.ID, acq.LeaseSecret, env.echoPort)
	if err != nil {
		t.Fatal(err)
	}

	// TCP 接続（CloseWrite 対応）をローカルに用意して BridgeTCPAndWS に渡す
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	bridgeDone := make(chan error, 1)
	go func() {
		srvConn, aerr := ln.Accept()
		if aerr != nil {
			bridgeDone <- aerr
			return
		}
		bridgeDone <- cli.BridgeTCPAndWS(ctx, srvConn, wsConn)
	}()

	tcpClient, err := net.DialTCP("tcp4", nil, ln.Addr().(*net.TCPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer tcpClient.Close()

	payload := make([]byte, 1024*1024)
	for i := range payload {
		payload[i] = byte(i % 251)
	}

	// 1 MiB を書き切って送信側だけ閉じ、応答全量を受け取る
	writeErrCh := make(chan error, 1)
	go func() {
		_, werr := tcpClient.Write(payload)
		if werr != nil {
			writeErrCh <- werr
			return
		}
		writeErrCh <- tcpClient.CloseWrite()
	}()

	got, err := io.ReadAll(tcpClient)
	if err != nil {
		t.Fatalf("read failed after half-close: %v", err)
	}
	if werr := <-writeErrCh; werr != nil {
		t.Fatalf("write/half-close failed: %v", werr)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("half-close echo mismatch: got %d bytes want %d bytes", len(got), len(payload))
	}
	select {
	case berr := <-bridgeDone:
		if berr != nil {
			t.Fatalf("bridge returned unexpected error: %v", berr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("bridge did not finish after half-close echo completed")
	}
}

func TestEndToEnd_HalfCloseDelayedReadAcrossPings(t *testing.T) {
	// クライアントが先に送信を終えた後、ping 間隔を複数回またいで読み取りを止めても
	// CLI -> 予約サーバー -> 中継役 -> 偽デバイスの全経路で 5 MiB が 1 バイトも欠けず届くことを検証する。
	const totalBytes = 5 * 1024 * 1024
	payload := make([]byte, totalBytes)
	for i := range payload {
		payload[i] = byte(i % 251)
	}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	xb := make([]byte, 32)
	yb := make([]byte, 32)
	key.PublicKey.X.FillBytes(xb)
	key.PublicKey.Y.FillBytes(yb)
	jwksSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []map[string]any{{
				"kty": "EC", "kid": "k1", "use": "sig", "alg": "ES256", "crv": "P-256",
				"x": base64.RawURLEncoding.EncodeToString(xb),
				"y": base64.RawURLEncoding.EncodeToString(yb),
			}},
		})
	}))
	defer jwksSrv.Close()

	now := time.Now().UTC()
	nowFn := func() time.Time { return now }
	sign := func(sub, aud string) string {
		tok := jwt.NewWithClaims(jwt.SigningMethodES256, jwt.RegisteredClaims{
			Subject:   sub,
			Audience:  jwt.ClaimStrings{aud},
			ExpiresAt: jwt.NewNumericDate(now.Add(5 * time.Minute)),
		})
		tok.Header["kid"] = "k1"
		s, err := tok.SignedString(key)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	tmpDir := t.TempDir()
	cliJWT := filepath.Join(tmpDir, "cli.jwt")
	srvJWT := filepath.Join(tmpDir, "srv.jwt")
	if err := os.WriteFile(cliJWT, []byte(sign("spiffe://nuage/host/atelier/device-farm", "device-farm")), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srvJWT, []byte(sign("spiffe://nuage/ns/nuage-device-farm/sa/device-farm-server", "device-farm-relay")), 0o600); err != nil {
		t.Fatal(err)
	}

	devLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer devLn.Close()
	devPort := devLn.Addr().(*net.TCPAddr).Port
	go func() {
		for {
			c, aerr := devLn.Accept()
			if aerr != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(io.Discard, conn)
				_, _ = conn.Write(payload)
			}(c)
		}
	}()

	mdnsConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer mdnsConn.Close()
	mdnsPort := mdnsConn.LocalAddr().(*net.UDPAddr).Port
	go func() {
		buf := make([]byte, 2048)
		for {
			n, addr, err := mdnsConn.ReadFromUDP(buf)
			if err != nil || n < 12 {
				return
			}
			txID := binary.BigEndian.Uint16(buf[0:2])
			qName, next, ok := decodeSimple(buf[:n], 12)
			if !ok || next+4 > n {
				continue
			}
			if binary.BigEndian.Uint16(buf[next:next+2]) == 1 && qName == "fake-pi-hc.local" {
				_, _ = mdnsConn.WriteToUDP(buildAResp(txID, qName, net.ParseIP("127.0.0.1")), addr)
			}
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
				AllowedPorts: []int{devPort},
				HealthChecks: []domain.HealthCheckSpec{{Type: domain.HealthCheckTCP, Port: devPort}},
			},
		},
	}
	callers, err := domain.NewCallerAllowlist([]domain.CallerIdentity{
		{SPIFFEID: "spiffe://nuage/host/atelier/device-farm", AllowedApps: []string{"vertfx"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	resolver := mdns.NewResolver(
		policy,
		netip.MustParsePrefix("127.0.0.1/32"),
		mdns.WithPort(mdnsPort),
		mdns.WithTimeout(200*time.Millisecond),
		mdns.WithNetworkName("lan"),
		mdns.WithScanHosts([]netip.Addr{netip.MustParseAddr("127.0.0.1")}),
	)
	dialer := tcpdial.NewDialer(policy, 2*time.Second)
	relayVerifier := spiffe.NewVerifier(jwksSrv.URL, "device-farm-relay", spiffe.WithNowFunc(nowFn))
	relaySvc := usecase.NewRelay(policy, []string{"spiffe://nuage/ns/nuage-device-farm/sa/device-farm-server"}, relayVerifier, resolver, dialer, dialer)
	relaySrv := httptest.NewServer(relayhttp.NewRouter(relaySvc, "lan", relayhttp.WithWSKeepalive(40*time.Millisecond, 200*time.Millisecond)))
	defer relaySrv.Close()

	store := memory.NewStore()
	srvVerifier := spiffe.NewVerifier(jwksSrv.URL, "device-farm", spiffe.WithNowFunc(nowFn))
	rc := relayclient.NewClient(policy, srvJWT, relaySrv.URL)
	svc := usecase.NewServer(store, store.LeaseRepo(), store.ReservationRepo(), rc, hub.New(), srvVerifier, usecase.ServerOptions{
		Policy:  policy,
		Callers: callers,
		IdleTTL: 60 * time.Minute,
		Now:     nowFn,
	})
	apiSrv := httptest.NewServer(httpadapter.NewRouter(svc, "", httpadapter.WithWSKeepalive(40*time.Millisecond, 200*time.Millisecond)))
	defer apiSrv.Close()

	ctx := context.Background()
	if _, err := svc.CreateDevice(ctx, usecase.DeviceInput{
		Name: "pi-hc-delay", Hostname: "fake-pi-hc.local", DeviceType: "raspberry-pi-5", Tags: []string{"vertfx-pi"}, Network: "lan",
	}); err != nil {
		t.Fatal(err)
	}
	client, err := cli.NewClient(apiSrv.URL, cliJWT)
	if err != nil {
		t.Fatal(err)
	}
	acq, err := client.Acquire(ctx, "vertfx", "feat/half-close-delay", []string{"vertfx-pi"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = client.Release(ctx, acq.Lease.ID, acq.LeaseSecret)
	}()

	wsConn, err := client.DialForwardWS(ctx, acq.Lease.ID, acq.LeaseSecret, devPort)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	bridgeDone := make(chan error, 1)
	go func() {
		srvConn, aerr := ln.Accept()
		if aerr != nil {
			bridgeDone <- aerr
			return
		}
		bridgeDone <- cli.BridgeTCPAndWSWithPingInterval(ctx, srvConn, wsConn, 35*time.Millisecond)
	}()

	tcpClient, err := net.DialTCP("tcp4", nil, ln.Addr().(*net.TCPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer tcpClient.Close()

	// 先に送信を終える
	if err := tcpClient.CloseWrite(); err != nil {
		t.Fatalf("CloseWrite failed: %v", err)
	}
	// ping 間隔を複数回またぐ間、読まずに待機する
	time.Sleep(260 * time.Millisecond)

	got, err := io.ReadAll(tcpClient)
	if err != nil {
		t.Fatalf("read failed after delayed half-close: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("delayed half-close mismatch: got %d bytes want %d bytes", len(got), len(payload))
	}
	select {
	case berr := <-bridgeDone:
		if berr != nil {
			t.Fatalf("bridge returned unexpected error: %v", berr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("bridge did not finish after delayed half-close completed")
	}
}

func TestEndToEnd_HalfCloseWhileDownlinkBackpressured(t *testing.T) {
	// デバイスが 40 MiB を流して下りが詰まってからクライアントが送信を終え、
	// 死活閾値を大きく超える間読まずに待っても、誤切断されず全量届くことを検証する。
	const totalBytes = 40 * 1024 * 1024
	payload := make([]byte, totalBytes)
	for i := range payload {
		payload[i] = byte(i % 251)
	}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	xb := make([]byte, 32)
	yb := make([]byte, 32)
	key.PublicKey.X.FillBytes(xb)
	key.PublicKey.Y.FillBytes(yb)
	jwksSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []map[string]any{{
				"kty": "EC", "kid": "k1", "use": "sig", "alg": "ES256", "crv": "P-256",
				"x": base64.RawURLEncoding.EncodeToString(xb),
				"y": base64.RawURLEncoding.EncodeToString(yb),
			}},
		})
	}))
	defer jwksSrv.Close()

	now := time.Now().UTC()
	nowFn := func() time.Time { return now }
	sign := func(sub, aud string) string {
		tok := jwt.NewWithClaims(jwt.SigningMethodES256, jwt.RegisteredClaims{
			Subject:   sub,
			Audience:  jwt.ClaimStrings{aud},
			ExpiresAt: jwt.NewNumericDate(now.Add(5 * time.Minute)),
		})
		tok.Header["kid"] = "k1"
		s, err := tok.SignedString(key)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	tmpDir := t.TempDir()
	cliJWT := filepath.Join(tmpDir, "cli.jwt")
	srvJWT := filepath.Join(tmpDir, "srv.jwt")
	if err := os.WriteFile(cliJWT, []byte(sign("spiffe://nuage/host/atelier/device-farm", "device-farm")), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srvJWT, []byte(sign("spiffe://nuage/ns/nuage-device-farm/sa/device-farm-server", "device-farm-relay")), 0o600); err != nil {
		t.Fatal(err)
	}

	devLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer devLn.Close()
	devPort := devLn.Addr().(*net.TCPAddr).Port
	go func() {
		for {
			c, aerr := devLn.Accept()
			if aerr != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				// 接続直後から 40 MiB を流して下りを詰まらせる
				_, _ = conn.Write(payload)
				_, _ = io.Copy(io.Discard, conn)
			}(c)
		}
	}()

	mdnsConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer mdnsConn.Close()
	mdnsPort := mdnsConn.LocalAddr().(*net.UDPAddr).Port
	go func() {
		buf := make([]byte, 2048)
		for {
			n, addr, err := mdnsConn.ReadFromUDP(buf)
			if err != nil || n < 12 {
				return
			}
			txID := binary.BigEndian.Uint16(buf[0:2])
			qName, next, ok := decodeSimple(buf[:n], 12)
			if !ok || next+4 > n {
				continue
			}
			if binary.BigEndian.Uint16(buf[next:next+2]) == 1 && qName == "fake-pi-bp.local" {
				_, _ = mdnsConn.WriteToUDP(buildAResp(txID, qName, net.ParseIP("127.0.0.1")), addr)
			}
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
				AllowedPorts: []int{devPort},
				HealthChecks: []domain.HealthCheckSpec{{Type: domain.HealthCheckTCP, Port: devPort}},
			},
		},
	}
	callers, err := domain.NewCallerAllowlist([]domain.CallerIdentity{
		{SPIFFEID: "spiffe://nuage/host/atelier/device-farm", AllowedApps: []string{"vertfx"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	resolver := mdns.NewResolver(
		policy,
		netip.MustParsePrefix("127.0.0.1/32"),
		mdns.WithPort(mdnsPort),
		mdns.WithTimeout(200*time.Millisecond),
		mdns.WithNetworkName("lan"),
		mdns.WithScanHosts([]netip.Addr{netip.MustParseAddr("127.0.0.1")}),
	)
	dialer := tcpdial.NewDialer(policy, 2*time.Second)
	relayVerifier := spiffe.NewVerifier(jwksSrv.URL, "device-farm-relay", spiffe.WithNowFunc(nowFn))
	relaySvc := usecase.NewRelay(policy, []string{"spiffe://nuage/ns/nuage-device-farm/sa/device-farm-server"}, relayVerifier, resolver, dialer, dialer)
	// 中継役側の WSStream の既定 ping 間隔は 15s のため、E2E で予約サーバー側を短縮検証する際は中継役を既定値のままにする
	relaySrv := httptest.NewServer(relayhttp.NewRouter(relaySvc, "lan"))
	defer relaySrv.Close()

	store := memory.NewStore()
	srvVerifier := spiffe.NewVerifier(jwksSrv.URL, "device-farm", spiffe.WithNowFunc(nowFn))
	rc := relayclient.NewClient(policy, srvJWT, relaySrv.URL)
	svc := usecase.NewServer(store, store.LeaseRepo(), store.ReservationRepo(), rc, hub.New(), srvVerifier, usecase.ServerOptions{
		Policy:  policy,
		Callers: callers,
		IdleTTL: 60 * time.Minute,
		Now:     nowFn,
	})
	apiSrv := httptest.NewServer(httpadapter.NewRouter(svc, "", httpadapter.WithWSKeepalive(50*time.Millisecond, 200*time.Millisecond)))
	defer apiSrv.Close()

	ctx := context.Background()
	if _, err := svc.CreateDevice(ctx, usecase.DeviceInput{
		Name: "pi-hc-bp", Hostname: "fake-pi-bp.local", DeviceType: "raspberry-pi-5", Tags: []string{"vertfx-pi"}, Network: "lan",
	}); err != nil {
		t.Fatal(err)
	}
	client, err := cli.NewClient(apiSrv.URL, cliJWT)
	if err != nil {
		t.Fatal(err)
	}
	acq, err := client.Acquire(ctx, "vertfx", "feat/half-close-bp", []string{"vertfx-pi"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = client.Release(ctx, acq.Lease.ID, acq.LeaseSecret)
	}()

	wsConn, err := client.DialForwardWS(ctx, acq.Lease.ID, acq.LeaseSecret, devPort)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	bridgeDone := make(chan error, 1)
	go func() {
		srvConn, aerr := ln.Accept()
		if aerr != nil {
			bridgeDone <- aerr
			return
		}
		bridgeDone <- cli.BridgeTCPAndWSWithPingInterval(ctx, srvConn, wsConn, 40*time.Millisecond)
	}()

	tcpClient, err := net.DialTCP("tcp4", nil, ln.Addr().(*net.TCPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer tcpClient.Close()

	// 下りバッファが詰まるのを待ってから送信を終える
	time.Sleep(150 * time.Millisecond)
	if err := tcpClient.CloseWrite(); err != nil {
		t.Fatalf("CloseWrite failed: %v", err)
	}
	// 死活閾値 (200ms) を大きく超える間、読まずに待機する
	time.Sleep(800 * time.Millisecond)

	got, err := io.ReadAll(tcpClient)
	if err != nil {
		t.Fatalf("read failed after backpressured half-close: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("backpressured half-close mismatch: got %d bytes want %d bytes", len(got), len(payload))
	}
	select {
	case berr := <-bridgeDone:
		if berr != nil {
			t.Fatalf("bridge returned unexpected error: %v", berr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("bridge did not finish after backpressured half-close completed")
	}
}

func buildAResp(txID uint16, name string, ip net.IP) []byte {
	pkt := make([]byte, 12)
	binary.BigEndian.PutUint16(pkt[0:2], txID)
	binary.BigEndian.PutUint16(pkt[2:4], 0x8400)
	binary.BigEndian.PutUint16(pkt[6:8], 1)
	for _, label := range strings.Split(strings.TrimSuffix(name, "."), ".") {
		pkt = append(pkt, byte(len(label)))
		pkt = append(pkt, []byte(label)...)
	}
	pkt = append(pkt, 0)
	var meta [10]byte
	binary.BigEndian.PutUint16(meta[0:2], 1)
	binary.BigEndian.PutUint16(meta[2:4], 1)
	binary.BigEndian.PutUint32(meta[4:8], 120)
	binary.BigEndian.PutUint16(meta[8:10], 4)
	pkt = append(pkt, meta[:]...)
	pkt = append(pkt, ip.To4()...)
	return pkt
}
