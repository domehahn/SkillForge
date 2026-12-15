package trust

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

// Evidence emitted by the current skil CLI carries subject.tree_digest inside the canonical evidence_digest.
func TestRealSkilEvidenceWithTreeDigestVerifies(t *testing.T) {
	raw, err := os.ReadFile("testdata/skil/evidence-tree-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	pubRaw, _ := os.ReadFile("testdata/skil/evidence-tree-public-key.b64")
	pub, err := ParsePublicKey(strings.TrimSpace(string(pubRaw)))
	if err != nil {
		t.Fatal(err)
	}
	var env Envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatal(err)
	}
	keys := []Key{{KeyID: KeyID(pub), PublicKey: pub, Usage: UsageEvidence, Status: KeyStatusActive}}
	subject := EvidenceSubject{DigestHex: "c5d239a51c47829cda0f2ac96deb1bffbe485a7ba5fd44fcbbfc0ed11bfb39a5", Name: "e2e-skill", Version: "1.0.0"}
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	res, err := VerifyEvidence(&env, keys, subject, now)
	if err != nil {
		t.Fatalf("real skil evidence must verify: %v", err)
	}
	if res.ScanStatus != ScanPassed {
		t.Fatalf("scan status %s", res.ScanStatus)
	}
	if _, err := VerifyEvidence(&env, keys, EvidenceSubject{DigestHex: strings.Repeat("0", 64)}, now); err == nil {
		t.Fatal("evidence for another package must be refused")
	}
}
