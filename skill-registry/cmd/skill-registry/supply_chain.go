package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"

	"github.com/skillforge/skill-registry/internal/config"
	"github.com/skillforge/skill-registry/internal/metadata"
	"github.com/skillforge/skill-registry/internal/observability"
	"github.com/skillforge/skill-registry/internal/registry"
	"github.com/skillforge/skill-registry/internal/trust"
	"github.com/skillforge/skill-registry/internal/validation"
)

// configureSupplyChain installs the namespace policies and the revocation relay from supply_chain (ADP-E06).
func configureSupplyChain(reg *registry.Registry, cfg *config.Config) error {
	pol := make(map[string]trust.NamespacePolicy, len(cfg.SupplyChain.Namespaces))
	for ns, p := range cfg.SupplyChain.Namespaces {
		pol[ns] = trust.NamespacePolicy{Curated: p.Curated, Sources: p.Sources}
	}
	reg.SetNamespacePolicies(pol)
	rc := cfg.SupplyChain.RevocationRelay
	if rc.SkgateURL == "" {
		return nil
	}
	relay, err := registry.NewSkgateRelay(rc.SkgateURL, os.Getenv(rc.TokenEnv))
	if err != nil {
		return fmt.Errorf("revocation relay (token from $%s): %w", rc.TokenEnv, err)
	}
	reg.SetRevocationRelay(relay)
	return nil
}

// relayRevocationsCommand reconciles the gate with every withdrawn version (idempotent; run it after a gate outage):
//
//	skill-registry admin relay-revocations [--config ./config.yaml]
func relayRevocationsCommand() {
	configPath := "./config.yaml"
	for i := 3; i < len(os.Args); i++ {
		if os.Args[i] == "--config" && i+1 < len(os.Args) {
			configPath = os.Args[i+1]
			i++
			continue
		}
		fmt.Fprintf(os.Stderr, "unknown argument %q\n", os.Args[i])
		os.Exit(2)
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	if err := cfg.Validate(); err != nil {
		log.Fatalf("invalid config: %v", err)
	}
	repo, err := metadata.NewRepositoryWithConfig(cfg.Database.Driver, databaseDSN(cfg))
	if err != nil {
		log.Fatalf("open database: %v", err)
	}
	defer repo.Close()
	store, err := newStorageBackend(context.Background(), cfg)
	if err != nil {
		log.Fatalf("storage: %v", err)
	}
	reg := registry.NewRegistry(repo, store, validation.NewValidator(cfg.Storage.MaxPackageSizeMB, cfg.Validation.BlockedExtensions), observability.NewLogger())
	if err := configureSupplyChain(reg, cfg); err != nil {
		log.Fatalf("supply chain: %v", err)
	}
	rep, err := reg.RelayRevocations(context.Background(), "relay-revocations")
	if rep != nil {
		out, _ := json.MarshalIndent(rep, "", "  ")
		fmt.Println(string(out))
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "relay incomplete: %v\n", err)
		os.Exit(1)
	}
}
