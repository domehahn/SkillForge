package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"

	"github.com/skillforge/skill-registry/internal/metadata"
)

// migrateTrustCommand brings an existing deployment in line with the evidence contract:
//
//	skill-registry admin migrate-trust --db ./data/registry.db [--dry-run]
//	skill-registry admin migrate-trust --db-driver postgres --db-dsn "$DSN" [--dry-run]
//
// Schema changes (evidence_refs and friends) are applied automatically when the database is opened.
// This command performs the data part, fails closed and never invents evidence: scans that cannot be
// backed by an accepted evidence reference are demoted to pending, versions that claim a verification
// without a verification record are demoted to unsigned, and dist-tags that point at versions which are not
// verified with an accepted evidence reference are removed. Run it with --dry-run first and take a backup.
func migrateTrustCommand() {
	dbPath, dbDriver, dbDSN := "./data/registry.db", "sqlite", ""
	dryRun := false
	for i := 3; i < len(os.Args); i++ {
		switch {
		case os.Args[i] == "--db" && i+1 < len(os.Args):
			dbPath = os.Args[i+1]
			i++
		case os.Args[i] == "--db-driver" && i+1 < len(os.Args):
			dbDriver = os.Args[i+1]
			i++
		case os.Args[i] == "--db-dsn" && i+1 < len(os.Args):
			dbDSN = os.Args[i+1]
			i++
		case os.Args[i] == "--dry-run":
			dryRun = true
		default:
			fmt.Fprintf(os.Stderr, "unknown argument %q\n", os.Args[i])
			os.Exit(2)
		}
	}
	dsn := dbPath
	if dbDriver != "sqlite" {
		dsn = dbDSN
	}
	repo, err := metadata.NewRepositoryWithConfig(dbDriver, dsn)
	if err != nil {
		fmt.Fprintf(os.Stderr, "open database: %v\n", err)
		os.Exit(1)
	}
	defer repo.Close()
	report, err := repo.MigrateTrustState(context.Background(), dryRun, "migrate-trust")
	if err != nil {
		fmt.Fprintf(os.Stderr, "migration failed (nothing was changed): %v\n", err)
		os.Exit(1)
	}
	out, _ := json.MarshalIndent(report, "", "  ")
	fmt.Println(string(out))
	if len(report.ScanDemoted)+len(report.SignatureDemoted)+len(report.TagsRemoved) > 0 && !dryRun {
		fmt.Fprintln(os.Stderr, "legacy statuses were demoted: affected versions must be re-attested with signed evidence")
	}
}
