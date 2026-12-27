package config

import (
	"fmt"
	"net/netip"
	"os"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/k-wa-wa/nuage-device-farm/internal/domain"
)

type policyFile struct {
	AllowedSuffixes []string                      `yaml:"allowed_suffixes"`
	AllowedCIDRs    []string                      `yaml:"allowed_cidrs"`
	Networks        []networkEntry                `yaml:"networks"`
	DeviceTypes     map[string]deviceTypeFileSpec `yaml:"device_types"`
}

type networkEntry struct {
	Name         string `yaml:"name"`
	MDNSScanCIDR string `yaml:"mdns_scan_cidr"`
	RelayURL     string `yaml:"relay_url"`
}

type deviceTypeFileSpec struct {
	AllowedPorts []int               `yaml:"allowed_ports"`
	HealthChecks []healthCheckRecord `yaml:"health_checks"`
}

type healthCheckRecord struct {
	Type string `yaml:"type"`
	Port int    `yaml:"port"`
	Path string `yaml:"path"`
}

// LoadPolicyFile は git 管理の policy.yaml を読み込んで検証する。
func LoadPolicyFile(path string) (domain.Policy, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return domain.Policy{}, fmt.Errorf("ポリシーファイル %s を読めない: %w", path, err)
	}
	var raw policyFile
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return domain.Policy{}, fmt.Errorf("ポリシーファイル %s の YAML 解析に失敗した: %w", path, err)
	}

	cidrs := make([]netip.Prefix, 0, len(raw.AllowedCIDRs))
	for _, s := range raw.AllowedCIDRs {
		prefix, err := netip.ParsePrefix(strings.TrimSpace(s))
		if err != nil {
			return domain.Policy{}, fmt.Errorf("allowed_cidrs の値 %q が不正である: %w", s, err)
		}
		cidrs = append(cidrs, prefix)
	}

	networks := make(map[string]domain.NetworkPolicySpec, len(raw.Networks))
	for _, n := range raw.Networks {
		prefix, err := netip.ParsePrefix(strings.TrimSpace(n.MDNSScanCIDR))
		if err != nil {
			return domain.Policy{}, fmt.Errorf("network %q の mdns_scan_cidr %q が不正である: %w", n.Name, n.MDNSScanCIDR, err)
		}
		networks[strings.TrimSpace(n.Name)] = domain.NetworkPolicySpec{
			Name:         strings.TrimSpace(n.Name),
			MDNSScanCIDR: prefix,
			RelayURL:     strings.TrimRight(strings.TrimSpace(n.RelayURL), "/"),
		}
	}

	types := make(map[string]domain.DeviceTypePolicy, len(raw.DeviceTypes))
	for name, spec := range raw.DeviceTypes {
		checks := make([]domain.HealthCheckSpec, 0, len(spec.HealthChecks))
		for _, hc := range spec.HealthChecks {
			checks = append(checks, domain.HealthCheckSpec{
				Type: domain.HealthCheckType(strings.TrimSpace(hc.Type)),
				Port: hc.Port,
				Path: strings.TrimSpace(hc.Path),
			})
		}
		types[strings.TrimSpace(name)] = domain.DeviceTypePolicy{
			AllowedPorts: append([]int(nil), spec.AllowedPorts...),
			HealthChecks: checks,
		}
	}

	policy := domain.Policy{
		AllowedSuffixes: append([]string(nil), raw.AllowedSuffixes...),
		AllowedCIDRs:    cidrs,
		Networks:        networks,
		DeviceTypes:     types,
	}
	if err := policy.Validate(); err != nil {
		return domain.Policy{}, err
	}
	return policy, nil
}

type callersFile struct {
	Callers []callerEntry `yaml:"callers"`
}

type callerEntry struct {
	SPIFFEID    string   `yaml:"spiffe_id"`
	AllowedApps []string `yaml:"allowed_apps"`
}

// LoadCallersFile は git 管理の callers.yaml を読み込んで検証する。
func LoadCallersFile(path string) (domain.CallerAllowlist, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return domain.CallerAllowlist{}, fmt.Errorf("許可リストファイル %s を読めない: %w", path, err)
	}
	var raw callersFile
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return domain.CallerAllowlist{}, fmt.Errorf("許可リストファイル %s の YAML 解析に失敗した: %w", path, err)
	}
	entries := make([]domain.CallerIdentity, 0, len(raw.Callers))
	for _, c := range raw.Callers {
		entries = append(entries, domain.CallerIdentity{
			SPIFFEID:    c.SPIFFEID,
			AllowedApps: c.AllowedApps,
		})
	}
	return domain.NewCallerAllowlist(entries)
}
