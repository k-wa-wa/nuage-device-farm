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

func appendDNSName(pkt []byte, name string) []byte {
	for _, label := range strings.Split(strings.TrimSuffix(name, "."), ".") {
		pkt = append(pkt, byte(len(label)))
		pkt = append(pkt, []byte(label)...)
	}
	return append(pkt, 0)
}

func encodeDNSNameRaw(name string) []byte {
	return appendDNSName(nil, name)
}

func appendRR(pkt []byte, name string, rtype uint16, rdata []byte) []byte {
	pkt = appendDNSName(pkt, name)
	var meta [10]byte
	binary.BigEndian.PutUint16(meta[0:2], rtype)
	binary.BigEndian.PutUint16(meta[2:4], 1)
	binary.BigEndian.PutUint32(meta[4:8], 120)
	binary.BigEndian.PutUint16(meta[8:10], uint16(len(rdata)))
	pkt = append(pkt, meta[:]...)
	return append(pkt, rdata...)
}

func TestResolverPicksFirstAllowedARecord(t *testing.T) {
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
		binary.BigEndian.PutUint16(pkt[6:8], 2)
		// 先頭は許可範囲外、2 番目が許可範囲内
		pkt = appendRR(pkt, "dual.local", 1, []byte{172, 17, 0, 1})
		pkt = appendRR(pkt, "dual.local", 1, []byte{127, 0, 0, 1})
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

	got, err := resolver.Resolve(context.Background(), "dual.local")
	if err != nil {
		t.Fatalf("expected allowed second A record to resolve, got error: %v", err)
	}
	if got != netip.MustParseAddr("127.0.0.1") {
		t.Fatalf("expected 127.0.0.1, got %s", got)
	}
}

func TestDiscoverFollowsPTROnlyResponse(t *testing.T) {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	port := conn.LocalAddr().(*net.UDPAddr).Port

	go func() {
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
			// 質問名と質問種別を読む
			cur := 12
			var labels []string
			for cur < n {
				l := int(buf[cur])
				cur++
				if l == 0 {
					break
				}
				if cur+l > n {
					labels = nil
					break
				}
				labels = append(labels, string(buf[cur:cur+l]))
				cur += l
			}
			if len(labels) == 0 || cur+4 > n {
				continue
			}
			qName := strings.ToLower(strings.Join(labels, "."))
			qType := binary.BigEndian.Uint16(buf[cur : cur+2])

			if qType == 12 && qName == "_ssh._tcp.local" {
				// 付加レコード無しの PTR のみを返す
				pkt := make([]byte, 12)
				binary.BigEndian.PutUint16(pkt[0:2], txID)
				binary.BigEndian.PutUint16(pkt[2:4], 0x8400)
				binary.BigEndian.PutUint16(pkt[6:8], 1)
				pkt = appendRR(pkt, "_ssh._tcp.local", 12, encodeDNSNameRaw("pi-ptr._ssh._tcp.local"))
				_, _ = conn.WriteToUDP(pkt, addr)
			} else if qType == 33 && qName == "pi-ptr._ssh._tcp.local" {
				// 追加 SRV 問い合わせに対してホスト名を返す
				rdata := make([]byte, 6)
				binary.BigEndian.PutUint16(rdata[4:6], 22)
				rdata = append(rdata, encodeDNSNameRaw("pi-ptr.local")...)
				pkt := make([]byte, 12)
				binary.BigEndian.PutUint16(pkt[0:2], txID)
				binary.BigEndian.PutUint16(pkt[2:4], 0x8400)
				binary.BigEndian.PutUint16(pkt[6:8], 1)
				pkt = appendRR(pkt, "pi-ptr._ssh._tcp.local", 33, rdata)
				_, _ = conn.WriteToUDP(pkt, addr)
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
				AllowedPorts: []int{22},
				HealthChecks: []domain.HealthCheckSpec{{Type: domain.HealthCheckTCP, Port: 22}},
			},
		},
	}

	resolver := mdns.NewResolver(
		policy,
		netip.MustParsePrefix("127.0.0.1/32"),
		mdns.WithPort(port),
		mdns.WithTimeout(300*time.Millisecond),
		mdns.WithNetworkName("lan"),
		mdns.WithScanHosts([]netip.Addr{netip.MustParseAddr("127.0.0.1")}),
	)

	found, err := resolver.Discover(context.Background())
	if err != nil {
		t.Fatalf("Discover failed: %v", err)
	}
	if len(found) != 1 || found[0].Hostname != "pi-ptr.local" {
		t.Fatalf("expected pi-ptr.local from PTR followup SRV, got %+v", found)
	}
}
