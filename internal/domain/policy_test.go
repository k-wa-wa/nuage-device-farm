package domain_test

import (
	"net/netip"
	"testing"
	"time"

	"github.com/k-wa-wa/nuage-device-farm/internal/domain"
)

func samplePolicy() domain.Policy {
	return domain.Policy{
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
}

func TestPolicyValidationAndTargets(t *testing.T) {
	p := samplePolicy()
	if err := p.Validate(); err != nil {
		t.Fatalf("valid policy failed: %v", err)
	}

	t.Run("許可対象のみ通す", func(t *testing.T) {
		norm, err := p.ValidateTarget("VertFX-1.local.", "raspberry-pi-5", 22)
		if err != nil || norm != "vertfx-1.local" {
			t.Fatalf("unexpected result: norm=%q err=%v", norm, err)
		}
		if _, err := p.ValidateTarget("vertfx-1.local", "raspberry-pi-5", 8787); err != nil {
			t.Fatalf("port 8787 should be allowed: %v", err)
		}
	})

	t.Run("IPリテラル・別サフィックス・許可外ポート・許可外CIDRを拒む", func(t *testing.T) {
		if _, err := p.ValidateHostname("192.168.1.10"); err == nil {
			t.Fatal("IP literal must be denied")
		}
		if _, err := p.ValidateHostname("example.com"); err == nil {
			t.Fatal("non-.local suffix must be denied")
		}
		if _, err := p.ValidateTarget("vertfx-1.local", "raspberry-pi-5", 8080); err == nil {
			t.Fatal("disallowed port must be denied")
		}
		if _, err := p.ValidateTarget("vertfx-1.local", "unknown-type", 22); err == nil {
			t.Fatal("unknown device type must be denied")
		}
		if p.IsAddrAllowed(netip.MustParseAddr("10.0.0.1")) {
			t.Fatal("address outside allowed CIDR must be denied")
		}
		if !p.IsAddrAllowed(netip.MustParseAddr("192.168.1.125")) {
			t.Fatal("address inside allowed CIDR must be allowed")
		}
		if p.IsPrefixAllowed(netip.MustParsePrefix("192.168.0.0/16")) {
			t.Fatal("broader CIDR must be denied")
		}
	})

	t.Run("空ポリシーはエラーにする", func(t *testing.T) {
		empty := domain.Policy{}
		if err := empty.Validate(); err == nil {
			t.Fatal("empty policy must fail validation")
		}
	})
}

func TestReservationOverlap(t *testing.T) {
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	end1 := base.Add(time.Hour)
	r1 := domain.Reservation{StartsAt: base, EndsAt: &end1}

	end2 := base.Add(2 * time.Hour)
	rAdjacent := domain.Reservation{StartsAt: end1, EndsAt: &end2}
	if r1.Overlaps(rAdjacent) {
		t.Fatal("adjacent window reservations must not overlap")
	}

	mid := base.Add(30 * time.Minute)
	rOverlap := domain.Reservation{StartsAt: mid, EndsAt: &end2}
	if !r1.Overlaps(rOverlap) {
		t.Fatal("overlapping window reservations must overlap")
	}

	rOpen := domain.Reservation{StartsAt: mid, EndsAt: nil}
	if !r1.Overlaps(rOpen) || !rOpen.Overlaps(rAdjacent) {
		t.Fatal("until_released reservation must overlap later windows")
	}
}
