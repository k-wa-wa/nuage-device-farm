package domain

import (
	"fmt"
	"slices"
	"strings"
)

// CallerIdentity は JWT-SVID で認証された呼び出し元を表す。
type CallerIdentity struct {
	SPIFFEID    string
	AllowedApps []string
}

// AllowsApp はこの呼び出し元が指定アプリ名で借りられるかを返す。
func (c CallerIdentity) AllowsApp(app string) bool {
	target := strings.TrimSpace(app)
	if target == "" {
		return false
	}
	return slices.Contains(c.AllowedApps, target)
}

// CallerAllowlist は SPIFFE ID ごとの許可アプリ一覧を保持する。
type CallerAllowlist struct {
	entries map[string]CallerIdentity
}

// NewCallerAllowlist は許可リストを検証して構築する。
func NewCallerAllowlist(entries []CallerIdentity) (CallerAllowlist, error) {
	if len(entries) == 0 {
		return CallerAllowlist{}, fmt.Errorf("%w: callers が空である", ErrInvalidPolicy)
	}
	m := make(map[string]CallerIdentity, len(entries))
	for _, e := range entries {
		id := strings.TrimSpace(e.SPIFFEID)
		if id == "" || !strings.HasPrefix(id, "spiffe://") || id != e.SPIFFEID {
			return CallerAllowlist{}, fmt.Errorf("%w: 不正な spiffe_id %q", ErrInvalidPolicy, e.SPIFFEID)
		}
		if len(e.AllowedApps) == 0 {
			return CallerAllowlist{}, fmt.Errorf("%w: %q の allowed_apps が空である", ErrInvalidPolicy, id)
		}
		apps := make([]string, 0, len(e.AllowedApps))
		for _, a := range e.AllowedApps {
			trimmed := strings.TrimSpace(a)
			if trimmed == "" {
				return CallerAllowlist{}, fmt.Errorf("%w: %q の allowed_apps に空文字がある", ErrInvalidPolicy, id)
			}
			apps = append(apps, trimmed)
		}
		m[id] = CallerIdentity{SPIFFEID: id, AllowedApps: apps}
	}
	return CallerAllowlist{entries: m}, nil
}

// Lookup は完全一致で呼び出し元を返す。
func (a CallerAllowlist) Lookup(spiffeID string) (CallerIdentity, bool) {
	id, ok := a.entries[spiffeID]
	return id, ok
}
