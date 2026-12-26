package registry

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/skillforge/skill-registry/internal/metadata"
	"github.com/skillforge/skill-registry/internal/trust"
	"github.com/skillforge/skill-registry/internal/validation"
)

var (
	// ErrSignatureRejected is returned when supplied provenance does not verify. Nothing is stored.
	ErrSignatureRejected = errors.New("SIGNATURE_REJECTED")
	// ErrInvalidInput: a publish request whose name, namespace or version is refused by validation (for example a version with build
	// metadata, skillspec pre-release contract v1). A client error: the API answers 400, never 500.
	ErrInvalidInput = errors.New("VALIDATION_FAILED")
	// ErrWithdrawn is returned for yanked or rejected versions.
	ErrWithdrawn = errors.New("VERSION_WITHDRAWN")
	// ErrIntegrity is returned when stored bytes no longer match the recorded digest.
	ErrIntegrity = errors.New("INTEGRITY_FAILURE")
	// ErrSelfPromotion is returned when the identity that published a version tries to promote it.
	ErrSelfPromotion = errors.New("SELF_PROMOTION_FORBIDDEN")
	// ErrEvidenceReplay is returned when an envelope that was already accepted (and later superseded or revoked) is submitted again.
	ErrEvidenceReplay = errors.New("EVIDENCE_REPLAY")
	// ErrNotEligible is returned when a version lacks a verified signature or an accepted evidence reference.
	ErrNotEligible = errors.New("VERSION_NOT_ELIGIBLE")
	// ErrNoEligibleVersion is returned when a policy resolution finds no version that is verified with an accepted evidence reference.
	ErrNoEligibleVersion = errors.New("NO_ELIGIBLE_VERSION")
	// ErrEvidenceGone is returned when an evidence reference is revoked or superseded.
	ErrEvidenceGone = errors.New("EVIDENCE_GONE")
	// ErrEvidenceNotFound is returned for an unknown version or evidence digest.
	ErrEvidenceNotFound = errors.New("EVIDENCE_NOT_FOUND")
)

// ParseEnvelope strictly decodes a DSSE envelope.
func ParseEnvelope(raw []byte) (*trust.Envelope, error) {
	if len(raw) == 0 || len(raw) > trust.MaxEnvelopeBytes*2 {
		return nil, errors.New("envelope size is invalid")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var env trust.Envelope
	if err := dec.Decode(&env); err != nil {
		return nil, fmt.Errorf("envelope is not a valid DSSE JSON document: %w", err)
	}
	if dec.More() {
		return nil, errors.New("envelope has trailing data")
	}
	env.Raw = append([]byte(nil), raw...)
	return &env, nil
}

func (r *Registry) loadKeys(ctx context.Context, namespace string) ([]trust.Key, error) {
	stored, err := r.repo.ListTrustedKeys(ctx, namespace)
	if err != nil {
		return nil, err
	}
	keys := make([]trust.Key, 0, len(stored))
	for _, k := range stored {
		pub, err := trust.ParsePublicKey(k.PublicKey)
		if err != nil {
			continue // corrupt row can never verify anything
		}
		keys = append(keys, trust.Key{KeyID: k.KeyID, PublicKey: pub, Usage: k.Usage, Status: k.Status, NotAfter: k.NotAfter, OverlapUntil: k.OverlapUntil})
	}
	return keys, nil
}

func digestHex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// verifyPublishProvenance verifies provenance supplied with an upload against the
// digest the server computes from the uploaded bytes. A nil envelope yields an
// unsigned version; an envelope that fails verification aborts the publish.
func (r *Registry) verifyPublishProvenance(ctx context.Context, namespace, name, version string, data []byte, env *trust.Envelope, actor string) (*trust.ProvenanceResult, error) {
	if env == nil {
		return nil, nil
	}
	keys, err := r.loadKeys(ctx, namespace)
	if err != nil {
		return nil, err
	}
	res, err := trust.VerifyProvenance(env, keys, digestHex(data), r.now())
	if err != nil {
		_ = r.repo.LogAudit(ctx, &metadata.AuditLog{Action: "publish.signature_rejected", Namespace: namespace, Name: name, Version: version, Actor: actor, Success: false, Message: err.Error()})
		return nil, fmt.Errorf("%w: %v", ErrSignatureRejected, err)
	}
	return res, nil
}

// envelopeBytes returns the exact bytes an envelope was parsed from (what the evidence store keeps).
// Envelopes built in code have no raw form; their canonical JSON is stored instead.
func envelopeBytes(env *trust.Envelope) []byte {
	if env == nil {
		return nil
	}
	if len(env.Raw) > 0 {
		return env.Raw
	}
	b, _ := json.Marshal(env)
	return b
}

func versionTrustFrom(res *trust.ProvenanceResult, at time.Time, env *trust.Envelope) *metadata.VersionTrust {
	if res == nil {
		return nil
	}
	t := at.UTC()
	return &metadata.VersionTrust{SignerKeyID: res.KeyID, SignatureVerifiedAt: &t,
		SourceRepository: res.SourceRepository, SourceCommit: res.SourceCommit, Builder: res.Builder,
		ProvenanceRaw: envelopeBytes(env)}
}

// SubmitOutcome describes what verification of a submitted envelope changed.
type SubmitOutcome struct {
	Type            string `json:"type"`
	SignerKeyID     string `json:"signer_key_id"`
	SignatureStatus string `json:"signature_status"`
	ScanStatus      string `json:"scan_status"`
	// EvidenceDigest is the immutable reference ("sha256:...") of the accepted envelope; fetch it
	// with GET .../versions/{version}/evidence/{digest}.
	EvidenceDigest string `json:"evidence_digest"`
	// Idempotent is true when exactly these bytes were already accepted and nothing changed.
	Idempotent bool `json:"idempotent,omitempty"`
}

// SubmitSignedEvidence verifies a DSSE envelope (provenance or security evidence)
// for an exact published version and derives the resulting status from it. The
// caller cannot choose any status.
func (r *Registry) SubmitSignedEvidence(ctx context.Context, kind, namespace, name, version string, env *trust.Envelope, actor string) (*SubmitOutcome, error) {
	if err := validation.ValidateArtifactKind(strings.ToLower(kind)); err != nil {
		return nil, err
	}
	kind = strings.ToLower(kind)
	v, err := r.repo.GetArtifactVersion(ctx, kind, namespace, name, version)
	if err != nil {
		return nil, err
	}
	if v == nil {
		return nil, fmt.Errorf("artifact version not found")
	}
	if env == nil {
		return nil, errors.New("envelope is required")
	}
	fail := func(err error) (*SubmitOutcome, error) {
		_ = r.repo.LogAudit(ctx, &metadata.AuditLog{Action: "attestation.rejected", Namespace: namespace, Name: name, Version: version, Actor: actor, Success: false, Message: err.Error()})
		return nil, err
	}
	raw := envelopeBytes(env)
	digest := metadata.EvidenceDigest(raw)
	// An accepted reference can never be replaced or replayed: identical bytes that are still the
	// current reference are an idempotent success; anything that was superseded or revoked stays so.
	if existing, err := r.repo.GetEvidenceRef(ctx, kind, namespace, name, version, digest); err != nil {
		return nil, err
	} else if existing != nil {
		if existing.Status == metadata.EvidenceAccepted {
			return &SubmitOutcome{Type: existing.Type, SignerKeyID: existing.SignerKeyID, SignatureStatus: v.SignatureStatus,
				ScanStatus: v.ScanStatus, EvidenceDigest: existing.Digest, Idempotent: true}, nil
		}
		return fail(fmt.Errorf("%w: this exact envelope was already accepted and is now %s (%s); submit new evidence", ErrEvidenceReplay, existing.Status, existing.StatusReason))
	}
	keys, err := r.loadKeys(ctx, namespace)
	if err != nil {
		return nil, err
	}
	now := r.now()
	out := &SubmitOutcome{EvidenceDigest: digest}
	att := &metadata.Attestation{ArtifactVersionID: v.ID, Digest: v.DigestSHA256, CreatedBy: actor, Verified: true,
		Predicate: map[string]interface{}{"payloadType": env.PayloadType, "payload": env.Payload, "signatures": env.Signatures}}
	switch env.PayloadType {
	case trust.PayloadTypeInToto:
		res, err := trust.VerifyProvenance(env, keys, v.DigestSHA256, now)
		if err != nil {
			return fail(fmt.Errorf("%w: %v", ErrSignatureRejected, err))
		}
		if err := r.policyFor(namespace).CheckPublishProvenance(provenanceFacts(res)); err != nil {
			return fail(fmt.Errorf("%w: %v", ErrSignatureRejected, err))
		}
		if err := r.repo.ApplyProvenance(ctx, kind, namespace, name, version, res, now, raw, actor); err != nil {
			return fail(err)
		}
		att.Type, att.SignerKeyID, out.Type, out.SignerKeyID = "provenance", res.KeyID, "provenance", res.KeyID
	case trust.PayloadTypeEvidenceV1:
		subject := trust.EvidenceSubject{DigestHex: v.DigestSHA256, Name: name, Version: version, Namespace: namespace, Policy: r.policyFor(namespace), Kind: kind}
		// The registry binds the evidence to the tree of the bytes it stores (skillspec tree digest). A package whose tree the spec refuses
		// gets no evidence at all: no consumer could install it.
		tree, err := r.storedTree(v)
		if err != nil {
			return fail(fmt.Errorf("%w: %v", ErrSignatureRejected, err))
		}
		subject.Tree = tree
		if vt, err := r.repo.GetVersionTrust(ctx, kind, namespace, name, version); err != nil {
			return nil, err
		} else if vt != nil && v.SignatureStatus == trust.SigVerified {
			subject.Provenance = &trust.ProvenanceFacts{SourceRepository: vt.SourceRepository, SourceCommit: vt.SourceCommit}
		}
		res, err := trust.VerifyEvidence(env, keys, subject, now)
		if err != nil {
			return fail(fmt.Errorf("%w: %v", ErrSignatureRejected, err))
		}
		if err := r.repo.ApplyScanEvidence(ctx, kind, namespace, name, version, res, now, raw, actor); err != nil {
			return fail(err)
		}
		att.Type, att.SignerKeyID, out.Type, out.SignerKeyID = "scan", res.KeyID, "scan", res.KeyID
	case trust.PayloadTypeVerifiedEvaluationV1:
		// skeval's Verified Evaluation is stored and served next to the scan evidence (skpm forwards it to skgate, which decides whether it
		// counts). It never changes signature_status, scan_status or eligibility.
		tree, err := r.storedTree(v)
		if err != nil {
			return fail(fmt.Errorf("%w: %v", ErrSignatureRejected, err))
		}
		res, err := trust.VerifyVerifiedEvaluation(env, keys, trust.EvaluationSubject{DigestHex: v.DigestSHA256, Tree: tree}, now)
		if err != nil {
			return fail(fmt.Errorf("%w: %v", ErrSignatureRejected, err))
		}
		if err := r.repo.ApplyEvaluationEvidence(ctx, kind, namespace, name, version, v.DigestSHA256, res.KeyID, raw, now, actor); err != nil {
			return fail(err)
		}
		att.Type, att.SignerKeyID, out.Type, out.SignerKeyID = metadata.EvidenceTypeEvaluation, res.KeyID, metadata.EvidenceTypeEvaluation, res.KeyID
	default:
		return fail(fmt.Errorf("unsupported payload type %q", env.PayloadType))
	}
	if err := r.repo.CreateAttestation(ctx, att); err != nil {
		return nil, err
	}
	updated, err := r.repo.GetArtifactVersion(ctx, kind, namespace, name, version)
	if err != nil || updated == nil {
		return nil, fmt.Errorf("version vanished after verification")
	}
	out.SignatureStatus, out.ScanStatus = updated.SignatureStatus, updated.ScanStatus
	_ = r.repo.LogAudit(ctx, &metadata.AuditLog{Action: "attestation.verified", Namespace: namespace, Name: name, Version: version, Actor: actor, Success: true,
		Message: fmt.Sprintf("%s signer=%s signature=%s scan=%s evidence=%s", out.Type, out.SignerKeyID, out.SignatureStatus, out.ScanStatus, out.EvidenceDigest)})
	r.deliverWebhookEvent(ctx, namespace, "attestation.added", map[string]interface{}{
		"type": out.Type, "kind": kind, "namespace": namespace, "name": name, "version": version, "actor": actor, "signer_key_id": out.SignerKeyID,
		"evidence_digest": out.EvidenceDigest})
	if out.ScanStatus == trust.ScanFailed {
		r.relayAfter(ctx, actor)
	}
	return out, nil
}

// ---- trusted key administration (callers must have enforced admin) ----

func (r *Registry) ListTrustedKeys(ctx context.Context, namespace string) ([]metadata.TrustedKey, error) {
	if err := validation.ValidateNamespace(namespace); err != nil {
		return nil, err
	}
	return r.repo.ListTrustedKeys(ctx, namespace)
}

func (r *Registry) newTrustedKey(namespace, publicKey, usage, description string, notAfter *time.Time, actor string) (*metadata.TrustedKey, error) {
	if err := validation.ValidateNamespace(namespace); err != nil {
		return nil, err
	}
	if usage != trust.UsageProvenance && usage != trust.UsageEvidence && usage != trust.UsageEvaluation {
		return nil, fmt.Errorf("usage must be %q, %q or %q", trust.UsageProvenance, trust.UsageEvidence, trust.UsageEvaluation)
	}
	pub, err := trust.ParsePublicKey(publicKey)
	if err != nil {
		return nil, err
	}
	if notAfter != nil && !notAfter.After(r.now()) {
		return nil, errors.New("not_after must be in the future")
	}
	if len(description) > 500 {
		return nil, errors.New("description must be <= 500 characters")
	}
	return &metadata.TrustedKey{Namespace: namespace, KeyID: trust.KeyID(pub), PublicKey: publicKey, Usage: usage,
		Description: description, NotAfter: notAfter, CreatedBy: actor}, nil
}

func (r *Registry) RegisterTrustedKey(ctx context.Context, namespace, publicKey, usage, description string, notAfter *time.Time, actor string) (*metadata.TrustedKey, error) {
	k, err := r.newTrustedKey(namespace, publicKey, usage, description, notAfter, actor)
	if err != nil {
		return nil, err
	}
	if err := r.repo.CreateTrustedKey(ctx, k); err != nil {
		return nil, err
	}
	_ = r.repo.LogAudit(ctx, &metadata.AuditLog{Action: "key.register", Namespace: namespace, Name: k.KeyID, Actor: actor, Success: true, Message: usage})
	return k, nil
}

// MaxKeyOverlap bounds the rotation overlap window.
const MaxKeyOverlap = 30 * 24 * time.Hour

func (r *Registry) RotateTrustedKey(ctx context.Context, namespace, oldKeyID, newPublicKey string, notAfter *time.Time, description, actor string, overlap time.Duration) (*metadata.TrustedKey, error) {
	if overlap < 0 || overlap > MaxKeyOverlap {
		return nil, fmt.Errorf("overlap must be between 0 and %s", MaxKeyOverlap)
	}
	old, err := r.repo.GetTrustedKey(ctx, namespace, oldKeyID)
	if err != nil {
		return nil, err
	}
	if old == nil {
		return nil, fmt.Errorf("trusted key not found")
	}
	k, err := r.newTrustedKey(namespace, newPublicKey, old.Usage, description, notAfter, actor)
	if err != nil {
		return nil, err
	}
	if k.KeyID == oldKeyID {
		return nil, errors.New("replacement key must differ from the key it replaces")
	}
	var overlapUntil *time.Time
	if overlap > 0 {
		t := r.now().UTC().Add(overlap)
		overlapUntil = &t
	}
	if err := r.repo.RotateTrustedKey(ctx, namespace, oldKeyID, k, actor, overlapUntil); err != nil {
		return nil, err
	}
	_ = r.repo.LogAudit(ctx, &metadata.AuditLog{Action: "key.rotate", Namespace: namespace, Name: oldKeyID, Actor: actor, Success: true, Message: "replaced by " + k.KeyID})
	return k, nil
}

func (r *Registry) RevokeTrustedKey(ctx context.Context, namespace, keyID, reason, actor string) (*metadata.RevocationImpact, error) {
	if strings.TrimSpace(reason) == "" {
		return nil, errors.New("reason is required")
	}
	impact, err := r.repo.TransitionTrustedKey(ctx, namespace, keyID, trust.KeyStatusRevoked, reason, actor, "")
	if err != nil {
		return nil, err
	}
	_ = r.repo.LogAudit(ctx, &metadata.AuditLog{Action: "key.revoke", Namespace: namespace, Name: keyID, Actor: actor, Success: true,
		Message: fmt.Sprintf("%s (signatures rejected=%d, scans rejected=%d)", reason, impact.SignaturesRejected, impact.ScansRejected)})
	r.relayAfter(ctx, actor)
	return impact, nil
}

// requireWithdrawnFree reports ErrWithdrawn for versions that must not be served.
func withdrawnReason(signature, scan string, yanked bool) string {
	switch {
	case yanked:
		return "version is yanked"
	case signature == trust.SigRejected:
		return "version signature was rejected (signer revoked)"
	case scan == trust.ScanFailed:
		return "version failed its security scan"
	case scan == trust.ScanRejected:
		return "version scan evidence was rejected (signer revoked)"
	}
	return ""
}
