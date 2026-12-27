package mdns_test

import (
	"context"
	"encoding/binary"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/k-wa-wa/nuage-device-farm/internal/domain"
	"github.com/k-wa-wa/nuage-device-farm/internal/infra/mdns"
)

func TestResolverRejectsOutOfRangeAnswerIP(t *testing.T) {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	port := conn.LocalAddr().(*net.UDPAddr).Port

	go func() {
		buf := make([]byte, 2048)
		n, addr, err := conn.ReadFromUDP(buf)
		if err != nil || n < 12 {
			return
		}
		txID := binary.BigEndian.Uint16(buf[0:2])
		pkt := make([]byte, 12)
		binary.BigEndian.PutUint16(pkt[0:2], txID)
		binary.BigEndian.PutUint16(pkt[2:4], 0x8400)
		binary.BigEndian.PutUint16(pkt[6:8], 1)
		for _, label := range strings.Split("spoof.local", ".") {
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
		// 許可範囲 (127.0.0.1/32) 外の IP を返す
		pkt = append(pkt, 10, 0, 0, 99)
		_, _ = conn.WriteToUDP(pkt, addr)
	}()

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

	resolver := mdns.NewResolver(
		policy,
		netip.MustParsePrefix("127.0.0.1/32"),
		mdns.WithPort(port),
		mdns.WithTimeout(200*time.Millisecond),
		mdns.WithScanHosts([]netip.Addr{netip.MustParseAddr("127.0.0.1")}),
	)

	if _, err := resolver.Resolve(context.Background(), "spoof.local"); err == nil {
		t.Fatal("expected out-of-range mDNS answer IP to be rejected")
	}
}
