package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/k-wa-wa/nuage-device-farm/internal/config"
)

func TestMissingRequiredEnvFails(t *testing.T) {
	t.Setenv("POSTGRES_DSN", "")
	t.Setenv("POLICY_CONFIG_PATH", "")
	t.Setenv("CALLERS_CONFIG_PATH", "")
	t.Setenv("SPIFFE_JWKS_URL", "")
	t.Setenv("SPIFFE_JWT_AUDIENCE", "")
	t.Setenv("RELAY_JWT_FILE", "")
	if _, err := config.LoadServerConfig(); err == nil {
		t.Fatal("expected LoadServerConfig to fail when required envs are missing")
	}
	if _, err := config.LoadRelayConfig(); err == nil {
		t.Fatal("expected LoadRelayConfig to fail when required envs are missing")
	}
}

func TestConfigFilesLoadAndMatchK8sCopy(t *testing.T) {
	repoRoot := filepath.Join("..", "..")
	p, err := config.LoadPolicyFile(filepath.Join(repoRoot, "config", "policy.yaml"))
	if err != nil {
		t.Fatalf("LoadPolicyFile failed: %v", err)
	}
	if _, ok := p.DeviceTypes["raspberry-pi-5"]; !ok {
		t.Fatal("expected raspberry-pi-5 in policy.yaml")
	}
	const wantRelayURL = "http://device-farm-relay.external-service.svc.cluster.local:8090"
	if got := p.Networks["lan"].RelayURL; got != wantRelayURL {
		t.Fatalf("lan relay_url = %q, want %q", got, wantRelayURL)
	}
	c, err := config.LoadCallersFile(filepath.Join(repoRoot, "config", "callers.yaml"))
	if err != nil {
		t.Fatalf("LoadCallersFile failed: %v", err)
	}
	id, ok := c.Lookup("spiffe://nuage/host/atelier/device-farm")
	if !ok || !id.AllowsApp("vertfx") {
		t.Fatal("expected atelier device-farm caller allowing vertfx")
	}

	stripComments := func(s string) string {
		var lines []string
		for _, line := range strings.Split(s, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "#") {
				continue
			}
			lines = append(lines, line)
		}
		return strings.TrimSpace(strings.Join(lines, "\n"))
	}

	for _, name := range []string{"policy.yaml", "callers.yaml"} {
		src, err := os.ReadFile(filepath.Join(repoRoot, "config", name))
		if err != nil {
			t.Fatalf("read config/%s: %v", name, err)
		}
		dst, err := os.ReadFile(filepath.Join(repoRoot, "k8s", "base", name))
		if err != nil {
			t.Fatalf("read k8s/base/%s: %v", name, err)
		}
		if stripComments(string(src)) != stripComments(string(dst)) {
			t.Fatalf("config/%s と k8s/base/%s の内容が一致していない", name, name)
		}
	}
}
