package batch_test

import (
	"context"
	"io"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/k-wa-wa/nuage-device-farm/internal/adapter/batch"
	"github.com/k-wa-wa/nuage-device-farm/internal/domain"
	"github.com/k-wa-wa/nuage-device-farm/internal/infra/hub"
	"github.com/k-wa-wa/nuage-device-farm/internal/infra/memory"
	"github.com/k-wa-wa/nuage-device-farm/internal/usecase"
)

type slowHealthRelay struct {
	mu      sync.Mutex
	hanging bool
}

func (r *slowHealthRelay) CheckHealth(ctx context.Context, _, _, _ string) (usecase.HealthCheckResult, error) {
	r.mu.Lock()
	h := r.hanging
	r.mu.Unlock()
	if h {
		select {
		case <-ctx.Done():
			return usecase.HealthCheckResult{}, ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
	return usecase.HealthCheckResult{Healthy: true, Message: "正常"}, nil
}
func (r *slowHealthRelay) Discover(context.Context, string) ([]domain.DiscoveredDevice, error) {
	return nil, nil
}
func (r *slowHealthRelay) DialForward(context.Context, string, string, string, int) (io.ReadWriteCloser, error) {
	return nil, domain.ErrNotFound
}

type noopVerifier struct{}

func (noopVerifier) Verify(context.Context, string) (string, error) {
	return "spiffe://nuage/host/atelier/device-farm", nil
}

func TestWorkerReconcileNotBlockedBySlowHealthCheck(t *testing.T) {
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
	caller := domain.CallerIdentity{SPIFFEID: "spiffe://nuage/host/atelier/device-farm", AllowedApps: []string{"vertfx"}}
	callers, _ := domain.NewCallerAllowlist([]domain.CallerIdentity{caller})

	relay := &slowHealthRelay{}
	store := memory.NewStore()
	var mu sync.Mutex
	cur := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	now := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return cur
	}
	advance := func(d time.Duration) {
		mu.Lock()
		cur = cur.Add(d)
		mu.Unlock()
	}

	svc := usecase.NewServer(store, store.LeaseRepo(), store.ReservationRepo(), relay, hub.New(), noopVerifier{}, usecase.ServerOptions{
		Policy:  policy,
		Callers: callers,
		IdleTTL: 10 * time.Minute,
		Now:     now,
	})
	dev, err := svc.CreateDevice(context.Background(), usecase.DeviceInput{
		Name: "pi-1", Hostname: "pi-1.local", DeviceType: "raspberry-pi-5", Tags: []string{"vertfx-pi"}, Network: "lan",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AcquireLease(context.Background(), usecase.AcquireInput{
		App: "vertfx", Branch: "main", Tags: []string{"vertfx-pi"}, Caller: caller,
	}); err != nil {
		t.Fatal(err)
	}

	// ここからは死活監視が 5 秒詰まる状態にする
	relay.mu.Lock()
	relay.hanging = true
	relay.mu.Unlock()

	advance(11 * time.Minute)
	w := batch.NewWorker(svc, 5*time.Second, 30*time.Millisecond, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Run(ctx)

	deadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) {
		d, err := store.GetByID(context.Background(), dev.ID)
		if err == nil && d.NeedsAttention {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("expected reconcile to expire lease promptly even while health check hangs")
}
