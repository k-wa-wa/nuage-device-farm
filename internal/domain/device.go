package domain

import (
	"slices"
	"strings"
	"time"
)

// HealthStatus は死活監視の状態である。
type HealthStatus string

const (
	HealthUnknown HealthStatus = "unknown"
	HealthHealthy HealthStatus = "healthy"
	HealthDown    HealthStatus = "down"
)

// HealthErrorKind は死活監視の失敗分類である。
// 「名前が引けない」を他の故障と分けて表示するために使う。
type HealthErrorKind string

const (
	HealthErrNone             HealthErrorKind = ""
	HealthErrDNSNotFound      HealthErrorKind = "dns_not_found"
	HealthErrUnreachable      HealthErrorKind = "unreachable"
	HealthErrRelayUnavailable HealthErrorKind = "relay_unavailable"
	HealthErrPolicy           HealthErrorKind = "policy_denied"
)

// DeviceState は Web UI や一覧 API で表示する総合状態である。
type DeviceState string

const (
	StateAvailable      DeviceState = "available"
	StateLeased         DeviceState = "leased"
	StateReserved       DeviceState = "reserved"
	StateOffline        DeviceState = "offline"
	StateNeedsAttention DeviceState = "needs_attention"
	StateDisabled       DeviceState = "disabled"
)

// Device は貸出・予約の対象となる実機または常設 VM である。
// IP アドレスは保持しない。
type Device struct {
	ID              string
	Name            string
	Hostname        string
	DeviceType      string
	Tags            []string
	Network         string
	Disabled        bool
	NeedsAttention  bool
	AttentionReason string
	HealthStatus    HealthStatus
	HealthErrorKind HealthErrorKind
	HealthMessage   string
	LastCheckedAt   *time.Time
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// NormalizeTags はタグの前後空白除去・小文字化・重複除去・ソートを行う。
func NormalizeTags(raw []string) []string {
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, t := range raw {
		norm := strings.TrimSpace(strings.ToLower(t))
		if norm == "" {
			continue
		}
		if _, ok := seen[norm]; ok {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	slices.Sort(out)
	return out
}

// HasAllTags はデバイスが要求されたタグをすべて持つかを返す。
func (d Device) HasAllTags(required []string) bool {
	if len(required) == 0 {
		return true
	}
	for _, req := range NormalizeTags(required) {
		if !slices.Contains(d.Tags, req) {
			return false
		}
	}
	return true
}

// CanAutoLease は自動貸出（CLI acquire）の対象になり得るかを返す。
func (d Device) CanAutoLease() bool {
	return !d.Disabled && !d.NeedsAttention && d.HealthStatus == HealthHealthy
}

// ComputeState は現在の貸出・予約状況から一覧表示用の総合状態を算出する。
func (d Device) ComputeState(hasActiveLease, hasActiveReservation bool) DeviceState {
	switch {
	case d.Disabled:
		return StateDisabled
	case d.NeedsAttention:
		return StateNeedsAttention
	case hasActiveLease:
		return StateLeased
	case hasActiveReservation:
		return StateReserved
	case d.HealthStatus != HealthHealthy:
		return StateOffline
	default:
		return StateAvailable
	}
}

// DiscoveredDevice は mDNS の直接問い合わせで見つかった登録候補である。
type DiscoveredDevice struct {
	Hostname string
	Services []string
	Network  string
}
