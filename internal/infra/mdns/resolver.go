package mdns

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/k-wa-wa/nuage-device-farm/internal/domain"
)

const (
	dnsTypeA   uint16 = 1
	dnsTypePTR uint16 = 12
	dnsTypeSRV uint16 = 33
	dnsClassIN uint16 = 1
)

// Resolver は 5353/udp への直接ユニキャスト問い合わせで .local 名を解決・探索する。
// 応答の名前・回答アドレス・送信元アドレスが許可範囲内であることを検証し、結果をキャッシュする。
type Resolver struct {
	policy      domain.Policy
	scanCIDR    netip.Prefix
	port        int
	timeout     time.Duration
	networkName string
	scanHosts   []netip.Addr // テスト用（空なら scanCIDR を展開）

	mu    sync.RWMutex
	cache map[string]netip.Addr
}

// Option は Resolver の設定オプションである。
type Option func(*Resolver)

// WithPort は問い合わせ先 UDP ポートを上書きする（既定 5353）。
func WithPort(port int) Option {
	return func(r *Resolver) {
		if port > 0 && port <= 65535 {
			r.port = port
		}
	}
}

// WithTimeout は 1 回のスキャン待機時間を設定する（既定 3 秒）。
func WithTimeout(d time.Duration) Option {
	return func(r *Resolver) {
		if d > 0 {
			r.timeout = d
		}
	}
}

// WithNetworkName は探索結果に付与する網名を設定する。
func WithNetworkName(name string) Option {
	return func(r *Resolver) {
		r.networkName = name
	}
}

// WithScanHosts はテスト向けにスキャン対象アドレスを明示指定する。
// 指定アドレスも policy.IsAddrAllowed を満たさなければならない。
func WithScanHosts(hosts []netip.Addr) Option {
	return func(r *Resolver) {
		r.scanHosts = append([]netip.Addr(nil), hosts...)
	}
}

// NewResolver は mDNS 直接問い合わせリゾルバを生成する。
func NewResolver(policy domain.Policy, scanCIDR netip.Prefix, opts ...Option) *Resolver {
	r := &Resolver{
		policy:   policy,
		scanCIDR: scanCIDR.Masked(),
		port:     5353,
		timeout:  3 * time.Second,
		cache:    make(map[string]netip.Addr),
	}
	for _, opt := range opts {
		opt(r)
	}
	return r
}

// Resolve はホスト名を IP アドレスへ解決する。
// キャッシュにあればそれを返し、無ければ CIDR 内の全アドレスへ 5353/udp で A クエリを送信する。
func (r *Resolver) Resolve(ctx context.Context, hostname string) (netip.Addr, error) {
	norm, err := r.policy.ValidateHostname(hostname)
	if err != nil {
		return netip.Addr{}, err
	}

	r.mu.RLock()
	cached, ok := r.cache[norm]
	r.mu.RUnlock()
	if ok && r.policy.IsAddrAllowed(cached) {
		return cached, nil
	}

	targets := r.targets()
	if len(targets) == 0 {
		return netip.Addr{}, fmt.Errorf("%w: スキャン対象アドレスが無い", domain.ErrNotFound)
	}

	txID := randomTXID()
	query, err := buildQueryPacket(txID, norm, dnsTypeA)
	if err != nil {
		return netip.Addr{}, err
	}

	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: 0})
	if err != nil {
		return netip.Addr{}, fmt.Errorf("UDP ソケットを開けない: %w", err)
	}
	defer conn.Close()

	waitCtx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	go func() {
		<-waitCtx.Done()
		_ = conn.SetReadDeadline(time.Now())
	}()

	for _, ip := range targets {
		if !r.policy.IsAddrAllowed(ip) {
			continue
		}
		dst := &net.UDPAddr{IP: ip.AsSlice(), Port: r.port}
		_, _ = conn.WriteToUDP(query, dst)
	}

	buf := make([]byte, 4096)
	for {
		n, src, err := conn.ReadFromUDPAddrPort(buf)
		if err != nil {
			if errors.Is(ctx.Err(), context.Canceled) {
				return netip.Addr{}, ctx.Err()
			}
			return netip.Addr{}, fmt.Errorf("%w: %s の mDNS 応答が得られない", domain.ErrNotFound, norm)
		}
		srcAddr := src.Addr().Unmap()
		if !r.policy.IsAddrAllowed(srcAddr) {
			continue
		}
		addrs := parseAResponses(buf[:n], txID, norm)
		var matched netip.Addr
		for _, a := range addrs {
			if r.policy.IsAddrAllowed(a) {
				matched = a
				break
			}
		}
		if !matched.IsValid() {
			continue
		}
		r.mu.Lock()
		r.cache[norm] = matched
		r.mu.Unlock()
		return matched, nil
	}
}

// Invalidate は指定ホスト名のキャッシュを削除する（接続失敗時の再解決用）。
func (r *Resolver) Invalidate(hostname string) {
	norm := domain.NormalizeHostname(hostname)
	r.mu.Lock()
	delete(r.cache, norm)
	r.mu.Unlock()
}

// Discover は同じ網で mDNS に応答する機器を候補として収集する。
func (r *Resolver) Discover(ctx context.Context) ([]domain.DiscoveredDevice, error) {
	targets := r.targets()
	if len(targets) == 0 {
		return nil, nil
	}

	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: 0})
	if err != nil {
		return nil, fmt.Errorf("UDP ソケットを開けない: %w", err)
	}
	defer conn.Close()

	waitCtx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	go func() {
		<-waitCtx.Done()
		_ = conn.SetReadDeadline(time.Now())
	}()

	serviceQueries := []string{
		"_ssh._tcp.local",
		"_workstation._tcp.local",
		"_services._dns-sd._udp.local",
	}
	type querySpec struct {
		id     uint16
		packet []byte
	}
	var packets []querySpec
	for _, svc := range serviceQueries {
		id := randomTXID()
		pkt, err := buildQueryPacket(id, svc, dnsTypePTR)
		if err != nil {
			continue
		}
		packets = append(packets, querySpec{id: id, packet: pkt})
	}

	for _, ip := range targets {
		if !r.policy.IsAddrAllowed(ip) {
			continue
		}
		dst := &net.UDPAddr{IP: ip.AsSlice(), Port: r.port}
		for _, q := range packets {
			_, _ = conn.WriteToUDP(q.packet, dst)
		}
	}

	found := make(map[string]map[string]struct{})
	type followupKey struct {
		addr  netip.Addr
		qtype uint16
		name  string
	}
	sentFollowup := make(map[followupKey]struct{})
	sendFollowup := func(dstAddr netip.Addr, qtype uint16, name string) {
		if !r.policy.IsAddrAllowed(dstAddr) {
			return
		}
		normName := domain.NormalizeHostname(name)
		if normName == "" {
			return
		}
		key := followupKey{addr: dstAddr, qtype: qtype, name: normName}
		if _, exists := sentFollowup[key]; exists {
			return
		}
		sentFollowup[key] = struct{}{}
		pkt, err := buildQueryPacket(randomTXID(), normName, qtype)
		if err != nil {
			return
		}
		_, _ = conn.WriteToUDP(pkt, &net.UDPAddr{IP: dstAddr.AsSlice(), Port: r.port})
	}

	buf := make([]byte, 4096)
	for {
		n, src, err := conn.ReadFromUDPAddrPort(buf)
		if err != nil {
			break
		}
		srcAddr := src.Addr().Unmap()
		if !r.policy.IsAddrAllowed(srcAddr) {
			continue
		}
		hosts, svcs, srvFollowups, ptrFollowups := parseDiscoveryResponse(buf[:n], r.policy)
		for _, h := range hosts {
			set, ok := found[h.hostname]
			if !ok {
				set = make(map[string]struct{})
				found[h.hostname] = set
			}
			for _, s := range svcs {
				set[s] = struct{}{}
			}
			if h.addr.IsValid() && r.policy.IsAddrAllowed(h.addr) {
				r.mu.Lock()
				r.cache[h.hostname] = h.addr
				r.mu.Unlock()
			}
		}
		for _, inst := range srvFollowups {
			sendFollowup(srcAddr, dnsTypeSRV, inst)
		}
		for _, svc := range ptrFollowups {
			sendFollowup(srcAddr, dnsTypePTR, svc)
		}
	}

	out := make([]domain.DiscoveredDevice, 0, len(found))
	for host, svcSet := range found {
		svcs := make([]string, 0, len(svcSet))
		for s := range svcSet {
			svcs = append(svcs, s)
		}
		slices.Sort(svcs)
		out = append(out, domain.DiscoveredDevice{
			Hostname: host,
			Services: svcs,
			Network:  r.networkName,
		})
	}
	slices.SortFunc(out, func(a, b domain.DiscoveredDevice) int {
		return strings.Compare(a.Hostname, b.Hostname)
	})
	return out, nil
}

func (r *Resolver) targets() []netip.Addr {
	if len(r.scanHosts) > 0 {
		return r.scanHosts
	}
	if !r.scanCIDR.IsValid() || !r.scanCIDR.Addr().Is4() {
		return nil
	}
	bits := r.scanCIDR.Bits()
	if bits >= 31 {
		return []netip.Addr{r.scanCIDR.Addr()}
	}
	base := binary.BigEndian.Uint32(r.scanCIDR.Addr().AsSlice())
	hostCount := uint32(1) << uint(32-bits)
	// /24 なら .1〜.254（ネットワーク・ブロードキャスト除外）
	out := make([]netip.Addr, 0, hostCount-2)
	for i := uint32(1); i < hostCount-1; i++ {
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], base+i)
		out = append(out, netip.AddrFrom4(b))
	}
	return out
}

func randomTXID() uint16 {
	var b [2]byte
	if _, err := rand.Read(b[:]); err != nil {
		return 1
	}
	v := binary.BigEndian.Uint16(b[:])
	if v == 0 {
		return 1
	}
	return v
}

func buildQueryPacket(txID uint16, name string, qtype uint16) ([]byte, error) {
	pkt := make([]byte, 12)
	binary.BigEndian.PutUint16(pkt[0:2], txID)
	binary.BigEndian.PutUint16(pkt[2:4], 0x0000) // 問い合わせ
	binary.BigEndian.PutUint16(pkt[4:6], 1)      // QDCOUNT = 1

	encoded, err := encodeDNSName(name)
	if err != nil {
		return nil, err
	}
	pkt = append(pkt, encoded...)
	var tail [4]byte
	binary.BigEndian.PutUint16(tail[0:2], qtype)
	binary.BigEndian.PutUint16(tail[2:4], dnsClassIN)
	pkt = append(pkt, tail[:]...)
	return pkt, nil
}

func encodeDNSName(name string) ([]byte, error) {
	norm := domain.NormalizeHostname(name)
	if norm == "" {
		return nil, errors.New("DNS 名が空である")
	}
	var out []byte
	for _, label := range strings.Split(norm, ".") {
		if len(label) == 0 || len(label) > 63 {
			return nil, fmt.Errorf("DNS ラベル長が不正である: %q", label)
		}
		out = append(out, byte(len(label)))
		out = append(out, []byte(label)...)
	}
	out = append(out, 0x00)
	return out, nil
}

func decodeDNSName(msg []byte, offset int) (string, int, bool) {
	if offset < 0 || offset >= len(msg) {
		return "", 0, false
	}
	var labels []string
	cur := offset
	nextOffset := -1
	for jumps := 0; jumps < 16; jumps++ {
		if cur >= len(msg) {
			return "", 0, false
		}
		length := int(msg[cur])
		if length == 0 {
			if nextOffset < 0 {
				nextOffset = cur + 1
			}
			return strings.ToLower(strings.Join(labels, ".")), nextOffset, true
		}
		if length&0xC0 == 0xC0 {
			if cur+1 >= len(msg) {
				return "", 0, false
			}
			ptr := int(binary.BigEndian.Uint16(msg[cur:cur+2]) & 0x3FFF)
			if nextOffset < 0 {
				nextOffset = cur + 2
			}
			cur = ptr
			continue
		}
		if length&0xC0 != 0 {
			return "", 0, false
		}
		cur++
		if cur+length > len(msg) {
			return "", 0, false
		}
		labels = append(labels, string(msg[cur:cur+length]))
		cur += length
	}
	return "", 0, false
}

type dnsRecord struct {
	name  string
	rtype uint16
	rdata []byte
	rdOff int
}

func parseDNSMessage(msg []byte) (txID uint16, isResp bool, records []dnsRecord, ok bool) {
	if len(msg) < 12 {
		return 0, false, nil, false
	}
	txID = binary.BigEndian.Uint16(msg[0:2])
	flags := binary.BigEndian.Uint16(msg[2:4])
	isResp = flags&0x8000 != 0
	qdCount := int(binary.BigEndian.Uint16(msg[4:6]))
	anCount := int(binary.BigEndian.Uint16(msg[6:8]))
	nsCount := int(binary.BigEndian.Uint16(msg[8:10]))
	arCount := int(binary.BigEndian.Uint16(msg[10:12]))

	off := 12
	for i := 0; i < qdCount; i++ {
		_, next, valid := decodeDNSName(msg, off)
		if !valid || next+4 > len(msg) {
			return 0, false, nil, false
		}
		off = next + 4
	}

	totalRR := anCount + nsCount + arCount
	records = make([]dnsRecord, 0, totalRR)
	for i := 0; i < totalRR; i++ {
		name, next, valid := decodeDNSName(msg, off)
		if !valid || next+10 > len(msg) {
			return 0, false, nil, false
		}
		rtype := binary.BigEndian.Uint16(msg[next : next+2])
		rdLen := int(binary.BigEndian.Uint16(msg[next+8 : next+10]))
		rdOff := next + 10
		if rdOff+rdLen > len(msg) {
			return 0, false, nil, false
		}
		records = append(records, dnsRecord{
			name:  name,
			rtype: rtype,
			rdata: msg[rdOff : rdOff+rdLen],
			rdOff: rdOff,
		})
		off = rdOff + rdLen
	}
	return txID, isResp, records, true
}

func parseAResponses(msg []byte, expectedTXID uint16, expectedName string) []netip.Addr {
	txID, isResp, records, ok := parseDNSMessage(msg)
	if !ok || !isResp {
		return nil
	}
	// mDNS は ID を 0 で返す実装もあるため、0 以外の場合だけ一致を要求する
	if txID != 0 && txID != expectedTXID {
		return nil
	}
	target := domain.NormalizeHostname(expectedName)
	var addrs []netip.Addr
	for _, rr := range records {
		if rr.rtype != dnsTypeA || len(rr.rdata) != 4 {
			continue
		}
		if domain.NormalizeHostname(rr.name) != target {
			continue
		}
		var b [4]byte
		copy(b[:], rr.rdata)
		addrs = append(addrs, netip.AddrFrom4(b))
	}
	return addrs
}

type hostWithAddr struct {
	hostname string
	addr     netip.Addr
}

func parseDiscoveryResponse(msg []byte, policy domain.Policy) (out []hostWithAddr, svcs []string, srvFollowups []string, ptrFollowups []string) {
	_, isResp, records, ok := parseDNSMessage(msg)
	if !ok || !isResp {
		return nil, nil, nil, nil
	}
	addrByHost := make(map[string]netip.Addr)
	var hosts []string
	seenHost := make(map[string]struct{})
	seenSvc := make(map[string]struct{})
	seenSRV := make(map[string]struct{})
	seenSRVFollowup := make(map[string]struct{})
	seenPTRFollowup := make(map[string]struct{})

	addSvc := func(s string) {
		n := domain.NormalizeHostname(s)
		if strings.HasPrefix(n, "_") && strings.HasSuffix(n, ".local") {
			if _, exists := seenSvc[n]; !exists {
				seenSvc[n] = struct{}{}
				svcs = append(svcs, n)
			}
		}
	}

	type ptrEntry struct {
		name   string
		target string
	}
	var ptrEntries []ptrEntry

	for _, rr := range records {
		switch rr.rtype {
		case dnsTypeA:
			if len(rr.rdata) != 4 {
				continue
			}
			var b [4]byte
			copy(b[:], rr.rdata)
			addr := netip.AddrFrom4(b)
			if !policy.IsAddrAllowed(addr) {
				continue
			}
			h, err := policy.ValidateHostname(rr.name)
			if err != nil {
				continue
			}
			if _, exists := addrByHost[h]; !exists {
				addrByHost[h] = addr
			}
			if _, exists := seenHost[h]; !exists {
				seenHost[h] = struct{}{}
				hosts = append(hosts, h)
			}
		case dnsTypeSRV:
			if len(rr.rdata) < 7 {
				continue
			}
			rrName := domain.NormalizeHostname(rr.name)
			seenSRV[rrName] = struct{}{}
			if idx := strings.Index(rrName, "._"); idx >= 0 {
				addSvc(rrName[idx+1:])
			}
			target, _, valid := decodeDNSName(msg, rr.rdOff+6)
			if !valid {
				continue
			}
			h, err := policy.ValidateHostname(target)
			if err != nil {
				continue
			}
			if _, exists := seenHost[h]; !exists {
				seenHost[h] = struct{}{}
				hosts = append(hosts, h)
			}
		case dnsTypePTR:
			n := domain.NormalizeHostname(rr.name)
			if n != "_services._dns-sd._udp.local" {
				addSvc(n)
			}
			if target, _, valid := decodeDNSName(msg, rr.rdOff); valid {
				ptrEntries = append(ptrEntries, ptrEntry{name: n, target: domain.NormalizeHostname(target)})
			}
		}
	}

	// 付加レコード（SRV）が応答に含まれない PTR だけの場合、送信元へ追加問い合わせする
	for _, p := range ptrEntries {
		if p.target == "" || !strings.HasSuffix(p.target, ".local") {
			continue
		}
		if p.name == "_services._dns-sd._udp.local" {
			if strings.HasPrefix(p.target, "_") {
				if _, exists := seenPTRFollowup[p.target]; !exists {
					seenPTRFollowup[p.target] = struct{}{}
					ptrFollowups = append(ptrFollowups, p.target)
				}
			}
			continue
		}
		if _, hasSRV := seenSRV[p.target]; !hasSRV {
			if _, exists := seenSRVFollowup[p.target]; !exists {
				seenSRVFollowup[p.target] = struct{}{}
				srvFollowups = append(srvFollowups, p.target)
			}
		}
	}

	out = make([]hostWithAddr, 0, len(hosts))
	for _, h := range hosts {
		out = append(out, hostWithAddr{hostname: h, addr: addrByHost[h]})
	}
	return out, svcs, srvFollowups, ptrFollowups
}
