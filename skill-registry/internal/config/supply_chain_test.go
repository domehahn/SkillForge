package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSupplyChainConfigLoadsAndValidates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(`
supply_chain:
  namespaces:
    curated:
      curated: true
      sources: ["https://github.com/mattpocock/skills"]
  revocation_relay:
    skgate_url: https://skgate.internal
    token_env: SKILLFORGE_SKGATE_TOKEN
`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.SupplyChain.validate(); err != nil {
		t.Fatalf("valid supply chain config: %v", err)
	}
	if p := cfg.SupplyChain.Namespaces["curated"]; !p.Curated || len(p.Sources) != 1 || cfg.SupplyChain.RevocationRelay.TokenEnv != "SKILLFORGE_SKGATE_TOKEN" {
		t.Fatalf("parsed: %+v", cfg.SupplyChain)
	}
	if err := (&SupplyChainConfig{}).validate(); err != nil {
		t.Fatalf("an empty supply chain config is valid: %v", err)
	}

	for name, sc := range map[string]SupplyChainConfig{
		"curated without sources": {Namespaces: map[string]NamespaceSupplyChainConfig{"c": {Curated: true}}},
		"http source":             {Namespaces: map[string]NamespaceSupplyChainConfig{"c": {Curated: true, Sources: []string{"http://github.com/a/b"}}}},
		"wildcard source":         {Namespaces: map[string]NamespaceSupplyChainConfig{"c": {Curated: true, Sources: []string{"https://github.com/a/*"}}}},
		"sources on uncurated":    {Namespaces: map[string]NamespaceSupplyChainConfig{"c": {Sources: []string{"https://github.com/a/b"}}}},
		"relay url without token": {RevocationRelay: RevocationRelayConfig{SkgateURL: "https://g"}},
		"relay token without url": {RevocationRelay: RevocationRelayConfig{TokenEnv: "X"}},
	} {
		sc := sc
		if err := sc.validate(); err == nil || !strings.Contains(err.Error(), "supply_chain") {
			t.Errorf("%s: must be refused, got %v", name, err)
		}
	}
}
