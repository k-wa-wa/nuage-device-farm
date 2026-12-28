package tcpdial

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"time"

	"github.com/k-wa-wa/nuage-device-farm/internal/domain"
)

// Dialer は接続直前に許可 CIDR と許可ポートを再検証してから TCP 接続を行う。
type Dialer struct {
	policy  domain.Policy
	timeout time.Duration
	dialer  net.Dialer
}

// NewDialer はポリシー検証付き TCP ダイヤラを生成する。
func NewDialer(policy domain.Policy, timeout time.Duration) *Dialer {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	return &Dialer{
		policy:  policy,
		timeout: timeout,
		dialer:  net.Dialer{Timeout: timeout},
	}
}

// Dial はアドレスが許可 CIDR 内であり、ポートがデバイスタイプで許可されている場合のみ接続する。
func (d *Dialer) Dial(ctx context.Context, addr netip.Addr, deviceType string, port int) (net.Conn, error) {
	if !d.policy.IsAddrAllowed(addr) {
		return nil, fmt.Errorf("%w: 宛先アドレス %s は許可範囲外である", domain.ErrPolicyDenied, addr)
	}
	dt, ok := d.policy.DeviceTypes[deviceType]
	if !ok {
		return nil, fmt.Errorf("%w: 未許可のデバイスタイプ %q", domain.ErrPolicyDenied, deviceType)
	}
	if !dt.AllowsPort(port) {
		return nil, fmt.Errorf("%w: デバイスタイプ %q のポート %d は許可されていない", domain.ErrPolicyDenied, deviceType, port)
	}
	target := net.JoinHostPort(addr.Unmap().String(), strconv.Itoa(port))
	dialCtx, cancel := context.WithTimeout(ctx, d.timeout)
	defer cancel()
	return d.dialer.DialContext(dialCtx, "tcp4", target)
}

// ProbeHTTP は宣言された許可ポート・パスに対して HTTP GET で死活監視を行う。
func (d *Dialer) ProbeHTTP(ctx context.Context, addr netip.Addr, hostname, deviceType string, port int, path string) error {
	if _, err := d.policy.ValidateTarget(hostname, deviceType, port); err != nil {
		return err
	}
	if !d.policy.IsAddrAllowed(addr) {
		return fmt.Errorf("%w: 宛先アドレス %s は許可範囲外である", domain.ErrPolicyDenied, addr)
	}
	transport := &http.Transport{
		DialContext: func(dialCtx context.Context, _, _ string) (net.Conn, error) {
			return d.Dial(dialCtx, addr, deviceType, port)
		},
		DisableKeepAlives: true,
	}
	client := &http.Client{
		Transport: transport,
		Timeout:   d.timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	url := fmt.Sprintf("http://%s%s", net.JoinHostPort(addr.Unmap().String(), strconv.Itoa(port)), path)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Host = hostname
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 400 {
		return fmt.Errorf("HTTP ステータス %d が異常である", resp.StatusCode)
	}
	return nil
}
