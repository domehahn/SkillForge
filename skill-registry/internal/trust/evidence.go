package trust

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/skillforge/skill-registry/internal/treedigest"
)

const (
	evidenceSchemaV1    = "1.0"
	evidenceProvider    = "skil"
	maxEvidenceLifetime = 90 * 24 * time.Hour
	maxClockSkew        = 5 * time.Minute
)

type evidenceSubject struct {
	Digest       string `json:"digest"`
	ArtifactType string `json:"artifact_type"`
	Name         string `json:"name,omitempty"`
	Version      string `json:"version,omitempty"`
	// TreeDigest is skil's signed archive-to-tree mapping (skil #131); it is part of the canonical evidence_digest, so it must be
	// mirrored here or every evidence emitted by the current `skil evidence emit` fails the digest check.
	TreeDigest string `json:"tree_digest,omitempty"`
}

type evidenceScan struct {
	Status        string `json:"status"`
	Verdict       string `json:"verdict"`
	CriticalCount int    `json:"critical_count"`
	HighCount     int    `json:"high_count"`
	MediumCount   int    `json:"medium_count"`
	LowCount      int    `json:"low_count"`
}

type evidenceVerification struct {
	DeclaredVsObservedMatch bool     `json:"declared_vs_observed_match"`
	Mismatches              []string `json:"mismatches"`
}

type evidenceAssurance struct {
	ClosureState               string  `json:"closure_state"`
	CompletenessClassification string  `json:"completeness_classification"`
	CompletionRatio            float64 `json:"completion_ratio"`
}

type evidenceRisk struct {
	TrustScore float64 `json:"trust_score"`
	TrustLevel string  `json:"trust_level"`
}

// securityEvidenceV1 mirrors skil internal/evidence SecurityEvidenceV1.
type securityEvidenceV1 struct {
	SchemaVersion   string               `json:"schema_version"`
	Provider        string               `json:"provider"`
	ProviderVersion string               `json:"provider_version"`
	Subject         evidenceSubject      `json:"subject"`
	Scan            evidenceScan         `json:"scan"`
	Verification    evidenceVerification `json:"verification"`
	Assurance       evidenceAssurance    `json:"assurance"`
	Capabilities    []string             `json:"capabilities"`
	Risk            evidenceRisk         `json:"risk"`
	Complete        bool                 `json:"complete"`
	IssuedAt        time.Time            `json:"issued_at"`
	ExpiresAt       time.Time            `json:"expires_at,omitempty"`
	EvidenceDigest  string               `json:"evidence_digest"`
	// Signed but not part of evidence_digest (skil WP10): the skill declaration and the per-skill BOM.
	Skill *skillDeclaration `json:"skill,omitempty"`
	SBOM  *skillBOM         `json:"sbom,omitempty"`
}

// computeDigest reproduces skil's SecurityEvidenceV1.ComputeEvidenceDigest.
func (e *securityEvidenceV1) computeDigest() string {
	type canonical struct {
		SchemaVersion   string               `json:"schema_version"`
		Provider        string               `json:"provider"`
		ProviderVersion string               `json:"provider_version"`
		Subject         evidenceSubject      `json:"subject"`
		Scan            evidenceScan         `json:"scan"`
		Verification    evidenceVerification `json:"verification"`
		Assurance       evidenceAssurance    `json:"assurance"`
		Capabilities    []string             `json:"capabilities"`
		Risk            evidenceRisk         `json:"risk"`
		Complete        bool                 `json:"complete"`
		IssuedAt        string               `json:"issued_at"`
	}
	data, _ := json.Marshal(canonical{
		e.SchemaVersion, e.Provider, e.ProviderVersion, e.Subject, e.Scan, e.Verification,
		e.Assurance, e.Capabilities, e.Risk, e.Complete, e.IssuedAt.Format(time.RFC3339),
	})
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// EvidenceResult is what the server derived from a successfully verified evidence envelope.
type EvidenceResult struct {
	KeyID          string
	ScanStatus     string // ScanPassed or ScanFailed
	IssuedAt       time.Time
	ExpiresAt      time.Time
	EvidenceDigest string
}

// EvidenceSubject names the version the evidence has to describe.
type EvidenceSubject struct {
	DigestHex string // server-computed sha256, lowercase hex, no prefix
	Name      string
	Version   string
	// Namespace is the namespace the version is published in; a signed skill declaration must name it.
	Namespace string
	// Tree is the tree the server read from the STORED archive (skillspec docs/tree-digest.md). When set, the evidence must carry
	// subject.tree_digest equal to Tree.Digest, and a signed BOM must list exactly its files.
	Tree *treedigest.Tree
	// Policy is the supply-chain policy of the namespace (nil: no curated rules).
	Policy *NamespacePolicy
	// Provenance is what the server verified from the version's provenance (nil: the version is unsigned).
	Provenance *ProvenanceFacts
	// Kind is the artifact kind the version is stored under. The signed subject.artifact_type must fit it (checkArtifactType).
	Kind string
}

// Signed subject.artifact_type values of skil evidence (skillspec docs/artifact-kinds.md): hook-package is a hook, skill-package and the
// older compiled-skill are a skill.
const (
	artifactTypeHookPackage   = "hook-package"
	artifactTypeSkillPackage  = "skill-package"
	artifactTypeCompiledSkill = "compiled-skill"
)

// checkArtifactType binds the kind the scanner signed to the kind the registry stores the version under, in both directions: hook evidence
// is accepted for a hook artifact only, a hook artifact accepts hook evidence only, and a skill artifact accepts skill evidence only. The
// admission (skgate) derives the artifact kind from this signed member, so evidence of the other kind must never be served for a version.
func checkArtifactType(artifactType, kind string) error {
	switch {
	case artifactType == artifactTypeHookPackage && kind != "hook":
		return fmt.Errorf("evidence is for a hook package (subject.artifact_type %q) but the version is stored as %q", artifactType, kind)
	case kind == "hook" && artifactType != artifactTypeHookPackage:
		return fmt.Errorf("the version is a hook but the evidence subject.artifact_type is %q, not %q", artifactType, artifactTypeHookPackage)
	case kind == "skill" && artifactType != "" && artifactType != artifactTypeSkillPackage && artifactType != artifactTypeCompiledSkill:
		return fmt.Errorf("the version is a skill but the evidence subject.artifact_type is %q", artifactType)
	}
	return nil
}

// VerifyEvidence verifies skil security evidence v1 and derives the scan status
// from it. Evidence that does not establish a clear pass or an explicit fail
// (for example WARN/REVIEW or incomplete evidence) is rejected rather than
// guessed at.
func VerifyEvidence(env *Envelope, keys []Key, subject EvidenceSubject, now time.Time) (*EvidenceResult, error) {
	if len(subject.DigestHex) != 64 {
		return nil, errors.New("subject digest must be a 64 character sha256 hex string")
	}
	payload, keyID, err := verifyEnvelope(env, PayloadTypeEvidenceV1, UsageEvidence, keys, now)
	if err != nil {
		return nil, err
	}
	var ev securityEvidenceV1
	if err := json.Unmarshal(payload, &ev); err != nil {
		return nil, fmt.Errorf("evidence is not valid JSON: %w", err)
	}
	if ev.SchemaVersion != evidenceSchemaV1 || ev.Provider != evidenceProvider {
		return nil, fmt.Errorf("unsupported evidence schema %q from provider %q", ev.SchemaVersion, ev.Provider)
	}
	if got := ev.computeDigest(); got != ev.EvidenceDigest {
		return nil, errors.New("evidence_digest does not match the evidence content")
	}
	if !strings.EqualFold(strings.TrimPrefix(ev.Subject.Digest, "sha256:"), subject.DigestHex) {
		return nil, errors.New("evidence subject digest does not match the stored artifact")
	}
	if ev.Subject.Name != "" && subject.Name != "" && ev.Subject.Name != subject.Name {
		return nil, fmt.Errorf("evidence subject name %q does not match %q", ev.Subject.Name, subject.Name)
	}
	if ev.Subject.Version != "" && subject.Version != "" && ev.Subject.Version != subject.Version {
		return nil, fmt.Errorf("evidence subject version %q does not match %q", ev.Subject.Version, subject.Version)
	}
	if err := checkArtifactType(ev.Subject.ArtifactType, subject.Kind); err != nil {
		return nil, err
	}
	if err := bindTreeAndDeclaration(&ev, subject); err != nil {
		return nil, err
	}
	if ev.IssuedAt.IsZero() || ev.IssuedAt.After(now.Add(maxClockSkew)) {
		return nil, errors.New("evidence issued_at is missing or in the future")
	}
	if ev.ExpiresAt.IsZero() {
		return nil, errors.New("evidence has no expires_at; unbounded evidence is not accepted")
	}
	if !ev.ExpiresAt.After(now) {
		return nil, errors.New("evidence has expired")
	}
	if !ev.ExpiresAt.After(ev.IssuedAt) || ev.ExpiresAt.Sub(ev.IssuedAt) > maxEvidenceLifetime {
		return nil, errors.New("evidence validity window is invalid")
	}

	status := strings.ToUpper(ev.Scan.Status)
	verdict := strings.ToUpper(ev.Scan.Verdict)
	var derived string
	switch {
	case status == "FAIL" || verdict == "BLOCK" || ev.Scan.CriticalCount > 0 || ev.Scan.HighCount > 0:
		derived = ScanFailed
	case status == "PASS" && verdict == "CLEAR" && ev.Complete && strings.ToUpper(ev.Assurance.ClosureState) == "SAFE":
		derived = ScanPassed
	default:
		return nil, fmt.Errorf("evidence does not establish a pass or a fail (status=%s verdict=%s complete=%t closure=%s)",
			ev.Scan.Status, ev.Scan.Verdict, ev.Complete, ev.Assurance.ClosureState)
	}
	return &EvidenceResult{KeyID: keyID, ScanStatus: derived, IssuedAt: ev.IssuedAt, ExpiresAt: ev.ExpiresAt, EvidenceDigest: ev.EvidenceDigest}, nil
}
