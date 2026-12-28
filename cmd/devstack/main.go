package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/k-wa-wa/nuage-device-farm/internal/adapter/batch"
	httpadapter "github.com/k-wa-wa/nuage-device-farm/internal/adapter/http"
	"github.com/k-wa-wa/nuage-device-farm/internal/adapter/relayhttp"
	"github.com/k-wa-wa/nuage-device-farm/internal/domain"
	"github.com/k-wa-wa/nuage-device-farm/internal/infra/hub"
	"github.com/k-wa-wa/nuage-device-farm/internal/infra/mdns"
	"github.com/k-wa-wa/nuage-device-farm/internal/infra/memory"
	"github.com/k-wa-wa/nuage-device-farm/internal/infra/relayclient"
	"github.com/k-wa-wa/nuage-device-farm/internal/infra/spiffe"
	"github.com/k-wa-wa/nuage-device-farm/internal/infra/tcpdial"
	"github.com/k-wa-wa/nuage-device-farm/internal/usecase"
)

// devstack は手元で擬似デバイス（TCP エコー + 模擬 mDNS）・中継役・JWKS・予約サーバーをまとめて起動する開発用コマンドである。
// 本番のサーバー・実機・SPIRE・DB には一切触れない。
func main() {
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	listenAddr := flag.String("listen", "127.0.0.1:8080", "予約サーバー待ち受けアドレス")
	staticDir := flag.String("static", "", "ビルド済み frontend/dist のパス")
	jwtDir := flag.String("jwt-dir", "", "手元検証用 JWT ファイルの出力先（未指定時は起動ごとに一時ディレクトリを作成）")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	resolvedJWTDir := *jwtDir
	createdTempJWTDir := false
	if resolvedJWTDir == "" {
		var err error
		resolvedJWTDir, err = os.MkdirTemp("", "nuage-device-farm-dev-*")
		if err != nil {
			logger.Error("一時 jwt-dir を作れない", "err", err)
			os.Exit(1)
		}
		createdTempJWTDir = true
	} else if err := os.MkdirAll(resolvedJWTDir, 0o700); err != nil {
		logger.Error("jwt-dir を作れない", "err", err)
		os.Exit(1)
	}
	if createdTempJWTDir {
		defer os.RemoveAll(resolvedJWTDir)
	}

	// 1. テスト用 JWKS と JWT-SVID 発行器
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		logger.Error("鍵生成失敗", "err", err)
		os.Exit(1)
	}
	xb := make([]byte, 32)
	yb := make([]byte, 32)
	key.PublicKey.X.FillBytes(xb)
	key.PublicKey.Y.FillBytes(yb)
	jwksSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []map[string]any{{
				"kty": "EC", "kid": "dev-kid", "use": "sig", "alg": "ES256", "crv": "P-256",
				"x": base64.RawURLEncoding.EncodeToString(xb),
				"y": base64.RawURLEncoding.EncodeToString(yb),
			}},
		})
	}))
	defer jwksSrv.Close()

	sign := func(sub, aud string) string {
		tok := jwt.NewWithClaims(jwt.SigningMethodES256, jwt.RegisteredClaims{
			Subject:   sub,
			Audience:  jwt.ClaimStrings{aud},
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(2 * time.Hour)),
		})
		tok.Header["kid"] = "dev-kid"
		s, err := tok.SignedString(key)
		if err != nil {
			panic(err)
		}
		return s
	}

	cliJWTPath := filepath.Join(resolvedJWTDir, "cli.jwt")
	srvJWTPath := filepath.Join(resolvedJWTDir, "server.jwt")
	_ = os.WriteFile(cliJWTPath, []byte(sign("spiffe://nuage/host/atelier/device-farm", "device-farm")), 0o600)
	_ = os.WriteFile(srvJWTPath, []byte(sign("spiffe://nuage/ns/nuage-device-farm/sa/device-farm-server", "device-farm-relay")), 0o600)

	// 2. 擬似デバイス (TCP エコーサーバー)
	echoLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		logger.Error("擬似デバイス待ち受け失敗", "err", err)
		os.Exit(1)
	}
	defer echoLn.Close()
	echoPort := echoLn.Addr().(*net.TCPAddr).Port
	go func() {
		for {
			conn, err := echoLn.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}(conn)
		}
	}()

	// 3. 模擬 mDNS 応答サーバー (vertfx-1/2/3/5.local を 127.0.0.1 で返す。vertfx-4.local は無応答)
	mdnsConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
	if err != nil {
		logger.Error("模擬 mDNS 待ち受け失敗", "err", err)
		os.Exit(1)
	}
	defer mdnsConn.Close()
	mdnsPort := mdnsConn.LocalAddr().(*net.UDPAddr).Port
	go serveFakeMDNS(mdnsConn, map[string]net.IP{
		"vertfx-1.local": net.ParseIP("127.0.0.1").To4(),
		"vertfx-2.local": net.ParseIP("127.0.0.1").To4(),
		"vertfx-3.local": net.ParseIP("127.0.0.1").To4(),
		"vertfx-5.local": net.ParseIP("127.0.0.1").To4(),
	})

	// 4. 手元専用ポリシー（127.0.0.1/32 と擬似ポートのみ）
	policy := domain.Policy{
		AllowedSuffixes: []string{".local"},
		AllowedCIDRs:    []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")},
		Networks: map[string]domain.NetworkPolicySpec{
			"lan": {
				Name:         "lan",
				MDNSScanCIDR: netip.MustParsePrefix("127.0.0.1/32"),
			},
		},
		DeviceTypes: map[string]domain.DeviceTypePolicy{
			"raspberry-pi-5": {
				AllowedPorts: []int{echoPort},
				HealthChecks: []domain.HealthCheckSpec{{Type: domain.HealthCheckTCP, Port: echoPort}},
			},
		},
	}
	callers, _ := domain.NewCallerAllowlist([]domain.CallerIdentity{
		{SPIFFEID: "spiffe://nuage/host/atelier/device-farm", AllowedApps: []string{"vertfx", "demo"}},
	})

	// 5. 中継役起動
	resolver := mdns.NewResolver(
		policy,
		netip.MustParsePrefix("127.0.0.1/32"),
		mdns.WithPort(mdnsPort),
		mdns.WithTimeout(300*time.Millisecond),
		mdns.WithNetworkName("lan"),
		mdns.WithScanHosts([]netip.Addr{netip.MustParseAddr("127.0.0.1")}),
	)
	dialer := tcpdial.NewDialer(policy, 2*time.Second)
	relayVerifier := spiffe.NewVerifier(jwksSrv.URL, "device-farm-relay")
	relaySvc := usecase.NewRelay(policy, []string{"spiffe://nuage/ns/nuage-device-farm/sa/device-farm-server"}, relayVerifier, resolver, dialer, dialer)
	relaySrv := httptest.NewServer(relayhttp.NewRouter(relaySvc, "lan"))
	defer relaySrv.Close()

	// 6. 予約サーバー起動（インメモリストア）
	store := memory.NewStore()
	srvVerifier := spiffe.NewVerifier(jwksSrv.URL, "device-farm")
	fwdHub := hub.New()
	rc := relayclient.NewClient(policy, srvJWTPath, relaySrv.URL)
	svc := usecase.NewServer(store, store.LeaseRepo(), store.ReservationRepo(), rc, fwdHub, srvVerifier, usecase.ServerOptions{
		Policy:  policy,
		Callers: callers,
		IdleTTL: 60 * time.Minute,
	})

	// 初期デモデータ: 台 4 つ・使用中・予約（時間帯 / 返すまで）・要確認・落ちた台・順番待ちを一度に見えるようにする。
	now := time.Now().Truncate(time.Minute)
	demoHash := func(seed string) []byte {
		h := sha256.Sum256([]byte(seed))
		return h[:]
	}
	dev1, err := svc.CreateDevice(ctx, usecase.DeviceInput{
		Name:       "vertfx-1",
		Hostname:   "vertfx-1.local",
		DeviceType: "raspberry-pi-5",
		Tags:       []string{"vertfx-pi", "perf"},
		Network:    "lan",
	})
	if err == nil {
		// vertfx-1 だけ登録済みの時点で借り、同じ vertfx-pi タグを持つ 4 台すべてが非空きになる構成にする。
		_, _ = store.LeaseRepo().TryAcquire(ctx, usecase.AcquireTxInput{
			LeaseID:        "demo-lease-1",
			App:            "vertfx",
			Branch:         "feat/looper",
			RequestedTags:  []string{"vertfx-pi"},
			CallerSPIFFEID: "spiffe://nuage/host/atelier/device-farm",
			RequestID:      "demo-req-1",
			SecretHash:     demoHash("demo-lease-secret-1"),
			Now:            now.Add(-45 * time.Minute),
			IdleTTL:        90 * time.Minute,
		})
	}
	dev2, _ := svc.CreateDevice(ctx, usecase.DeviceInput{
		Name:       "vertfx-2",
		Hostname:   "vertfx-2.local",
		DeviceType: "raspberry-pi-5",
		Tags:       []string{"vertfx-pi", "main"},
		Network:    "lan",
	})
	dev3, _ := svc.CreateDevice(ctx, usecase.DeviceInput{
		Name:       "vertfx-3",
		Hostname:   "vertfx-3.local",
		DeviceType: "raspberry-pi-5",
		Tags:       []string{"vertfx-pi"},
		Network:    "lan",
	})
	_, _ = svc.CreateDevice(ctx, usecase.DeviceInput{
		Name:       "vertfx-4",
		Hostname:   "vertfx-4.local",
		DeviceType: "raspberry-pi-5",
		Tags:       []string{"vertfx-pi"},
		Network:    "lan",
	})

	// 1 台目に将来の時間帯予約
	if dev1.ID != "" {
		r1End := now.Add(4 * time.Hour)
		_, _ = store.ReservationRepo().Create(ctx, domain.Reservation{
			ID:         "demo-res-1",
			DeviceID:   dev1.ID,
			ReservedBy: "sato",
			Note:       "ファーム検証",
			Mode:       domain.ReservationWindow,
			StartsAt:   now.Add(2 * time.Hour),
			EndsAt:     &r1End,
			CreatedAt:  now.Add(-20 * time.Minute),
		})
	}
	// 2 台目に「返すまで」の予約
	if dev2.ID != "" {
		_, _ = store.ReservationRepo().Create(ctx, domain.Reservation{
			ID:         "demo-res-2",
			DeviceID:   dev2.ID,
			ReservedBy: "k-wa-wa",
			Note:       "普段使い",
			Mode:       domain.ReservationUntilReleased,
			StartsAt:   now.Add(-30 * time.Minute),
			CreatedAt:  now.Add(-30 * time.Minute),
		})
	}
	// 3 台目を要確認＋将来の時間帯予約にする
	if dev3.ID != "" {
		_, _ = store.SetNeedsAttention(ctx, dev3.ID, true, "返却されずにタイムアウト失効したため確認が必要", now.Add(-15*time.Minute))
		r3End := now.Add(7 * time.Hour)
		_, _ = store.ReservationRepo().Create(ctx, domain.Reservation{
			ID:         "demo-res-3",
			DeviceID:   dev3.ID,
			ReservedBy: "tanaka",
			Note:       "音質回帰",
			Mode:       domain.ReservationWindow,
			StartsAt:   now.Add(5 * time.Hour),
			EndsAt:     &r3End,
			CreatedAt:  now.Add(-10 * time.Minute),
		})
	}
	// 順番待ち 2 件
	_, _, _ = store.LeaseRepo().Enqueue(ctx, domain.QueueEntry{
		ID:              "demo-queue-1",
		App:             "vertfx",
		Branch:          "fix/usb-audio",
		RequestedTags:   []string{"vertfx-pi"},
		CallerSPIFFEID:  "spiffe://nuage/host/atelier/device-farm",
		RequestID:       "demo-qreq-1",
		QueueSecretHash: demoHash("demo-qsecret-1"),
		Status:          domain.QueueWaiting,
		HeartbeatAt:     now,
		CreatedAt:       now.Add(-12 * time.Minute),
		UpdatedAt:       now,
	})
	_, _, _ = store.LeaseRepo().Enqueue(ctx, domain.QueueEntry{
		ID:              "demo-queue-2",
		App:             "vertfx",
		Branch:          "feat/eq-preset",
		RequestedTags:   []string{"vertfx-pi"},
		CallerSPIFFEID:  "spiffe://nuage/host/atelier/device-farm",
		RequestID:       "demo-qreq-2",
		QueueSecretHash: demoHash("demo-qsecret-2"),
		Status:          domain.QueueWaiting,
		HeartbeatAt:     now,
		CreatedAt:       now.Add(-4 * time.Minute),
		UpdatedAt:       now,
	})

	worker := batch.NewWorker(svc, 30*time.Second, 2*time.Second, logger)
	go worker.Run(ctx)

	router := httpadapter.NewRouter(svc, *staticDir)
	httpSrv := &http.Server{Addr: *listenAddr, Handler: router, ReadHeaderTimeout: 10 * time.Second}

	fmt.Printf("手元デモ環境が起動した:\n")
	fmt.Printf("  Web UI / API : http://%s\n", *listenAddr)
	fmt.Printf("  擬似デバイス : vertfx-1..3.local (echo port %d), vertfx-4.local (無応答), 未登録候補 vertfx-5.local\n", echoPort)
	fmt.Printf("  CLI JWT      : %s\n", cliJWTPath)
	fmt.Printf("例:\n")
	fmt.Printf("  DEVICE_FARM_SERVER_URL=http://%s DEVICE_FARM_JWT_FILE=%s go run ./cmd/dfarm acquire --app demo --branch main --tag vertfx-pi --json\n", *listenAddr, cliJWTPath)

	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
	}()
	if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		logger.Error("サーバーエラー", "err", err)
		os.Exit(1)
	}
}

func serveFakeMDNS(conn *net.UDPConn, hosts map[string]net.IP) {
	buf := make([]byte, 2048)
	for {
		n, addr, err := conn.ReadFromUDP(buf)
		if err != nil {
			return
		}
		if n < 12 {
			continue
		}
		txID := binary.BigEndian.Uint16(buf[0:2])
		qName, next, ok := decodeNameSimple(buf[:n], 12)
		if !ok || next+4 > n {
			continue
		}
		qType := binary.BigEndian.Uint16(buf[next : next+2])
		if qType == 1 {
			if ip, found := hosts[qName]; found {
				resp := buildAResp(txID, qName, ip)
				_, _ = conn.WriteToUDP(resp, addr)
			}
		} else if qType == 12 && qName == "_ssh._tcp.local" {
			resp := buildDiscoveryResp(txID, hosts)
			_, _ = conn.WriteToUDP(resp, addr)
		}
	}
}

func decodeNameSimple(msg []byte, off int) (string, int, bool) {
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

func encodeNameSimple(name string) []byte {
	var out []byte
	for _, label := range strings.Split(strings.TrimSuffix(name, "."), ".") {
		out = append(out, byte(len(label)))
		out = append(out, []byte(label)...)
	}
	out = append(out, 0)
	return out
}

func buildAResp(txID uint16, name string, ip net.IP) []byte {
	pkt := make([]byte, 12)
	binary.BigEndian.PutUint16(pkt[0:2], txID)
	binary.BigEndian.PutUint16(pkt[2:4], 0x8400)
	binary.BigEndian.PutUint16(pkt[6:8], 1)
	pkt = append(pkt, encodeNameSimple(name)...)
	var meta [10]byte
	binary.BigEndian.PutUint16(meta[0:2], 1)
	binary.BigEndian.PutUint16(meta[2:4], 1)
	binary.BigEndian.PutUint32(meta[4:8], 120)
	binary.BigEndian.PutUint16(meta[8:10], 4)
	pkt = append(pkt, meta[:]...)
	pkt = append(pkt, ip.To4()...)
	return pkt
}

func buildDiscoveryResp(txID uint16, hosts map[string]net.IP) []byte {
	pkt := make([]byte, 12)
	binary.BigEndian.PutUint16(pkt[0:2], txID)
	binary.BigEndian.PutUint16(pkt[2:4], 0x8400)
	binary.BigEndian.PutUint16(pkt[6:8], uint16(1+len(hosts)))
	pkt = append(pkt, encodeNameSimple("_ssh._tcp.local")...)
	ptrTarget := encodeNameSimple("fake._ssh._tcp.local")
	var meta [10]byte
	binary.BigEndian.PutUint16(meta[0:2], 12)
	binary.BigEndian.PutUint16(meta[2:4], 1)
	binary.BigEndian.PutUint32(meta[4:8], 120)
	binary.BigEndian.PutUint16(meta[8:10], uint16(len(ptrTarget)))
	pkt = append(pkt, meta[:]...)
	pkt = append(pkt, ptrTarget...)
	for name, ip := range hosts {
		pkt = append(pkt, encodeNameSimple(name)...)
		var am [10]byte
		binary.BigEndian.PutUint16(am[0:2], 1)
		binary.BigEndian.PutUint16(am[2:4], 1)
		binary.BigEndian.PutUint32(am[4:8], 120)
		binary.BigEndian.PutUint16(am[8:10], 4)
		pkt = append(pkt, am[:]...)
		pkt = append(pkt, ip.To4()...)
	}
	return pkt
}
