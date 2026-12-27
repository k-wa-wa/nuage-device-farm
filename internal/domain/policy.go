package domain

import (
	"fmt"
	"net/netip"
	"strings"
)

// HealthCheckType は死活監視の種別である。
type HealthCheckType string

const (
	HealthCheckTCP  HealthCheckType = "tcp"
	HealthCheckHTTP HealthCheckType = "http"
)

// HealthCheckSpec はデバイスタイプごとに宣言された死活監視の定義である。
type HealthCheckSpec struct {
	Type HealthCheckType
	Port int
	Path string
}

// DeviceTypePolicy はデバイスタイプごとの許可ポートと死活監視定義である。
type DeviceTypePolicy struct {
	AllowedPorts []int
	HealthChecks []HealthCheckSpec
}

// AllowsPort は指定ポートがこのタイプで許可されているかを返す。
func (p DeviceTypePolicy) AllowsPort(port int) bool {
	if port <= 0 || port > 65535 {
		return false
	}
	for _, allowed := range p.AllowedPorts {
		if allowed == port {
			return true
		}
	}
	return false
}

// NetworkPolicySpec は管理対象の網（ネットワーク）と対応する中継役の定義である。
type NetworkPolicySpec struct {
	Name         string
	MDNSScanCIDR netip.Prefix
	RelayURL     string
}

// Policy は接続先の許可範囲とデバイスタイプごとの制限を保持する。
// git で宣言され、Web UI からは変更できない。
type Policy struct {
	AllowedSuffixes []string
	AllowedCIDRs    []netip.Prefix
	Networks        map[string]NetworkPolicySpec
	DeviceTypes     map[string]DeviceTypePolicy
}

// Validate はポリシー自体が安全に起動できる状態かを検証する。
func (p Policy) Validate() error {
	if len(p.AllowedSuffixes) == 0 {
		return fmt.Errorf("%w: allowed_suffixes が空である", ErrInvalidPolicy)
	}
	for _, s := range p.AllowedSuffixes {
		if !strings.HasPrefix(s, ".") || len(s) < 2 || strings.ContainsAny(s, " \t\r\n/") {
			return fmt.Errorf("%w: allowed_suffixes に不正な値 %q がある", ErrInvalidPolicy, s)
		}
	}
	if len(p.AllowedCIDRs) == 0 {
		return fmt.Errorf("%w: allowed_cidrs が空である", ErrInvalidPolicy)
	}
	for _, cidr := range p.AllowedCIDRs {
		if !cidr.IsValid() {
			return fmt.Errorf("%w: allowed_cidrs に不正な値がある", ErrInvalidPolicy)
		}
	}
	if len(p.DeviceTypes) == 0 {
		return fmt.Errorf("%w: device_types が空である", ErrInvalidPolicy)
	}
	for name, dt := range p.DeviceTypes {
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("%w: device_types に空の名前がある", ErrInvalidPolicy)
		}
		if len(dt.AllowedPorts) == 0 {
			return fmt.Errorf("%w: device_type %q の allowed_ports が空である", ErrInvalidPolicy, name)
		}
		for _, port := range dt.AllowedPorts {
			if port <= 0 || port > 65535 {
				return fmt.Errorf("%w: device_type %q の許可ポート %d が範囲外である", ErrInvalidPolicy, name, port)
			}
		}
		if len(dt.HealthChecks) == 0 {
			return fmt.Errorf("%w: device_type %q の health_checks が空である", ErrInvalidPolicy, name)
		}
		for _, hc := range dt.HealthChecks {
			if hc.Type != HealthCheckTCP && hc.Type != HealthCheckHTTP {
				return fmt.Errorf("%w: device_type %q の死活監視種別 %q は未対応である", ErrInvalidPolicy, name, hc.Type)
			}
			if !dt.AllowsPort(hc.Port) {
				return fmt.Errorf("%w: device_type %q の死活監視ポート %d が allowed_ports に含まれていない", ErrInvalidPolicy, name, hc.Port)
			}
			if hc.Type == HealthCheckHTTP && !strings.HasPrefix(hc.Path, "/") {
				return fmt.Errorf("%w: device_type %q の HTTP 死活監視パス %q は / で始まる必要がある", ErrInvalidPolicy, name, hc.Path)
			}
		}
	}
	for name, n := range p.Networks {
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("%w: networks に空の名前がある", ErrInvalidPolicy)
		}
		if !n.MDNSScanCIDR.IsValid() {
			return fmt.Errorf("%w: network %q の mdns_scan_cidr が不正である", ErrInvalidPolicy, name)
		}
		if !p.IsPrefixAllowed(n.MDNSScanCIDR) {
			return fmt.Errorf("%w: network %q の mdns_scan_cidr %s が allowed_cidrs の範囲外である", ErrInvalidPolicy, name, n.MDNSScanCIDR)
		}
	}
	return nil
}

// NormalizeHostname はホスト名を小文字・末尾ドットなしへ正規化する。
func NormalizeHostname(raw string) string {
	h := strings.TrimSpace(strings.ToLower(raw))
	h = strings.TrimSuffix(h, ".")
	return h
}

// ValidateHostname はホスト名が許可サフィックスを満たし、IP リテラルでないことを検証する。
func (p Policy) ValidateHostname(raw string) (string, error) {
	h := NormalizeHostname(raw)
	if h == "" {
		return "", fmt.Errorf("%w: ホスト名が空である", ErrInvalidInput)
	}
	if strings.ContainsAny(h, " \t\r\n/:@?#") {
		return "", fmt.Errorf("%w: ホスト名 %q に使えない文字が含まれる", ErrInvalidInput, raw)
	}
	if _, err := netip.ParseAddr(h); err == nil {
		return "", fmt.Errorf("%w: IP アドレスは指定できない", ErrPolicyDenied)
	}
	if strings.HasPrefix(h, ".") || strings.Contains(h, "..") {
		return "", fmt.Errorf("%w: ホスト名 %q の形式が不正である", ErrInvalidInput, raw)
	}
	for _, label := range strings.Split(h, ".") {
		if label == "" || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return "", fmt.Errorf("%w: ホスト名 %q のラベルが不正である", ErrInvalidInput, raw)
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			ok := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-'
			if !ok {
				return "", fmt.Errorf("%w: ホスト名 %q に不正な文字がある", ErrInvalidInput, raw)
			}
		}
	}
	for _, suffix := range p.AllowedSuffixes {
		s := strings.ToLower(suffix)
		if strings.HasSuffix(h, s) && len(h) > len(s) {
			return h, nil
		}
	}
	return "", fmt.Errorf("%w: ホスト名 %q は許可されたサフィックスに一致しない", ErrPolicyDenied, h)
}

// IsAddrAllowed は IP アドレスが許可 CIDR に含まれるかを返す。
func (p Policy) IsAddrAllowed(addr netip.Addr) bool {
	if !addr.IsValid() {
		return false
	}
	unmapped := addr.Unmap()
	for _, cidr := range p.AllowedCIDRs {
		if cidr.Contains(unmapped) {
			return true
		}
	}
	return false
}

// IsPrefixAllowed は指定プレフィックスが許可 CIDR のいずれかに完全に収まるかを返す。
func (p Policy) IsPrefixAllowed(prefix netip.Prefix) bool {
	if !prefix.IsValid() {
		return false
	}
	masked := prefix.Masked()
	for _, allowed := range p.AllowedCIDRs {
		a := allowed.Masked()
		if a.Addr().Is4() != masked.Addr().Is4() {
			continue
		}
		if a.Bits() <= masked.Bits() && a.Contains(masked.Addr()) {
			return true
		}
	}
	return false
}

// ValidateTarget はホスト名・デバイスタイプ・ポートがポリシーを満たすことを検証する。
func (p Policy) ValidateTarget(hostname, deviceType string, port int) (string, error) {
	norm, err := p.ValidateHostname(hostname)
	if err != nil {
		return "", err
	}
	dt, ok := p.DeviceTypes[deviceType]
	if !ok {
		return "", fmt.Errorf("%w: 未許可のデバイスタイプ %q", ErrPolicyDenied, deviceType)
	}
	if !dt.AllowsPort(port) {
		return "", fmt.Errorf("%w: デバイスタイプ %q ではポート %d への接続が許可されていない", ErrPolicyDenied, deviceType, port)
	}
	return norm, nil
}
