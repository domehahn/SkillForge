// Package trusttest produces real Ed25519 DSSE envelopes in the formats skil emits,
// implemented independently of the verifier so tests cross-check both sides.
// It is for tests only.
package trusttest

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	"github.com/skillforge/skill-registry/internal/trust"
)

// Signer holds a real Ed25519 key pair.
type Signer struct {
	Pub    ed25519.PublicKey
	Priv   ed25519.PrivateKey
	KeyID  string
	PubB64 string
}

// NewSigner generates a fresh key pair.
func NewSigner() *Signer {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		panic(err)
	}
	sum := sha256.Sum256(pub)
	return &Signer{Pub: pub, Priv: priv, KeyID: "sha256:" + hex.EncodeToString(sum[:]), PubB64: base64.StdEncoding.EncodeToString(pub)}
}

// Sha256Hex returns the lowercase hex sha256 of data.
func Sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func pae(payloadType string, payload []byte) []byte {
	return []byte(fmt.Sprintf("DSSEv1 %d %s %d %s", len(payloadType), payloadType, len(payload), payload))
}

// SignPayload wraps payload in a DSSE envelope signed by s, claiming keyID.
func (s *Signer) SignPayload(payloadType string, payload []byte, keyID string) trust.Envelope {
	sig := ed25519.Sign(s.Priv, pae(payloadType, payload))
	return trust.Envelope{PayloadType: payloadType, Payload: base64.StdEncoding.EncodeToString(payload),
		Signatures: []trust.Signature{{KeyID: keyID, Sig: base64.StdEncoding.EncodeToString(sig)}}}
}

// Provenance builds an in-toto/SLSA provenance envelope for subjectDigestHex like `skil provenance create`.
func (s *Signer) Provenance(subjectDigestHex string) trust.Envelope {
	statement := map[string]interface{}{
		"_type":         "https://in-toto.io/Statement/v1",
		"subject":       []map[string]interface{}{{"name": "pkg.tgz", "digest": map[string]string{"sha256": subjectDigestHex}}},
		"predicateType": "https://slsa.dev/provenance/v1",
		"predicate": map[string]interface{}{
			"buildDefinition": map[string]interface{}{"buildType": "https://github.com/domehahn/skil/build/v1",
				"externalParameters": map[string]string{"source_repository": "https://github.com/acme/demo", "source_commit": "0123456789abcdef0123456789abcdef01234567"}},
			"runDetails": map[string]interface{}{"builder": map[string]string{"id": "ci"},
				"metadata": map[string]string{"startedOn": "2026-12-14T10:00:00Z", "finishedOn": "2026-12-14T10:00:00Z"}},
		},
	}
	payload, _ := json.Marshal(statement)
	return s.SignPayload(trust.PayloadTypeInToto, payload, s.KeyID)
}

// EvidenceOpts parameterises security evidence v1.
type EvidenceOpts struct {
	DigestHex string
	Name      string
	Version   string
	Status    string // PASS | WARN | FAIL
	Verdict   string // CLEAR | REVIEW | BLOCK
	Closure   string // SAFE | UNSAFE | UNKNOWN
	Complete  bool
	High      int
	Issued    time.Time
	Expires   time.Time
	// TreeDigest is subject.tree_digest (skillspec tree digest v1 of the package); part of the canonical evidence_digest like in skil.
	TreeDigest string
	// Skill and SBOM are the signed members skil emits outside evidence_digest (skil.skill-declaration/v1, skil.skill-bom/v1).
	Skill map[string]interface{}
	SBOM  map[string]interface{}
	// ArtifactType is the signed subject.artifact_type; empty means "compiled-skill" (the value these fixtures always carried).
	ArtifactType string
}

// PassingEvidence returns options describing a clean, complete scan valid for 24h from issued.
func PassingEvidence(digestHex, name, version string, issued time.Time) EvidenceOpts {
	return EvidenceOpts{DigestHex: digestHex, Name: name, Version: version, Status: "PASS", Verdict: "CLEAR", Closure: "SAFE",
		Complete: true, Issued: issued, Expires: issued.Add(24 * time.Hour)}
}

// Evidence builds a skil security-evidence-v1 DSSE envelope.
func (s *Signer) Evidence(o EvidenceOpts) trust.Envelope { return s.EvidenceAs(o, s.KeyID) }

// EvidenceAs is Evidence with an explicit claimed key id.
func (s *Signer) EvidenceAs(o EvidenceOpts, keyID string) trust.Envelope {
	artifactType := o.ArtifactType
	if artifactType == "" {
		artifactType = "compiled-skill"
	}
	subject := map[string]string{"digest": "sha256:" + o.DigestHex, "artifact_type": artifactType}
	if o.Name != "" {
		subject["name"] = o.Name
	}
	if o.Version != "" {
		subject["version"] = o.Version
	}
	if o.TreeDigest != "" {
		subject["tree_digest"] = o.TreeDigest
	}
	scan := map[string]interface{}{"status": o.Status, "verdict": o.Verdict, "critical_count": 0, "high_count": o.High, "medium_count": 0, "low_count": 0}
	verification := map[string]interface{}{"declared_vs_observed_match": false, "mismatches": []string{"verification evidence unavailable in scan result"}}
	assurance := map[string]interface{}{"closure_state": o.Closure, "completeness_classification": "FULL", "completion_ratio": 1.0}
	risk := map[string]interface{}{"trust_score": 0.0, "trust_level": "UNVERIFIED"}

	// Digest over the canonical (field ordered) form skil defines.
	type orderedSubject struct {
		Digest       string `json:"digest"`
		ArtifactType string `json:"artifact_type"`
		Name         string `json:"name,omitempty"`
		Version      string `json:"version,omitempty"`
		TreeDigest   string `json:"tree_digest,omitempty"`
	}
	type orderedScan struct {
		Status        string `json:"status"`
		Verdict       string `json:"verdict"`
		CriticalCount int    `json:"critical_count"`
		HighCount     int    `json:"high_count"`
		MediumCount   int    `json:"medium_count"`
		LowCount      int    `json:"low_count"`
	}
	type orderedVerification struct {
		Match      bool     `json:"declared_vs_observed_match"`
		Mismatches []string `json:"mismatches"`
	}
	type orderedAssurance struct {
		Closure string  `json:"closure_state"`
		Class   string  `json:"completeness_classification"`
		Ratio   float64 `json:"completion_ratio"`
	}
	type orderedRisk struct {
		Score float64 `json:"trust_score"`
		Level string  `json:"trust_level"`
	}
	canon, _ := json.Marshal(struct {
		SchemaVersion   string              `json:"schema_version"`
		Provider        string              `json:"provider"`
		ProviderVersion string              `json:"provider_version"`
		Subject         orderedSubject      `json:"subject"`
		Scan            orderedScan         `json:"scan"`
		Verification    orderedVerification `json:"verification"`
		Assurance       orderedAssurance    `json:"assurance"`
		Capabilities    []string            `json:"capabilities"`
		Risk            orderedRisk         `json:"risk"`
		Complete        bool                `json:"complete"`
		IssuedAt        string              `json:"issued_at"`
	}{"1.0", "skil", "test", orderedSubject{"sha256:" + o.DigestHex, artifactType, o.Name, o.Version, o.TreeDigest},
		orderedScan{o.Status, o.Verdict, 0, o.High, 0, 0},
		orderedVerification{false, []string{"verification evidence unavailable in scan result"}},
		orderedAssurance{o.Closure, "FULL", 1.0}, []string{}, orderedRisk{0, "UNVERIFIED"}, o.Complete, o.Issued.UTC().Format(time.RFC3339)})
	sum := sha256.Sum256(canon)

	doc := map[string]interface{}{
		"schema_version": "1.0", "provider": "skil", "provider_version": "test",
		"subject": subject, "scan": scan, "verification": verification, "assurance": assurance,
		"capabilities": []string{}, "risk": risk, "complete": o.Complete,
		"issued_at": o.Issued.UTC().Format(time.RFC3339), "expires_at": o.Expires.UTC().Format(time.RFC3339),
		"evidence_digest": "sha256:" + hex.EncodeToString(sum[:]),
	}
	if o.Skill != nil {
		doc["skill"] = o.Skill
	}
	if o.SBOM != nil {
		doc["sbom"] = o.SBOM
	}
	payload, _ := json.Marshal(doc)
	return s.SignPayload(trust.PayloadTypeEvidenceV1, payload, keyID)
}

// JSON marshals an envelope.
func JSON(env trust.Envelope) []byte {
	b, _ := json.Marshal(env)
	return b
}
