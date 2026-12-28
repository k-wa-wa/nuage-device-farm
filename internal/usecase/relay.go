package usecase

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"

	"github.com/k-wa-wa/nuage-device-farm/internal/domain"
)

// Relay は egress-gateway 上で動く中継役のユースケース層である。
// 許可された範囲・ポート以外への接続を自分でも拒む。
type Relay struct {
	policy     domain.Policy
	allowedIDs []string
	verifier   TokenVerifier
	resolver   Resolver
	dialer     TCPDialer
	httpProber HTTPProber
}

// NewRelay は中継役のユースケース層を生成する。
func NewRelay(
	policy domain.Policy,
	allowedServerIDs []string,
	verifier TokenVerifier,
	resolver Resolver,
	dialer TCPDialer,
	httpProber HTTPProber,
) *Relay {
	return &Relay{
		policy:     policy,
		allowedIDs: append([]string(nil), allowedServerIDs...),
		verifier:   verifier,
		resolver:   resolver,
		dialer:     dialer,
		httpProber: httpProber,
	}
}

// Authenticate は予約サーバーからの JWT-SVID を検証する。
func (r *Relay) Authenticate(ctx context.Context, rawToken string) (string, error) {
	sub, err := r.verifier.Verify(ctx, rawToken)
	if err != nil {
		if errors.Is(err, domain.ErrAuthUnavailable) {
			return "", err
		}
		return "", fmt.Errorf("%w: %v", domain.ErrUnauthorized, err)
	}
	if !slices.Contains(r.allowedIDs, sub) {
		return "", fmt.Errorf("%w: 呼び出し元 %s は中継役を利用できない", domain.ErrForbidden, sub)
	}
	return sub, nil
}

// Discover は同じ網で mDNS に応答する候補機器を返す。
func (r *Relay) Discover(ctx context.Context) ([]domain.DiscoveredDevice, error) {
	return r.resolver.Discover(ctx)
}

func (r *Relay) resolveAndDial(ctx context.Context, hostname, deviceType string, port int) (net.Conn, netip.Addr, error) {
	norm, err := r.policy.ValidateTarget(hostname, deviceType, port)
	if err != nil {
		return nil, netip.Addr{}, err
	}

	addr, err := r.resolver.Resolve(ctx, norm)
	if err != nil {
		return nil, netip.Addr{}, err
	}
	conn, err := r.dialer.Dial(ctx, addr, deviceType, port)
	if err == nil {
		return conn, addr, nil
	}
	if errors.Is(err, domain.ErrPolicyDenied) {
		return nil, netip.Addr{}, err
	}

	// キャッシュが古かった可能性があるため、名前を引き直して 1 回だけ再試行する
	r.resolver.Invalidate(norm)
	addr2, err2 := r.resolver.Resolve(ctx, norm)
	if err2 != nil {
		return nil, netip.Addr{}, err2
	}
	conn2, err2 := r.dialer.Dial(ctx, addr2, deviceType, port)
	if err2 != nil {
		return nil, addr2, err2
	}
	return conn2, addr2, nil
}

// DialForward は許可検証・mDNS 解決の上で対象デバイスへの TCP 接続を張る。
func (r *Relay) DialForward(ctx context.Context, hostname, deviceType string, port int) (net.Conn, error) {
	conn, _, err := r.resolveAndDial(ctx, hostname, deviceType, port)
	return conn, err
}

// CheckDeviceHealth はタイプごとに宣言された死活監視を実行する。
func (r *Relay) CheckDeviceHealth(ctx context.Context, hostname, deviceType string) (HealthCheckResult, error) {
	norm, err := r.policy.ValidateHostname(hostname)
	if err != nil {
		return HealthCheckResult{Healthy: false, ErrorKind: domain.HealthErrPolicy, Message: err.Error()}, nil
	}
	dt, ok := r.policy.DeviceTypes[deviceType]
	if !ok {
		return HealthCheckResult{
			Healthy:   false,
			ErrorKind: domain.HealthErrPolicy,
			Message:   fmt.Sprintf("未許可のデバイスタイプ %q", deviceType),
		}, nil
	}

	addr, err := r.resolver.Resolve(ctx, norm)
	if err != nil {
		return HealthCheckResult{
			Healthy:   false,
			ErrorKind: domain.HealthErrDNSNotFound,
			Message:   err.Error(),
		}, nil
	}

	for _, hc := range dt.HealthChecks {
		switch hc.Type {
		case domain.HealthCheckTCP:
			conn, _, dialErr := r.resolveAndDial(ctx, norm, deviceType, hc.Port)
			if dialErr != nil {
				kind := domain.HealthErrUnreachable
				if errors.Is(dialErr, domain.ErrNotFound) {
					kind = domain.HealthErrDNSNotFound
				} else if errors.Is(dialErr, domain.ErrPolicyDenied) {
					kind = domain.HealthErrPolicy
				}
				return HealthCheckResult{Healthy: false, ErrorKind: kind, Message: dialErr.Error()}, nil
			}
			_ = conn.Close()
		case domain.HealthCheckHTTP:
			if r.httpProber == nil {
				return HealthCheckResult{Healthy: false, ErrorKind: domain.HealthErrUnreachable, Message: "HTTP 監視が未構成である"}, nil
			}
			if probeErr := r.httpProber.ProbeHTTP(ctx, addr, norm, deviceType, hc.Port, hc.Path); probeErr != nil {
				// 再解決して 1 回だけ再試行する
				r.resolver.Invalidate(norm)
				addr2, resErr := r.resolver.Resolve(ctx, norm)
				if resErr != nil {
					return HealthCheckResult{Healthy: false, ErrorKind: domain.HealthErrDNSNotFound, Message: resErr.Error()}, nil
				}
				if retryErr := r.httpProber.ProbeHTTP(ctx, addr2, norm, deviceType, hc.Port, hc.Path); retryErr != nil {
					return HealthCheckResult{Healthy: false, ErrorKind: domain.HealthErrUnreachable, Message: retryErr.Error()}, nil
				}
				addr = addr2
			}
		default:
			return HealthCheckResult{
				Healthy:   false,
				ErrorKind: domain.HealthErrPolicy,
				Message:   fmt.Sprintf("未対応の死活監視種別 %q", hc.Type),
			}, nil
		}
	}
	return HealthCheckResult{Healthy: true, ErrorKind: domain.HealthErrNone, Message: "正常"}, nil
}
