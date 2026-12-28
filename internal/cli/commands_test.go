package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	httpadapter "github.com/k-wa-wa/nuage-device-farm/internal/adapter/http"
	"github.com/k-wa-wa/nuage-device-farm/internal/cli"
	"github.com/k-wa-wa/nuage-device-farm/internal/domain"
	"github.com/k-wa-wa/nuage-device-farm/internal/infra/hub"
	"github.com/k-wa-wa/nuage-device-farm/internal/infra/memory"
	"github.com/k-wa-wa/nuage-device-farm/internal/usecase"
)

type staticVerifier struct{ sub string }

func (v staticVerifier) Verify(context.Context, string) (string, error) { return v.sub, nil }

type localEchoRelay struct{ port int }

func (r localEchoRelay) CheckHealth(context.Context, string, string, string) (usecase.HealthCheckResult, error) {
	return usecase.HealthCheckResult{Healthy: true, Message: "正常"}, nil
}
func (r localEchoRelay) Discover(context.Context, string) ([]domain.DiscoveredDevice, error) {
	return nil, nil
}
func (r localEchoRelay) DialForward(context.Context, string, string, string, int) (io.ReadWriteCloser, error) {
	c1, c2 := net.Pipe()
	go func() {
		defer c2.Close()
		_, _ = io.Copy(c2, c2)
	}()
	return c1, nil
}

func setupCLIServer(t *testing.T) (serverURL string, jwtFile string, svc *usecase.Server, closeFn func()) {
	t.Helper()
	policy := domain.Policy{
		AllowedSuffixes: []string{".local"},
		AllowedCIDRs:    []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")},
		Networks: map[string]domain.NetworkPolicySpec{
			"lan": {Name: "lan", MDNSScanCIDR: netip.MustParsePrefix("127.0.0.1/32")},
		},
		DeviceTypes: map[string]domain.DeviceTypePolicy{
			"raspberry-pi-5": {
				AllowedPorts: []int{22, 8787},
				HealthChecks: []domain.HealthCheckSpec{{Type: domain.HealthCheckTCP, Port: 22}},
			},
		},
	}
	callers, err := domain.NewCallerAllowlist([]domain.CallerIdentity{
		{SPIFFEID: "spiffe://nuage/host/atelier/device-farm", AllowedApps: []string{"vertfx"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	store := memory.NewStore()
	svc = usecase.NewServer(store, store.LeaseRepo(), store.ReservationRepo(), localEchoRelay{port: 22}, hub.New(), staticVerifier{sub: "spiffe://nuage/host/atelier/device-farm"}, usecase.ServerOptions{
		Policy:  policy,
		Callers: callers,
		IdleTTL: 60 * time.Minute,
	})
	if _, err := svc.CreateDevice(context.Background(), usecase.DeviceInput{
		Name: "pi-1", Hostname: "pi-1.local", DeviceType: "raspberry-pi-5", Tags: []string{"vertfx-pi"}, Network: "lan",
	}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(httpadapter.NewRouter(svc, ""))
	jwtPath := filepath.Join(t.TempDir(), "cli.jwt")
	if err := os.WriteFile(jwtPath, []byte("header.payload.signature"), 0o600); err != nil {
		t.Fatal(err)
	}
	return srv.URL, jwtPath, svc, srv.Close
}

func TestCLIFlagsAfterPositionalArgsAndQueueCommands(t *testing.T) {
	url, jwtFile, svc, closeFn := setupCLIServer(t)
	defer closeFn()
	ctx := context.Background()

	// acquire
	var out, errBuf bytes.Buffer
	code := cli.Run(ctx, []string{"acquire", "--server", url, "--jwt-file", jwtFile, "--app", "vertfx", "--branch", "feat/cli", "--tag", "vertfx-pi", "--json"}, &out, &errBuf)
	if code != cli.ExitOK {
		t.Fatalf("acquire failed: code=%d stderr=%s", code, errBuf.String())
	}
	var acq cli.AcquireResponse
	if err := json.Unmarshal(out.Bytes(), &acq); err != nil {
		t.Fatal(err)
	}

	// 2 件目は順番待ち (exit 3)
	out.Reset()
	errBuf.Reset()
	code = cli.Run(ctx, []string{"acquire", "--server", url, "--jwt-file", jwtFile, "--app", "vertfx", "--branch", "feat/queued", "--tag", "vertfx-pi", "--json"}, &out, &errBuf)
	if code != cli.ExitQueued {
		t.Fatalf("expected ExitQueued (3), got %d stderr=%s", code, errBuf.String())
	}
	var qResp cli.AcquireResponse
	if err := json.Unmarshal(out.Bytes(), &qResp); err != nil {
		t.Fatal(err)
	}

	// renew <id> --secret ... (フラグを位置引数の後ろに置く)
	out.Reset()
	errBuf.Reset()
	code = cli.Run(ctx, []string{"renew", acq.Lease.ID, "--secret", acq.LeaseSecret, "--server", url, "--jwt-file", jwtFile, "--json"}, &out, &errBuf)
	if code != cli.ExitOK {
		t.Fatalf("renew with trailing flags failed: code=%d stderr=%s", code, errBuf.String())
	}

	// release <id> --secret ... (フラグを位置引数の後ろに置く)
	out.Reset()
	errBuf.Reset()
	code = cli.Run(ctx, []string{"release", acq.Lease.ID, "--secret", acq.LeaseSecret, "--server", url, "--jwt-file", jwtFile, "--json"}, &out, &errBuf)
	if code != cli.ExitOK {
		t.Fatalf("release with trailing flags failed: code=%d stderr=%s", code, errBuf.String())
	}

	// claim <queue_id> --secret ...
	out.Reset()
	errBuf.Reset()
	code = cli.Run(ctx, []string{"claim", qResp.Queue.ID, "--secret", qResp.QueueSecret, "--server", url, "--jwt-file", jwtFile, "--json"}, &out, &errBuf)
	if code != cli.ExitOK {
		t.Fatalf("claim failed: code=%d stderr=%s", code, errBuf.String())
	}
	var claimed cli.AcquireResponse
	if err := json.Unmarshal(out.Bytes(), &claimed); err != nil {
		t.Fatal(err)
	}

	// 別の待ちを作って cancel <queue_id> --secret ...
	out.Reset()
	errBuf.Reset()
	code = cli.Run(ctx, []string{"acquire", "--server", url, "--jwt-file", jwtFile, "--app", "vertfx", "--branch", "feat/cancel", "--tag", "vertfx-pi", "--json"}, &out, &errBuf)
	if code != cli.ExitQueued {
		t.Fatalf("expected ExitQueued, got %d", code)
	}
	var qCancel cli.AcquireResponse
	if err := json.Unmarshal(out.Bytes(), &qCancel); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	code = cli.Run(ctx, []string{"cancel", qCancel.Queue.ID, "--secret", qCancel.QueueSecret, "--server", url, "--jwt-file", jwtFile, "--json"}, &out, &errBuf)
	if code != cli.ExitOK {
		t.Fatalf("cancel failed: code=%d stderr=%s", code, errBuf.String())
	}
	_, qList, err := svc.Overview(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(qList) != 0 {
		t.Fatalf("expected empty queue after cancel, got %d", len(qList))
	}

	// forward 失敗時に終了コードを返し「転送開始」を出さない
	freeLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	freePort := freeLn.Addr().(*net.TCPAddr).Port
	_ = freeLn.Close()
	spec22 := "127.0.0.1:" + strconv.Itoa(freePort) + ":22"
	spec9999 := "127.0.0.1:" + strconv.Itoa(freePort) + ":9999"

	out.Reset()
	errBuf.Reset()
	code = cli.Run(ctx, []string{"forward", claimed.Lease.ID, spec22, "--secret", "wrong-secret", "--server", url, "--jwt-file", jwtFile}, &out, &errBuf)
	if code != cli.ExitAuth {
		t.Fatalf("expected ExitAuth (4) for bad secret, got %d stderr=%s", code, errBuf.String())
	}
	if strings.Contains(out.String(), "転送開始") {
		t.Fatalf("forward must not print 転送開始 on auth error, got stdout=%s", out.String())
	}

	// forward が許可外ポートを拒否する
	out.Reset()
	errBuf.Reset()
	code = cli.Run(ctx, []string{"forward", claimed.Lease.ID, spec9999, "--secret", claimed.LeaseSecret, "--server", url, "--jwt-file", jwtFile}, &out, &errBuf)
	if code != cli.ExitAuth {
		t.Fatalf("expected ExitAuth (4) for disallowed port, got %d stderr=%s", code, errBuf.String())
	}

	// forward 中に貸出を返却すると非ゼロで終了する
	out.Reset()
	errBuf.Reset()
	done := make(chan int, 1)
	go func() {
		done <- cli.Run(ctx, []string{"forward", claimed.Lease.ID, spec22, "--secret", claimed.LeaseSecret, "--server", url, "--jwt-file", jwtFile, "--poll", "50ms"}, &out, &errBuf)
	}()
	time.Sleep(100 * time.Millisecond)
	_ = cli.Run(ctx, []string{"release", claimed.Lease.ID, "--secret", claimed.LeaseSecret, "--server", url, "--jwt-file", jwtFile}, &bytes.Buffer{}, &bytes.Buffer{})
	select {
	case fc := <-done:
		if fc == cli.ExitOK {
			t.Fatalf("expected non-zero exit when lease released during forward, got %d stdout=%s", fc, out.String())
		}
	case <-time.After(3 * time.Second):
		t.Fatal("forward did not exit after lease release")
	}

	// --wait 中のキャンセルで順番待ちが取り消される
	_, _ = svc.AcquireLease(ctx, usecase.AcquireInput{
		App: "vertfx", Branch: "holder", Tags: []string{"vertfx-pi"},
		Caller: domain.CallerIdentity{SPIFFEID: "spiffe://nuage/host/atelier/device-farm", AllowedApps: []string{"vertfx"}},
	})
	wctx, wcancel := context.WithCancel(ctx)
	waitDone := make(chan int, 1)
	go func() {
		waitDone <- cli.Run(wctx, []string{"acquire", "--server", url, "--jwt-file", jwtFile, "--app", "vertfx", "--branch", "waiter", "--tag", "vertfx-pi", "--wait", "--poll", "100ms"}, &bytes.Buffer{}, &bytes.Buffer{})
	}()
	time.Sleep(120 * time.Millisecond)
	wcancel()
	if wc := <-waitDone; wc != cli.ExitInterrupted {
		t.Fatalf("expected ExitInterrupted (130), got %d", wc)
	}
	_, qAfter, err := svc.Overview(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(qAfter) != 0 {
		t.Fatalf("expected waiter to be cancelled on context cancel, got %d entries", len(qAfter))
	}
	// unused import guard
	_ = http.StatusOK
}

type tokenSwitchVerifier struct{ validSub string }

func (v tokenSwitchVerifier) Verify(_ context.Context, raw string) (string, error) {
	if raw == "expired.payload.sig" {
		return "", errors.New("token expired")
	}
	return v.validSub, nil
}

func TestForwardSurvivesJWTExpiryAndExitsOnRelease(t *testing.T) {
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
	sub := "spiffe://nuage/host/atelier/device-farm"
	caller := domain.CallerIdentity{SPIFFEID: sub, AllowedApps: []string{"vertfx"}}
	callers, err := domain.NewCallerAllowlist([]domain.CallerIdentity{caller})
	if err != nil {
		t.Fatal(err)
	}
	store := memory.NewStore()
	svc := usecase.NewServer(store, store.LeaseRepo(), store.ReservationRepo(), localEchoRelay{port: 22}, hub.New(), tokenSwitchVerifier{validSub: sub}, usecase.ServerOptions{
		Policy:  policy,
		Callers: callers,
		IdleTTL: 60 * time.Minute,
	})
	ctx := context.Background()
	if _, err := svc.CreateDevice(ctx, usecase.DeviceInput{
		Name: "pi-1", Hostname: "pi-1.local", DeviceType: "raspberry-pi-5", Tags: []string{"vertfx-pi"}, Network: "lan",
	}); err != nil {
		t.Fatal(err)
	}
	acq, err := svc.AcquireLease(ctx, usecase.AcquireInput{App: "vertfx", Branch: "jwt-expire", Tags: []string{"vertfx-pi"}, Caller: caller})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(httpadapter.NewRouter(svc, ""))
	defer srv.Close()

	jwtPath := filepath.Join(t.TempDir(), "cli.jwt")
	if err := os.WriteFile(jwtPath, []byte("header.payload.signature"), 0o600); err != nil {
		t.Fatal(err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	localPort := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	spec := "127.0.0.1:" + strconv.Itoa(localPort) + ":22"
	var out, errBuf bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- cli.Run(ctx, []string{
			"forward", acq.Lease.ID, spec,
			"--secret", acq.LeaseSecret,
			"--server", srv.URL,
			"--jwt-file", jwtPath,
			"--poll", "40ms",
		}, &out, &errBuf)
	}()

	// 待ち受け開始を待って接続
	var conn net.Conn
	for i := 0; i < 40; i++ {
		conn, err = net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(localPort))
		if err == nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("failed to connect to forwarded port: %v", err)
	}
	defer conn.Close()

	// 1. まず疎通確認
	msg1 := []byte("before-jwt-expiry")
	if _, err := conn.Write(msg1); err != nil {
		t.Fatal(err)
	}
	got1 := make([]byte, len(msg1))
	if _, err := io.ReadFull(conn, got1); err != nil {
		t.Fatalf("echo before JWT expiry failed: %v", err)
	}
	if !bytes.Equal(msg1, got1) {
		t.Fatalf("echo mismatch: got %q want %q", got1, msg1)
	}

	// 2. JWT ファイルを期限切れへ差し替える（監視の GetLease は 401 になる）
	if err := os.WriteFile(jwtPath, []byte("expired.payload.sig"), 0o600); err != nil {
		t.Fatal(err)
	}
	// 監視が複数回 401 を受けるまで待機
	time.Sleep(180 * time.Millisecond)

	select {
	case fc := <-done:
		t.Fatalf("forward exited prematurely on JWT expiry: code=%d stderr=%s", fc, errBuf.String())
	default:
	}

	// 進行中の接続は引き続き往復できること
	msg2 := []byte("during-jwt-expiry")
	if _, err := conn.Write(msg2); err != nil {
		t.Fatalf("write during JWT expiry failed: %v", err)
	}
	got2 := make([]byte, len(msg2))
	if _, err := io.ReadFull(conn, got2); err != nil {
		t.Fatalf("echo during JWT expiry failed: %v", err)
	}
	if !bytes.Equal(msg2, got2) {
		t.Fatalf("echo mismatch during JWT expiry: got %q want %q", got2, msg2)
	}

	// 新規接続が 401 で失敗しても、既存の接続と forward 本体は落ちないこと
	cNew, err := net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(localPort))
	if err == nil {
		_, _ = cNew.Read(make([]byte, 1))
		_ = cNew.Close()
	}
	time.Sleep(100 * time.Millisecond)
	select {
	case fc := <-done:
		t.Fatalf("forward exited after new conn 401: code=%d stderr=%s", fc, errBuf.String())
	default:
	}

	// 3. JWT が回復した後に貸出を返却すると、ExitConflict (5) で終了する
	if err := os.WriteFile(jwtPath, []byte("header.payload.signature"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ReleaseLease(ctx, caller, acq.Lease.ID, acq.LeaseSecret); err != nil {
		t.Fatal(err)
	}
	select {
	case fc := <-done:
		if fc != cli.ExitConflict {
			t.Fatalf("expected ExitConflict (5) on release, got %d stderr=%s", fc, errBuf.String())
		}
	case <-time.After(3 * time.Second):
		t.Fatal("forward did not exit after lease release")
	}
}

func TestAcquireWaitRetriesOn502AndRecoversLostClaimResponse(t *testing.T) {
	url, jwtFile, svc, closeFn := setupCLIServer(t)
	defer closeFn()
	ctx := context.Background()
	caller := domain.CallerIdentity{SPIFFEID: "spiffe://nuage/host/atelier/device-farm", AllowedApps: []string{"vertfx"}}

	// 台を 1 台借りて塞いでおく
	holder, err := svc.AcquireLease(ctx, usecase.AcquireInput{App: "vertfx", Branch: "holder", Tags: []string{"vertfx-pi"}, Caller: caller})
	if err != nil || holder.Queued {
		t.Fatalf("holder acquire failed: %v", err)
	}

	var queueGetCount atomic.Int32
	var claimCount atomic.Int32
	var releaseTriggered atomic.Bool

	// 1 回目の GET /queue は 502 を返し、1 回目の POST /claim はサーバーへ通した後に応答だけ 502 で潰す
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/queue/") {
			if queueGetCount.Add(1) == 1 {
				w.WriteHeader(http.StatusBadGateway)
				_, _ = w.Write([]byte("temporary gateway error"))
				return
			}
			// 2 回目以降に holder を返却して順番待ちを assigned にする
			if releaseTriggered.CompareAndSwap(false, true) {
				_, _ = svc.ReleaseLease(ctx, caller, holder.Lease.ID, holder.LeaseSecret)
			}
		}
		targetReq, err := http.NewRequestWithContext(r.Context(), r.Method, url+r.URL.RequestURI(), r.Body)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		targetReq.Header = r.Header.Clone()
		resp, err := http.DefaultClient.Do(targetReq)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()

		// 1 回目の claim はサーバーで成立したまま、応答だけ 502 に差し替える
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/claim") {
			if claimCount.Add(1) == 1 {
				_, _ = io.Copy(io.Discard, resp.Body)
				w.WriteHeader(http.StatusBadGateway)
				_, _ = w.Write([]byte("lost claim response"))
				return
			}
		}
		for k, vs := range resp.Header {
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	defer proxy.Close()

	var out, errBuf bytes.Buffer
	code := cli.Run(ctx, []string{
		"acquire", "--server", proxy.URL, "--jwt-file", jwtFile,
		"--app", "vertfx", "--branch", "feat/retry-wait", "--tag", "vertfx-pi",
		"--wait", "--poll", "30ms", "--json",
	}, &out, &errBuf)
	if code != cli.ExitOK {
		t.Fatalf("expected ExitOK after 502 and lost claim response, got %d stderr=%s", code, errBuf.String())
	}
	var got cli.AcquireResponse
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Status != "leased" || got.Lease == nil || got.LeaseSecret == "" {
		t.Fatalf("expected recovered lease with secret, got %+v", got)
	}
	// 受け取った秘密値でそのまま返却できること
	var relOut, relErr bytes.Buffer
	if rc := cli.Run(ctx, []string{
		"release", got.Lease.ID, "--secret", got.LeaseSecret, "--server", url, "--jwt-file", jwtFile,
	}, &relOut, &relErr); rc != cli.ExitOK {
		t.Fatalf("release with recovered secret failed: code=%d stderr=%s", rc, relErr.String())
	}
	if queueGetCount.Load() < 2 || claimCount.Load() < 2 {
		t.Fatalf("expected retries to happen: queueGet=%d claim=%d", queueGetCount.Load(), claimCount.Load())
	}
}

func TestAcquireWaitCleansUpQueueOnPermanentError(t *testing.T) {
	url, jwtFile, svc, closeFn := setupCLIServer(t)
	defer closeFn()
	ctx := context.Background()
	caller := domain.CallerIdentity{SPIFFEID: "spiffe://nuage/host/atelier/device-farm", AllowedApps: []string{"vertfx"}}

	if _, err := svc.AcquireLease(ctx, usecase.AcquireInput{App: "vertfx", Branch: "holder", Tags: []string{"vertfx-pi"}, Caller: caller}); err != nil {
		t.Fatal(err)
	}

	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/queue/") {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":"forbidden","code":"forbidden"}`))
			return
		}
		targetReq, _ := http.NewRequestWithContext(r.Context(), r.Method, url+r.URL.RequestURI(), r.Body)
		targetReq.Header = r.Header.Clone()
		resp, err := http.DefaultClient.Do(targetReq)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for k, vs := range resp.Header {
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	defer proxy.Close()

	code := cli.Run(ctx, []string{
		"acquire", "--server", proxy.URL, "--jwt-file", jwtFile,
		"--app", "vertfx", "--branch", "feat/cleanup", "--tag", "vertfx-pi",
		"--wait", "--poll", "30ms",
	}, &bytes.Buffer{}, &bytes.Buffer{})
	if code != cli.ExitAuth {
		t.Fatalf("expected ExitAuth (4), got %d", code)
	}
	_, qAfter, err := svc.Overview(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(qAfter) != 0 {
		t.Fatalf("expected queue cleaned up after permanent error, got %d entries", len(qAfter))
	}
}

func TestAcquireWaitRetriesOnTransient401AndAcquires(t *testing.T) {
	url, jwtFile, svc, closeFn := setupCLIServer(t)
	defer closeFn()
	ctx := context.Background()
	caller := domain.CallerIdentity{SPIFFEID: "spiffe://nuage/host/atelier/device-farm", AllowedApps: []string{"vertfx"}}

	holder, err := svc.AcquireLease(ctx, usecase.AcquireInput{App: "vertfx", Branch: "holder", Tags: []string{"vertfx-pi"}, Caller: caller})
	if err != nil || holder.Queued {
		t.Fatalf("holder acquire failed: %v", err)
	}

	var acqCount atomic.Int32
	var queueGetCount atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/leases/acquire" {
			if acqCount.Add(1) <= 2 {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":"temporary unauthorized","code":"unauthorized"}`))
				return
			}
		}
		if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/queue/") {
			c := queueGetCount.Add(1)
			if c <= 2 {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":"temporary unauthorized","code":"unauthorized"}`))
				return
			}
			if c == 3 {
				_, _ = svc.ReleaseLease(ctx, caller, holder.Lease.ID, holder.LeaseSecret)
			}
		}
		targetReq, _ := http.NewRequestWithContext(r.Context(), r.Method, url+r.URL.RequestURI(), r.Body)
		targetReq.Header = r.Header.Clone()
		resp, err := http.DefaultClient.Do(targetReq)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for k, vs := range resp.Header {
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	defer proxy.Close()

	var out, errBuf bytes.Buffer
	code := cli.Run(ctx, []string{
		"acquire", "--server", proxy.URL, "--jwt-file", jwtFile,
		"--app", "vertfx", "--branch", "feat/retry-401", "--tag", "vertfx-pi",
		"--wait", "--poll", "30ms", "--json",
	}, &out, &errBuf)
	if code != cli.ExitOK {
		t.Fatalf("expected ExitOK after transient 401s, got %d stderr=%s", code, errBuf.String())
	}
	if acqCount.Load() < 3 || queueGetCount.Load() < 3 {
		t.Fatalf("expected retries on 401: acq=%d queueGet=%d", acqCount.Load(), queueGetCount.Load())
	}
}

func TestAcquireWaitFailsFastOnJWTConfigErrors(t *testing.T) {
	url, _, _, closeFn := setupCLIServer(t)
	defer closeFn()

	t.Setenv("DEVICE_FARM_JWT_FILE", "")

	// 1. --jwt-file 未設定は即座に終了コード 2
	ctx1, cancel1 := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel1()
	var errBuf bytes.Buffer
	code := cli.Run(ctx1, []string{
		"acquire", "--server", url,
		"--app", "vertfx", "--branch", "feat/no-jwt", "--tag", "vertfx-pi",
		"--wait", "--poll", "30ms",
	}, &bytes.Buffer{}, &errBuf)
	if code != cli.ExitUsage {
		t.Fatalf("expected ExitUsage (2) for missing jwt-file, got %d stderr=%s", code, errBuf.String())
	}

	// 2. 存在しない JWT ファイルは短い上限で終了コード 2
	ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2()
	errBuf.Reset()
	missingPath := filepath.Join(t.TempDir(), "does-not-exist.jwt")
	code = cli.Run(ctx2, []string{
		"acquire", "--server", url, "--jwt-file", missingPath,
		"--app", "vertfx", "--branch", "feat/missing-jwt", "--tag", "vertfx-pi",
		"--wait", "--poll", "30ms",
	}, &bytes.Buffer{}, &errBuf)
	if code != cli.ExitUsage {
		t.Fatalf("expected ExitUsage (2) for nonexistent jwt-file, got %d stderr=%s", code, errBuf.String())
	}
}

func TestCLIClaimSendsDeterministicRequestID(t *testing.T) {
	url, jwtFile, svc, closeFn := setupCLIServer(t)
	defer closeFn()
	ctx := context.Background()
	caller := domain.CallerIdentity{SPIFFEID: "spiffe://nuage/host/atelier/device-farm", AllowedApps: []string{"vertfx"}}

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

	var claimReqIDs []string
	var claimCalls atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var bodyBytes []byte
		if r.Body != nil {
			bodyBytes, _ = io.ReadAll(r.Body)
		}
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/claim") {
			var b struct {
				RequestID string `json:"request_id"`
			}
			_ = json.Unmarshal(bodyBytes, &b)
			claimReqIDs = append(claimReqIDs, b.RequestID)
		}
		targetReq, _ := http.NewRequestWithContext(r.Context(), r.Method, url+r.URL.RequestURI(), bytes.NewReader(bodyBytes))
		targetReq.Header = r.Header.Clone()
		resp, err := http.DefaultClient.Do(targetReq)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/claim") && claimCalls.Add(1) == 1 {
			_, _ = io.Copy(io.Discard, resp.Body)
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		for k, vs := range resp.Header {
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	defer proxy.Close()

	// 1 回目は応答喪失 (502)
	code1 := cli.Run(ctx, []string{
		"claim", queued.QueueEntry.ID, "--secret", queued.QueueSecret,
		"--server", proxy.URL, "--jwt-file", jwtFile, "--json",
	}, &bytes.Buffer{}, &bytes.Buffer{})
	if code1 == cli.ExitOK {
		t.Fatal("expected first claim with lost response to fail")
	}

	// 2 回目は同じ request_id が送られて冪等に成功する
	var out2, err2 bytes.Buffer
	code2 := cli.Run(ctx, []string{
		"claim", queued.QueueEntry.ID, "--secret", queued.QueueSecret,
		"--server", proxy.URL, "--jwt-file", jwtFile, "--json",
	}, &out2, &err2)
	if code2 != cli.ExitOK {
		t.Fatalf("expected second claim to succeed idempotently, got code=%d stderr=%s", code2, err2.String())
	}
	if len(claimReqIDs) != 2 || claimReqIDs[0] == "" || claimReqIDs[0] != claimReqIDs[1] {
		t.Fatalf("expected identical non-empty claim request_id, got %v", claimReqIDs)
	}
}
