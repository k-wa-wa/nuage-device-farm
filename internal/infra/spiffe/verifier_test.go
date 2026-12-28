package spiffe_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/k-wa-wa/nuage-device-farm/internal/domain"
	"github.com/k-wa-wa/nuage-device-farm/internal/infra/spiffe"
)

func ecJWK(kid string, pub *ecdsa.PublicKey) map[string]any {
	xb := make([]byte, 32)
	yb := make([]byte, 32)
	pub.X.FillBytes(xb)
	pub.Y.FillBytes(yb)
	return map[string]any{
		"kty": "EC", "kid": kid, "use": "sig", "alg": "ES256", "crv": "P-256",
		"x": base64.RawURLEncoding.EncodeToString(xb),
		"y": base64.RawURLEncoding.EncodeToString(yb),
	}
}

func signEC(t *testing.T, kid string, key *ecdsa.PrivateKey, claims jwt.RegisteredClaims) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodES256, claims)
	if kid != "" {
		tok.Header["kid"] = kid
	}
	s, err := tok.SignedString(key)
	if err != nil {
		t.Fatalf("sign failed: %v", err)
	}
	return s
}

func TestVerifierRejectsBadAuth(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	k1, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	k2, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]any{ecJWK("kid-1", &k1.PublicKey)}})
	}))
	defer srv.Close()

	v := spiffe.NewVerifier(srv.URL, "device-farm", spiffe.WithNowFunc(func() time.Time { return now }))

	valid := signEC(t, "kid-1", k1, jwt.RegisteredClaims{
		Subject:   "spiffe://nuage/host/atelier/device-farm",
		Audience:  jwt.ClaimStrings{"device-farm"},
		ExpiresAt: jwt.NewNumericDate(now.Add(5 * time.Minute)),
	})
	sub, err := v.Verify(context.Background(), valid)
	if err != nil || sub != "spiffe://nuage/host/atelier/device-farm" {
		t.Fatalf("expected valid token to pass, sub=%q err=%v", sub, err)
	}

	cases := []struct {
		name string
		tok  string
	}{
		{
			name: "署名不一致",
			tok: signEC(t, "kid-1", k2, jwt.RegisteredClaims{
				Subject:   "spiffe://nuage/host/atelier/device-farm",
				Audience:  jwt.ClaimStrings{"device-farm"},
				ExpiresAt: jwt.NewNumericDate(now.Add(5 * time.Minute)),
			}),
		},
		{
			name: "期限切れ",
			tok: signEC(t, "kid-1", k1, jwt.RegisteredClaims{
				Subject:   "spiffe://nuage/host/atelier/device-farm",
				Audience:  jwt.ClaimStrings{"device-farm"},
				ExpiresAt: jwt.NewNumericDate(now.Add(-31 * time.Second)),
			}),
		},
		{
			name: "aud不一致",
			tok: signEC(t, "kid-1", k1, jwt.RegisteredClaims{
				Subject:   "spiffe://nuage/host/atelier/device-farm",
				Audience:  jwt.ClaimStrings{"other-service"},
				ExpiresAt: jwt.NewNumericDate(now.Add(5 * time.Minute)),
			}),
		},
		{
			name: "subがspiffe形式でない",
			tok: signEC(t, "kid-1", k1, jwt.RegisteredClaims{
				Subject:   "https://example.com/caller",
				Audience:  jwt.ClaimStrings{"device-farm"},
				ExpiresAt: jwt.NewNumericDate(now.Add(5 * time.Minute)),
			}),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := v.Verify(context.Background(), tc.tok); err == nil {
				t.Fatalf("expected failure for %s", tc.name)
			}
		})
	}
}

func TestVerifierMarksJWKSFailureAsAuthUnavailable(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	k1, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	v := spiffe.NewVerifier(
		srv.URL,
		"device-farm",
		spiffe.WithNowFunc(func() time.Time { return now }),
		spiffe.WithCooldown(5*time.Second),
	)
	tok := signEC(t, "kid-1", k1, jwt.RegisteredClaims{
		Subject:   "spiffe://nuage/host/atelier/device-farm",
		Audience:  jwt.ClaimStrings{"device-farm"},
		ExpiresAt: jwt.NewNumericDate(now.Add(5 * time.Minute)),
	})

	// 1 回目: JWKS 取得失敗
	_, err := v.Verify(context.Background(), tok)
	if !errors.Is(err, domain.ErrAuthUnavailable) {
		t.Fatalf("expected ErrAuthUnavailable on JWKS failure, got %v", err)
	}
	// 2 回目: 失敗直後のクールダウン中も ErrAuthUnavailable
	_, err = v.Verify(context.Background(), tok)
	if !errors.Is(err, domain.ErrAuthUnavailable) {
		t.Fatalf("expected ErrAuthUnavailable during failure cooldown, got %v", err)
	}
}
