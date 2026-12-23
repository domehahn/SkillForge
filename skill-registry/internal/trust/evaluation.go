package trust

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/skillforge/skill-registry/internal/treedigest"
)

// PayloadTypeVerifiedEvaluationV1 is skeval's Verified Evaluation (schema skeval.verified-evaluation/v1): the independent verifier's signed
// statement about an evaluation run of exactly one package and tree. skgate requires it when its policy sets assurance.require_evaluation.
const PayloadTypeVerifiedEvaluationV1 = "application/vnd.skeval.verified-evaluation.v1+json"

const (
	verifiedEvaluationSchemaV1    = "skeval.verified-evaluation/v1"
	maxVerifiedEvaluationLifetime = 7 * 24 * time.Hour // skeval's verifier refuses a longer verified_lifetime_seconds
)

// verifiedEvaluationV1 is the part of skeval record.VerifiedEvaluation the registry binds. The registry STORES and SERVES the envelope; it does
// not decide whether the evaluation counts (positivity, coverage, harness, model mode and pinned specification are skgate's admission policy),
// so unknown members are ignored here and the bytes are forwarded unchanged.
type verifiedEvaluationV1 struct {
	SchemaVersion string `json:"schema_version"`
	Subject       struct {
		PackageDigest  string `json:"package_digest"`
		TreeDigest     string `json:"tree_digest"`
		ArtifactDigest string `json:"artifact_digest"`
	} `json:"subject"`
	VerifierKeyID  string    `json:"verifier_key_id"`
	VerifiedAt     time.Time `json:"verified_at"`
	ExpiresAt      time.Time `json:"expires_at"`
	HarnessAdapter string    `json:"harness_adapter"`
	Passed         bool      `json:"passed"`
}

// EvaluationSubject names the stored version a Verified Evaluation has to describe.
type EvaluationSubject struct {
	DigestHex string           // server-computed sha256 of the stored archive, lowercase hex, no prefix
	Tree      *treedigest.Tree // the tree read from the STORED archive; required
}

// EvaluationResult is what the server derived from a verified Verified Evaluation envelope.
type EvaluationResult struct {
	KeyID          string
	VerifiedAt     time.Time
	ExpiresAt      time.Time
	HarnessAdapter string
	Passed         bool
}

// VerifyVerifiedEvaluation checks a skeval Verified Evaluation: DSSE signature by a namespace key registered for usage "evaluation" (and by no
// key of another usage), the signer named in the payload, subject.package_digest equal to the stored archive and subject.tree_digest (and
// artifact_digest, when present) equal to the tree of the stored archive, and a bounded, unexpired validity window.
func VerifyVerifiedEvaluation(env *Envelope, keys []Key, subject EvaluationSubject, now time.Time) (*EvaluationResult, error) {
	if len(subject.DigestHex) != 64 {
		return nil, errors.New("subject digest must be a 64 character sha256 hex string")
	}
	if subject.Tree == nil || subject.Tree.Digest == "" {
		return nil, errors.New("the stored package tree is required to bind a verified evaluation")
	}
	payload, keyID, err := verifyEnvelope(env, PayloadTypeVerifiedEvaluationV1, UsageEvaluation, keys, now)
	if err != nil {
		return nil, err
	}
	var ve verifiedEvaluationV1
	if err := json.Unmarshal(payload, &ve); err != nil {
		return nil, fmt.Errorf("verified evaluation is not valid JSON: %w", err)
	}
	if ve.SchemaVersion != verifiedEvaluationSchemaV1 {
		return nil, fmt.Errorf("unsupported verified evaluation schema %q", ve.SchemaVersion)
	}
	if ve.VerifierKeyID != keyID {
		return nil, fmt.Errorf("verified evaluation names verifier %q but is signed by %q", ve.VerifierKeyID, keyID)
	}
	if ve.Subject.PackageDigest != "sha256:"+strings.ToLower(subject.DigestHex) {
		return nil, errors.New("verified evaluation subject.package_digest is not the stored artifact")
	}
	if ve.Subject.TreeDigest != subject.Tree.Digest {
		return nil, fmt.Errorf("verified evaluation subject.tree_digest %s is not the tree of the stored package (%s)", ve.Subject.TreeDigest, subject.Tree.Digest)
	}
	if ve.Subject.ArtifactDigest != "" && ve.Subject.ArtifactDigest != subject.Tree.Digest {
		return nil, errors.New("verified evaluation subject.artifact_digest is not the tree of the stored package")
	}
	if ve.VerifiedAt.IsZero() || ve.VerifiedAt.After(now.Add(maxClockSkew)) {
		return nil, errors.New("verified evaluation verified_at is missing or in the future")
	}
	if ve.ExpiresAt.IsZero() || !ve.ExpiresAt.After(now) {
		return nil, errors.New("verified evaluation has no expires_at or has expired")
	}
	if !ve.ExpiresAt.After(ve.VerifiedAt) || ve.ExpiresAt.Sub(ve.VerifiedAt) > maxVerifiedEvaluationLifetime {
		return nil, errors.New("verified evaluation validity window is invalid")
	}
	return &EvaluationResult{KeyID: keyID, VerifiedAt: ve.VerifiedAt, ExpiresAt: ve.ExpiresAt, HarnessAdapter: ve.HarnessAdapter, Passed: ve.Passed}, nil
}
