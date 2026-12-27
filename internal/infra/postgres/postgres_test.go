package postgres_test

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/k-wa-wa/nuage-device-farm/internal/domain"
	"github.com/k-wa-wa/nuage-device-farm/internal/infra/hub"
	"github.com/k-wa-wa/nuage-device-farm/internal/infra/postgres"
	"github.com/k-wa-wa/nuage-device-farm/internal/usecase"
)

type stubVerifier struct{}

func (stubVerifier) Verify(context.Context, string) (string, error) {
	return "spiffe://nuage/host/atelier/device-farm", nil
}

func openTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()

	dsn := os.Getenv("TEST_POSTGRES_DSN")
	if dsn == "" {
		initdb, err1 := exec.LookPath("initdb")
		pgCtl, err2 := exec.LookPath("pg_ctl")
		if err1 != nil || err2 != nil {
			if os.Getenv("CI") != "" || os.Getenv("REQUIRE_POSTGRES_TEST") != "" {
				t.Fatalf("CI/必須実行なのに TEST_POSTGRES_DSN も initdb/pg_ctl も無い: err1=%v err2=%v", err1, err2)
			}
			t.Skip("TEST_POSTGRES_DSN も initdb/pg_ctl も無いため PostgreSQL 実物試験をスキップする")
		}
		tmp := t.TempDir()
		dataDir := filepath.Join(tmp, "pgdata")
		sockDir := filepath.Join(tmp, "sock")
		if err := os.MkdirAll(sockDir, 0o700); err != nil {
			t.Fatal(err)
		}
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := ln.Addr().(*net.TCPAddr).Port
		_ = ln.Close()

		cmd := exec.Command(initdb, "-D", dataDir, "-U", "dfarm", "--auth=trust", "--encoding=UTF8", "--no-locale")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("initdb failed: %v\n%s", err, out)
		}
		logFile := filepath.Join(tmp, "pg.log")
		opts := fmt.Sprintf("-p %d -k %s -h 127.0.0.1 -c listen_addresses=127.0.0.1", port, sockDir)
		start := exec.Command(pgCtl, "-D", dataDir, "-l", logFile, "-o", opts, "start")
		if out, err := start.CombinedOutput(); err != nil {
			t.Fatalf("pg_ctl start failed: %v\n%s", err, out)
		}
		t.Cleanup(func() {
			stop := exec.Command(pgCtl, "-D", dataDir, "stop", "-m", "immediate")
			_ = stop.Run()
		})
		dsn = fmt.Sprintf("postgres://dfarm@127.0.0.1:%d/postgres?sslmode=disable", port)
	}

	pool, err := postgres.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("postgres.Connect failed: %v", err)
	}
	t.Cleanup(pool.Close)

	if err := postgres.Migrate(ctx, pool); err != nil {
		t.Fatalf("postgres.Migrate failed: %v", err)
	}
	// 各テストごとに全テーブルを空にする
	if _, err := pool.Exec(ctx, `TRUNCATE TABLE wait_queue, reservations, leases, devices CASCADE`); err != nil {
		t.Fatalf("truncate failed: %v", err)
	}
	return pool
}

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)}
}
func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

type pgTestHarness struct {
	pool     *pgxpool.Pool
	svc      *usecase.Server
	devRepo  *postgres.DeviceRepo
	leaseRep *postgres.LeaseRepo
	resRepo  *postgres.ReservationRepo
	clock    *fakeClock
	caller   domain.CallerIdentity
}

func newHarness(t *testing.T) *pgTestHarness {
	t.Helper()
	pool := openTestPool(t)
	clock := newFakeClock()
	policy := domain.Policy{
		AllowedSuffixes: []string{".local"},
		AllowedCIDRs:    []netip.Prefix{netip.MustParsePrefix("192.168.1.0/24")},
		Networks: map[string]domain.NetworkPolicySpec{
			"lan": {Name: "lan", MDNSScanCIDR: netip.MustParsePrefix("192.168.1.0/24")},
		},
		DeviceTypes: map[string]domain.DeviceTypePolicy{
			"raspberry-pi-5": {
				AllowedPorts: []int{22, 8787},
				HealthChecks: []domain.HealthCheckSpec{{Type: domain.HealthCheckTCP, Port: 22}},
			},
		},
	}
	caller := domain.CallerIdentity{SPIFFEID: "spiffe://nuage/host/atelier/device-farm", AllowedApps: []string{"vertfx"}}
	callers, err := domain.NewCallerAllowlist([]domain.CallerIdentity{caller})
	if err != nil {
		t.Fatal(err)
	}
	devRepo := postgres.NewDeviceRepo(pool)
	leaseRepo := postgres.NewLeaseRepo(pool)
	resRepo := postgres.NewReservationRepo(pool)
	svc := usecase.NewServer(devRepo, leaseRepo, resRepo, pgRelayStub{}, hub.New(), stubVerifier{}, usecase.ServerOptions{
		Policy:        policy,
		Callers:       callers,
		IdleTTL:       60 * time.Minute,
		QueueWaitTTL:  5 * time.Minute,
		QueueClaimTTL: 2 * time.Minute,
		Now:           clock.Now,
	})
	return &pgTestHarness{
		pool:     pool,
		svc:      svc,
		devRepo:  devRepo,
		leaseRep: leaseRepo,
		resRepo:  resRepo,
		clock:    clock,
		caller:   caller,
	}
}

func TestPostgresConcurrentAcquireStress(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	for i := 1; i <= 4; i++ {
		_, err := h.svc.CreateDevice(ctx, usecase.DeviceInput{
			Name:       fmt.Sprintf("pi-%d", i),
			Hostname:   fmt.Sprintf("pi-%d.local", i),
			DeviceType: "raspberry-pi-5",
			Tags:       []string{"vertfx-pi"},
			Network:    "lan",
		})
		if err != nil {
			t.Fatalf("CreateDevice %d failed: %v", i, err)
		}
	}

	const rounds = 40
	const workers = 8
	for round := 0; round < rounds; round++ {
		var leased atomic.Int32
		var queued atomic.Int32
		var errCount atomic.Int32
		var leasedOutputs sync.Mutex
		var toRelease []usecase.AcquireOutput

		start := make(chan struct{})
		var wg sync.WaitGroup
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				out, err := h.svc.AcquireLease(ctx, usecase.AcquireInput{
					App:    "vertfx",
					Branch: fmt.Sprintf("r%d-w%d", round, idx),
					Tags:   []string{"vertfx-pi"},
					Caller: h.caller,
				})
				if err != nil {
					t.Errorf("round %d worker %d unexpected error: %v", round, idx, err)
					errCount.Add(1)
					return
				}
				if out.Queued {
					queued.Add(1)
				} else {
					leased.Add(1)
					leasedOutputs.Lock()
					toRelease = append(toRelease, out)
					leasedOutputs.Unlock()
				}
			}(w)
		}
		close(start)
		wg.Wait()

		if errCount.Load() != 0 || leased.Load() != 4 || queued.Load() != 4 {
			t.Fatalf("round %d: got leased=%d queued=%d errs=%d (want 4, 4, 0)",
				round, leased.Load(), queued.Load(), errCount.Load())
		}

		// 次ラウンドに向けて全テーブルの貸出・待ちを解放する
		for _, out := range toRelease {
			if _, err := h.svc.ReleaseLease(ctx, h.caller, out.Lease.ID, out.LeaseSecret); err != nil {
				t.Fatalf("release failed: %v", err)
			}
		}
		if _, err := h.pool.Exec(ctx, `DELETE FROM wait_queue`); err != nil {
			t.Fatalf("clear wait_queue failed: %v", err)
		}
	}
}

func TestPostgresQueueExpiryAndCancel(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	_, err := h.svc.CreateDevice(ctx, usecase.DeviceInput{
		Name: "pi-1", Hostname: "pi-1.local", DeviceType: "raspberry-pi-5", Tags: []string{"vertfx-pi"}, Network: "lan",
	})
	if err != nil {
		t.Fatal(err)
	}

	first, err := h.svc.AcquireLease(ctx, usecase.AcquireInput{App: "vertfx", Branch: "first", Tags: []string{"vertfx-pi"}, Caller: h.caller})
	if err != nil || first.Queued {
		t.Fatalf("first acquire failed: queued=%v err=%v", first.Queued, err)
	}

	// 放置された waiting は 5 分で失効する
	abandoned, err := h.svc.AcquireLease(ctx, usecase.AcquireInput{App: "vertfx", Branch: "abandoned", Tags: []string{"vertfx-pi"}, Caller: h.caller})
	if err != nil || !abandoned.Queued {
		t.Fatalf("expected queued, got %+v err=%v", abandoned, err)
	}
	// 生存確認している waiting は生きる
	alive, err := h.svc.AcquireLease(ctx, usecase.AcquireInput{App: "vertfx", Branch: "alive", Tags: []string{"vertfx-pi"}, Caller: h.caller})
	if err != nil || !alive.Queued {
		t.Fatalf("expected queued, got %+v err=%v", alive, err)
	}

	h.clock.Advance(4 * time.Minute)
	if _, _, err := h.svc.GetQueueStatus(ctx, h.caller, alive.QueueEntry.ID, alive.QueueSecret); err != nil {
		t.Fatalf("heartbeat failed: %v", err)
	}
	h.clock.Advance(2 * time.Minute) // abandoned は 6 分無通信、alive は 2 分
	if _, err := h.svc.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	qAbandoned, _, err := h.leaseRep.GetQueueEntry(ctx, abandoned.QueueEntry.ID)
	if err != nil {
		t.Fatal(err)
	}
	if qAbandoned.Status != domain.QueueExpired {
		t.Fatalf("expected abandoned queue expired, got %s", qAbandoned.Status)
	}

	// 返却すると alive に割り当たるが、2 分間 claim しなければ失効して台が空く
	if _, err := h.svc.ReleaseLease(ctx, h.caller, first.Lease.ID, first.LeaseSecret); err != nil {
		t.Fatal(err)
	}
	qAlive, _, err := h.leaseRep.GetQueueEntry(ctx, alive.QueueEntry.ID)
	if err != nil {
		t.Fatal(err)
	}
	if qAlive.Status != domain.QueueAssigned {
		t.Fatalf("expected alive queue assigned, got %s", qAlive.Status)
	}

	h.clock.Advance(3 * time.Minute)
	// 新しい acquire は期限切れの割当を失効させてそのまま台を取れる
	next, err := h.svc.AcquireLease(ctx, usecase.AcquireInput{App: "vertfx", Branch: "next", Tags: []string{"vertfx-pi"}, Caller: h.caller})
	if err != nil || next.Queued {
		t.Fatalf("expected next acquire to succeed after claim expiry, got queued=%v err=%v", next.Queued, err)
	}
	qAliveAfter, _, err := h.leaseRep.GetQueueEntry(ctx, alive.QueueEntry.ID)
	if err != nil {
		t.Fatal(err)
	}
	if qAliveAfter.Status != domain.QueueExpired {
		t.Fatalf("expected assigned queue expired after claim deadline, got %s", qAliveAfter.Status)
	}
}

func TestPostgresClaimRejectsActiveReservation(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	dev, err := h.svc.CreateDevice(ctx, usecase.DeviceInput{
		Name: "pi-1", Hostname: "pi-1.local", DeviceType: "raspberry-pi-5", Tags: []string{"vertfx-pi"}, Network: "lan",
	})
	if err != nil {
		t.Fatal(err)
	}
	first, err := h.svc.AcquireLease(ctx, usecase.AcquireInput{App: "vertfx", Branch: "first", Tags: []string{"vertfx-pi"}, Caller: h.caller})
	if err != nil || first.Queued {
		t.Fatalf("first acquire failed: %v", err)
	}
	queued, err := h.svc.AcquireLease(ctx, usecase.AcquireInput{App: "vertfx", Branch: "queued", Tags: []string{"vertfx-pi"}, Caller: h.caller})
	if err != nil || !queued.Queued {
		t.Fatalf("expected queued, got %v", err)
	}
	// 返却して assigned 状態にする
	if _, err := h.svc.ReleaseLease(ctx, h.caller, first.Lease.ID, first.LeaseSecret); err != nil {
		t.Fatal(err)
	}

	// 1 秒後に始まる予約を入れる（Reconcile 前でも claim 時刻に予約が進行中になる）
	resStart := h.clock.Now().Add(1 * time.Second)
	resEnd := resStart.Add(30 * time.Minute)
	if _, err := h.resRepo.Create(ctx, domain.Reservation{
		ID: "res_active_test", DeviceID: dev.ID, ReservedBy: "k-wa-wa",
		Mode: domain.ReservationWindow, StartsAt: resStart, EndsAt: &resEnd, CreatedAt: h.clock.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	h.clock.Advance(2 * time.Second) // 予約開始の 1 秒後
	if _, err := h.svc.ClaimQueueEntry(ctx, h.caller, queued.QueueEntry.ID, queued.QueueSecret, ""); err == nil {
		t.Fatal("expected ClaimQueueEntry to fail during active reservation")
	}
	q, _, err := h.leaseRep.GetQueueEntry(ctx, queued.QueueEntry.ID)
	if err != nil {
		t.Fatal(err)
	}
	if q.Status != domain.QueueWaiting {
		t.Fatalf("expected queue entry reverted to waiting, got %s", q.Status)
	}
}

func TestPostgresDisableAndExpiryMarkNeedsAttentionAndUpdateBlockedWhileLeased(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	dev, err := h.svc.CreateDevice(ctx, usecase.DeviceInput{
		Name: "pi-1", Hostname: "pi-1.local", DeviceType: "raspberry-pi-5", Tags: []string{"vertfx-pi"}, Network: "lan",
	})
	if err != nil {
		t.Fatal(err)
	}
	acq, err := h.svc.AcquireLease(ctx, usecase.AcquireInput{App: "vertfx", Branch: "feat/a", Tags: []string{"vertfx-pi"}, Caller: h.caller})
	if err != nil || acq.Queued {
		t.Fatalf("acquire failed: %v", err)
	}

	// 貸出中はホスト名変更を拒む
	if _, err := h.svc.UpdateDevice(ctx, dev.ID, usecase.DeviceInput{
		Name: "pi-1", Hostname: "other-pi.local", DeviceType: "raspberry-pi-5", Tags: []string{"vertfx-pi"}, Network: "lan",
	}); err == nil {
		t.Fatal("expected UpdateDevice hostname change while leased to be rejected")
	}

	// 名前だけの変更は許可される
	if _, err := h.svc.UpdateDevice(ctx, dev.ID, usecase.DeviceInput{
		Name: "pi-1-renamed", Hostname: "pi-1.local", DeviceType: "raspberry-pi-5", Tags: []string{"vertfx-pi"}, Network: "lan",
	}); err != nil {
		t.Fatalf("expected name-only update to succeed, got %v", err)
	}

	// 貸出停止で切断したら要確認になる
	disabled, err := h.svc.SetDeviceDisabled(ctx, dev.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	if !disabled.NeedsAttention {
		t.Fatal("expected disabled leased device to be marked needs_attention")
	}
	if _, err := h.svc.SetDeviceDisabled(ctx, dev.ID, false); err != nil {
		t.Fatal(err)
	}
	// 要確認のままなので次の acquire は待ちになる
	blocked, err := h.svc.AcquireLease(ctx, usecase.AcquireInput{App: "vertfx", Branch: "feat/b", Tags: []string{"vertfx-pi"}, Caller: h.caller})
	if err != nil || !blocked.Queued {
		t.Fatalf("expected needs_attention device not to be leased, got queued=%v err=%v", blocked.Queued, err)
	}
	// 解除すると割当される
	if _, err := h.svc.AcknowledgeDevice(ctx, dev.ID); err != nil {
		t.Fatal(err)
	}
	claimed, err := h.svc.ClaimQueueEntry(ctx, h.caller, blocked.QueueEntry.ID, blocked.QueueSecret, "")
	if err != nil {
		t.Fatalf("expected claim to succeed after acknowledge, got %v", err)
	}

	// 予約開始での強制終了も要確認になる
	resStart := h.clock.Now().Add(10 * time.Minute)
	resEnd := resStart.Add(30 * time.Minute)
	if _, err := h.svc.CreateReservation(ctx, usecase.ReservationInput{
		DeviceID: dev.ID, ReservedBy: "human", Mode: domain.ReservationWindow, StartsAt: resStart, EndsAt: &resEnd,
	}); err != nil {
		t.Fatal(err)
	}
	shortened, err := h.leaseRep.GetByID(ctx, claimed.Lease.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !shortened.ExpiresAt.Equal(resStart) {
		t.Fatalf("expected expiry shortened to %v, got %v", resStart, shortened.ExpiresAt)
	}
	h.clock.Advance(10 * time.Minute)
	events, err := h.svc.Reconcile(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Reason != domain.LeaseEndReservationStarted {
		t.Fatalf("unexpected reconcile events: %+v", events)
	}
	after, err := h.devRepo.GetByID(ctx, dev.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !after.NeedsAttention {
		t.Fatal("expected preempted device to be marked needs_attention")
	}
}

func TestPostgresIdleTimeoutExpiryMarksNeedsAttention(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	dev, err := h.svc.CreateDevice(ctx, usecase.DeviceInput{
		Name: "pi-idle", Hostname: "pi-idle.local", DeviceType: "raspberry-pi-5", Tags: []string{"vertfx-pi"}, Network: "lan",
	})
	if err != nil {
		t.Fatal(err)
	}
	acq, err := h.svc.AcquireLease(ctx, usecase.AcquireInput{
		App: "vertfx", Branch: "feat/idle", Tags: []string{"vertfx-pi"}, Caller: h.caller,
	})
	if err != nil || acq.Queued {
		t.Fatalf("acquire failed: queued=%v err=%v", acq.Queued, err)
	}

	// 期限前に通信操作があれば延長され、元の期限を過ぎても失効しない
	h.clock.Advance(45 * time.Minute)
	if err := h.leaseRep.TouchActivity(ctx, acq.Lease.ID, h.clock.Now(), 60*time.Minute); err != nil {
		t.Fatalf("TouchActivity failed: %v", err)
	}
	h.clock.Advance(20 * time.Minute) // 開始から 65 分だが最終操作から 20 分
	events, err := h.svc.Reconcile(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 0 {
		t.Fatalf("expected active lease after TouchActivity, got ended=%+v", events)
	}

	// 最終操作から 61 分放置すると idle_timeout で失効し、要確認になる
	h.clock.Advance(41 * time.Minute)
	events, err = h.svc.Reconcile(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Status != domain.LeaseExpired || events[0].Reason != domain.LeaseEndIdleTimeout {
		t.Fatalf("expected idle_timeout expiration event, got %+v", events)
	}
	endedLease, err := h.leaseRep.GetByID(ctx, acq.Lease.ID)
	if err != nil {
		t.Fatal(err)
	}
	if endedLease.Status != domain.LeaseExpired || endedLease.EndedReason != domain.LeaseEndIdleTimeout || endedLease.EndedAt == nil {
		t.Fatalf("unexpected ended lease state: %+v", endedLease)
	}
	afterDev, err := h.devRepo.GetByID(ctx, dev.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !afterDev.NeedsAttention {
		t.Fatal("expected device to be marked needs_attention after idle_timeout")
	}

	// 要確認が解除されるまで次の貸出は順番待ちになる
	blocked, err := h.svc.AcquireLease(ctx, usecase.AcquireInput{
		App: "vertfx", Branch: "feat/after-idle", Tags: []string{"vertfx-pi"}, Caller: h.caller,
	})
	if err != nil || !blocked.Queued {
		t.Fatalf("expected needs_attention device not to be leased, got queued=%v err=%v", blocked.Queued, err)
	}

	// 解除すると順番待ちへ割り当たり、受取できる
	if _, err := h.svc.AcknowledgeDevice(ctx, dev.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.ClaimQueueEntry(ctx, h.caller, blocked.QueueEntry.ID, blocked.QueueSecret, ""); err != nil {
		t.Fatalf("expected claim to succeed after acknowledge, got %v", err)
	}
}

func TestPostgresRowLockDoesNotCauseFalseQueue(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	dev, err := h.svc.CreateDevice(ctx, usecase.DeviceInput{
		Name: "pi-lock", Hostname: "pi-lock.local", DeviceType: "raspberry-pi-5", Tags: []string{"vertfx-pi"}, Network: "lan",
	})
	if err != nil {
		t.Fatal(err)
	}

	// 別トランザクションで死活監視更新相当の一時的な行ロックを取る
	lockTx, err := h.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var lockedID string
	if err := lockTx.QueryRow(ctx, `SELECT id FROM devices WHERE id = $1 FOR UPDATE`, dev.ID).Scan(&lockedID); err != nil {
		_ = lockTx.Rollback(ctx)
		t.Fatal(err)
	}

	// 150ms 後にロックを解放する（500ms lock_timeout より十分に短い）
	go func() {
		time.Sleep(150 * time.Millisecond)
		_ = lockTx.Commit(ctx)
	}()

	acq, err := h.svc.AcquireLease(ctx, usecase.AcquireInput{
		App: "vertfx", Branch: "feat/lock-wait", Tags: []string{"vertfx-pi"}, Caller: h.caller,
	})
	if err != nil {
		t.Fatalf("AcquireLease failed: %v", err)
	}
	if acq.Queued || acq.Lease == nil || acq.Lease.DeviceID != dev.ID {
		t.Fatalf("expected available device to be leased after brief row lock, got queued=%v lease=%+v", acq.Queued, acq.Lease)
	}
}

func TestPostgresRequestIDIdempotentAcquireAndClaim(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	if _, err := h.svc.CreateDevice(ctx, usecase.DeviceInput{
		Name: "pi-idem", Hostname: "pi-idem.local", DeviceType: "raspberry-pi-5", Tags: []string{"vertfx-pi"}, Network: "lan",
	}); err != nil {
		t.Fatal(err)
	}

	// 1. acquire の再送は同じ貸出を返し、新しい秘密値へ更新される
	acq1, err := h.svc.AcquireLease(ctx, usecase.AcquireInput{
		App: "vertfx", Branch: "feat/idem", Tags: []string{"vertfx-pi"}, RequestID: "acq_test_1", Caller: h.caller,
	})
	if err != nil || acq1.Queued {
		t.Fatalf("first acquire failed: queued=%v err=%v", acq1.Queued, err)
	}
	acq2, err := h.svc.AcquireLease(ctx, usecase.AcquireInput{
		App: "vertfx", Branch: "feat/idem", Tags: []string{"vertfx-pi"}, RequestID: "acq_test_1", Caller: h.caller,
	})
	if err != nil || acq2.Queued {
		t.Fatalf("replay acquire failed: queued=%v err=%v", acq2.Queued, err)
	}
	if acq2.Lease.ID != acq1.Lease.ID {
		t.Fatalf("expected same lease ID on replay, got %s vs %s", acq2.Lease.ID, acq1.Lease.ID)
	}
	if acq2.LeaseSecret == acq1.LeaseSecret {
		t.Fatal("expected rotated lease secret on replay")
	}

	// 2. 空きが無いときの acquire 再送も同じ順番待ちを返す
	q1, err := h.svc.AcquireLease(ctx, usecase.AcquireInput{
		App: "vertfx", Branch: "feat/q-idem", Tags: []string{"vertfx-pi"}, RequestID: "acq_q_1", Caller: h.caller,
	})
	if err != nil || !q1.Queued {
		t.Fatalf("expected queued, got queued=%v err=%v", q1.Queued, err)
	}
	q2, err := h.svc.AcquireLease(ctx, usecase.AcquireInput{
		App: "vertfx", Branch: "feat/q-idem", Tags: []string{"vertfx-pi"}, RequestID: "acq_q_1", Caller: h.caller,
	})
	if err != nil || !q2.Queued || q2.QueueEntry.ID != q1.QueueEntry.ID {
		t.Fatalf("expected same queue entry on replay, got %+v err=%v", q2, err)
	}

	// 3. 返却後、claim の応答喪失を模擬して同じ claim request_id で再送すると貸出を取り戻せる
	if _, err := h.svc.ReleaseLease(ctx, h.caller, acq2.Lease.ID, acq2.LeaseSecret); err != nil {
		t.Fatal(err)
	}
	c1, err := h.svc.ClaimQueueEntry(ctx, h.caller, q2.QueueEntry.ID, q2.QueueSecret, "clm_test_1")
	if err != nil {
		t.Fatalf("first claim failed: %v", err)
	}
	c2, err := h.svc.ClaimQueueEntry(ctx, h.caller, q2.QueueEntry.ID, q2.QueueSecret, "clm_test_1")
	if err != nil {
		t.Fatalf("replay claim failed: %v", err)
	}
	if c2.Lease.ID != c1.Lease.ID || c2.LeaseSecret == c1.LeaseSecret {
		t.Fatalf("expected same lease with rotated secret on claim replay, got %s/%s vs %s/%s",
			c2.Lease.ID, c2.LeaseSecret, c1.Lease.ID, c1.LeaseSecret)
	}
	// 別 request_id での再 claim は 409 相当エラーになる
	if _, err := h.svc.ClaimQueueEntry(ctx, h.caller, q2.QueueEntry.ID, q2.QueueSecret, "clm_other"); err == nil {
		t.Fatal("expected different claim request_id to be rejected")
	}
}
