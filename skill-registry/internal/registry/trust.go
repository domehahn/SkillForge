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
	// ErrWithdrawn is returned for yanked or rejected versions.
	ErrWithdrawn = errors.New("VERSION_WITHDRAWN")
	// ErrIntegrity is returned when stored bytes no longer match the recorded digest.
	ErrIntegrity = errors.New("INTEGRITY_FAILURE")
	// ErrSelfPromotion is returned when the identity that published a version tries to promote it.
	ErrSelfPromotion = errors.New("SELF_PROMOTION_FORBIDDEN")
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
		keys = append(keys, trust.Key{KeyID: k.KeyID, PublicKey: pub, Usage: k.Usage, Status: k.Status, NotAfter: k.NotAfter})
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

func versionTrustFrom(res *trust.ProvenanceResult, at time.Time) *metadata.VersionTrust {
	if res == nil {
		return nil
	}
	t := at.UTC()
	return &metadata.VersionTrust{SignerKeyID: res.KeyID, SignatureVerifiedAt: &t,
		SourceRepository: res.SourceRepository, SourceCommit: res.SourceCommit, Builder: res.Builder}
}

// SubmitOutcome describes what verification of a submitted envelope changed.
type SubmitOutcome struct {
	Type            string `json:"type"`
	SignerKeyID     string `json:"signer_key_id"`
	SignatureStatus string `json:"signature_status"`
	ScanStatus      string `json:"scan_status"`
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
	keys, err := r.loadKeys(ctx, namespace)
	if err != nil {
		return nil, err
	}
	now := r.now()
	out := &SubmitOutcome{}
	att := &metadata.Attestation{ArtifactVersionID: v.ID, Digest: v.DigestSHA256, CreatedBy: actor, Verified: true,
		Predicate: map[string]interface{}{"payloadType": env.PayloadType, "payload": env.Payload, "signatures": env.Signatures}}
	switch env.PayloadType {
	case trust.PayloadTypeInToto:
		res, err := trust.VerifyProvenance(env, keys, v.DigestSHA256, now)
		if err != nil {
			return fail(fmt.Errorf("%w: %v", ErrSignatureRejected, err))
		}
		if err := r.repo.ApplyProvenance(ctx, kind, namespace, name, version, res, now); err != nil {
			return fail(err)
		}
		att.Type, att.SignerKeyID, out.Type, out.SignerKeyID = "provenance", res.KeyID, "provenance", res.KeyID
	case trust.PayloadTypeEvidenceV1:
		res, err := trust.VerifyEvidence(env, keys, trust.EvidenceSubject{DigestHex: v.DigestSHA256, Name: name, Version: version}, now)
		if err != nil {
			return fail(fmt.Errorf("%w: %v", ErrSignatureRejected, err))
		}
		if err := r.repo.ApplyScanEvidence(ctx, kind, namespace, name, version, res, now); err != nil {
			return fail(err)
		}
		att.Type, att.SignerKeyID, out.Type, out.SignerKeyID = "scan", res.KeyID, "scan", res.KeyID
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
		Message: fmt.Sprintf("%s signer=%s signature=%s scan=%s", out.Type, out.SignerKeyID, out.SignatureStatus, out.ScanStatus)})
	r.deliverWebhookEvent(ctx, namespace, "attestation.added", map[string]interface{}{
		"type": out.Type, "kind": kind, "namespace": namespace, "name": name, "version": version, "actor": actor, "signer_key_id": out.SignerKeyID})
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
	if usage != trust.UsageProvenance && usage != trust.UsageEvidence {
		return nil, fmt.Errorf("usage must be %q or %q", trust.UsageProvenance, trust.UsageEvidence)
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

func (r *Registry) RotateTrustedKey(ctx context.Context, namespace, oldKeyID, newPublicKey string, notAfter *time.Time, description, actor string) (*metadata.TrustedKey, error) {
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
	if err := r.repo.RotateTrustedKey(ctx, namespace, oldKeyID, k, actor); err != nil {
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
