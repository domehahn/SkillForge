package registry

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/skillforge/skill-registry/internal/metadata"
	"github.com/skillforge/skill-registry/internal/trust"
	"github.com/skillforge/skill-registry/internal/trust/trusttest"
)

// verifiedEvaluation builds a skeval Verified Evaluation payload (schema skeval.verified-evaluation/v1) for the stored package and tree.
func verifiedEvaluation(signer *trusttest.Signer, digest, tree string, verified time.Time, mutate func(map[string]any)) trust.Envelope {
	ve := map[string]any{"schema_version": "skeval.verified-evaluation/v1", "harness_adapter": "skeval-scripted", "model_mode": "scripted", "passed": true,
		"subject": map[string]any{"package_digest": "sha256:" + digest, "tree_digest": tree, "artifact_digest": tree}, "verifier_key_id": signer.KeyID,
		"verified_at": verified.UTC().Format(time.RFC3339), "expires_at": verified.Add(24 * time.Hour).UTC().Format(time.RFC3339), "spec_digest": "sha256:" + strings.Repeat("a", 64)}
	if mutate != nil {
		mutate(ve)
	}
	raw, _ := json.Marshal(ve)
	return signer.SignPayload(trust.PayloadTypeVerifiedEvaluationV1, raw, signer.KeyID)
}

// A skeval Verified Evaluation is a third kind of signed evidence: accepted only from a namespace key registered for usage "evaluation", bound to
// the stored archive and its tree, served by digest from the evidence index (current.evaluation) and superseded by a newer one. It never changes
// signature/scan status or eligibility; skgate decides whether it counts.
func TestVerifiedEvaluationIsStoredBoundAndServed(t *testing.T) {
	reg, cleanup := setupTestRegistry(t)
	defer cleanup()
	ctx := context.Background()
	a := newAttestor(t, reg, "test")
	pkg := createTestPackage(t)
	d := trusttest.Sha256Hex(pkg)
	prov := a.prov.Provenance(d)
	if _, err := publishSkill(t, reg, &prov, "alice"); err != nil {
		t.Fatal(err)
	}
	tree := trusttest.TreeDigest(pkg)
	verifier := trusttest.NewSigner()
	now := reg.now().Add(-time.Minute)
	submit := func(env trust.Envelope) (*SubmitOutcome, error) {
		return reg.SubmitSignedEvidence(ctx, "skill", "test", "hello-skill", "1.0.0", &env, "ci")
	}
	// not yet a registered evaluation key; the evidence key (usage evidence) does not verify an evaluation either
	if _, err := submit(verifiedEvaluation(verifier, d, tree, now, nil)); err == nil {
		t.Fatal("a verified evaluation signed by an unregistered key was accepted")
	}
	if _, err := submit(verifiedEvaluation(a.ev, d, tree, now, nil)); err == nil || !strings.Contains(err.Error(), `not "evaluation"`) {
		t.Fatalf("a verified evaluation signed by an evidence key: %v", err)
	}
	if _, err := reg.RegisterTrustedKey(ctx, "test", verifier.PubB64, trust.UsageEvaluation, "skeval verifier", nil, "admin"); err != nil {
		t.Fatal(err)
	}
	refusals := map[string]func(map[string]any){
		"another package": func(m map[string]any) {
			m["subject"].(map[string]any)["package_digest"] = "sha256:" + strings.Repeat("b", 64)
		},
		"another tree":      func(m map[string]any) { m["subject"].(map[string]any)["tree_digest"] = "sha256:" + d },
		"another artifact":  func(m map[string]any) { m["subject"].(map[string]any)["artifact_digest"] = "sha256:" + d },
		"another verifier":  func(m map[string]any) { m["verifier_key_id"] = a.ev.KeyID },
		"wrong schema":      func(m map[string]any) { m["schema_version"] = "skeval.verified-evaluation/v0" },
		"expired":           func(m map[string]any) { m["expires_at"] = now.Add(-time.Second).UTC().Format(time.RFC3339) },
		"no expiry":         func(m map[string]any) { delete(m, "expires_at") },
		"overlong validity": func(m map[string]any) { m["expires_at"] = now.Add(8 * 24 * time.Hour).UTC().Format(time.RFC3339) },
		"future":            func(m map[string]any) { m["verified_at"] = now.Add(time.Hour).UTC().Format(time.RFC3339) },
	}
	for name, mutate := range refusals {
		if _, err := submit(verifiedEvaluation(verifier, d, tree, now, mutate)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	first := verifiedEvaluation(verifier, d, tree, now, nil)
	out, err := submit(first)
	if err != nil || out.Type != metadata.EvidenceTypeEvaluation || out.SignerKeyID != verifier.KeyID {
		t.Fatalf("bound verified evaluation: %+v %v", out, err)
	}
	v, _ := reg.repo.GetArtifactVersion(ctx, "skill", "test", "hello-skill", "1.0.0")
	if v.SignatureStatus != trust.SigVerified || v.ScanStatus == trust.ScanPassed {
		t.Fatalf("an evaluation changed the version state: %s %s", v.SignatureStatus, v.ScanStatus)
	}
	list, err := reg.ListEvidence(ctx, "skill", "test", "hello-skill", "1.0.0", false, "cons")
	if err != nil {
		t.Fatal(err)
	}
	cur, ok := list.Current[metadata.EvidenceTypeEvaluation]
	if !ok || cur.Digest != out.EvidenceDigest || cur.PayloadType != trust.PayloadTypeVerifiedEvaluationV1 {
		t.Fatalf("current evaluation: %+v", list.Current)
	}
	_, body, err := reg.GetEvidence(ctx, "skill", "test", "hello-skill", "1.0.0", cur.Digest, false, "cons")
	if err != nil || string(body) != string(trusttest.JSON(first)) && metadata.EvidenceDigest(body) != cur.Digest {
		t.Fatalf("served evaluation: %v", err)
	}
	// a newer evaluation supersedes the first one: only the newest is current and served
	second := verifiedEvaluation(verifier, d, tree, now.Add(time.Second), nil)
	out2, err := submit(second)
	if err != nil {
		t.Fatal(err)
	}
	list, _ = reg.ListEvidence(ctx, "skill", "test", "hello-skill", "1.0.0", false, "cons")
	if list.Current[metadata.EvidenceTypeEvaluation].Digest != out2.EvidenceDigest {
		t.Fatalf("the newer evaluation is not current: %+v", list.Current)
	}
	if _, _, err := reg.GetEvidence(ctx, "skill", "test", "hello-skill", "1.0.0", out.EvidenceDigest, false, "cons"); err == nil {
		t.Fatal("a superseded evaluation is still served")
	}
	if _, err := submit(first); err == nil {
		t.Fatal("a superseded evaluation was accepted again (replay)")
	}
	// revoking the verifier key withdraws its evaluation
	if _, err := reg.RevokeTrustedKey(ctx, "test", verifier.KeyID, "compromised", "admin"); err != nil {
		t.Fatal(err)
	}
	list, _ = reg.ListEvidence(ctx, "skill", "test", "hello-skill", "1.0.0", false, "cons")
	if _, ok := list.Current[metadata.EvidenceTypeEvaluation]; ok {
		t.Fatal("the evaluation of a revoked verifier key is still current")
	}
}

// Regression: revoking a key that had signed evidence which was later superseded aborted the revocation ("evidence references are immutable":
// a superseded reference is terminal in the store, and the cascade tried to move it to revoked). The key stayed active.
func TestRevokingAKeyWithSupersededEvidenceSucceeds(t *testing.T) {
	reg, cleanup := setupTestRegistry(t)
	defer cleanup()
	ctx := context.Background()
	a := newAttestor(t, reg, "test")
	pkg := createTestPackage(t)
	d := trusttest.Sha256Hex(pkg)
	prov := a.prov.Provenance(d)
	if _, err := publishSkill(t, reg, &prov, "alice"); err != nil {
		t.Fatal(err)
	}
	for _, issued := range []time.Time{reg.now().Add(-2 * time.Hour), reg.now().Add(-time.Hour)} {
		env := a.ev.Evidence(passingFor(reg, d, "hello-skill", "1.0.0", issued))
		if _, err := reg.SubmitSignedEvidence(ctx, "skill", "test", "hello-skill", "1.0.0", &env, "ci"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := reg.RevokeTrustedKey(ctx, "test", a.ev.KeyID, "compromised", "admin"); err != nil {
		t.Fatalf("revocation of a key with superseded evidence: %v", err)
	}
	v, _ := reg.repo.GetArtifactVersion(ctx, "skill", "test", "hello-skill", "1.0.0")
	if v.ScanStatus != trust.ScanRejected {
		t.Fatalf("scan status after revocation: %s", v.ScanStatus)
	}
}
