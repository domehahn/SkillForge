package registry

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/domehahn/sklib/spec"
	"github.com/skillforge/skill-registry/internal/metadata"
	"github.com/skillforge/skill-registry/internal/trust"
)

var evidenceDigestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// ValidEvidenceDigest reports whether s is a canonical evidence reference digest.
func ValidEvidenceDigest(s string) bool { return evidenceDigestPattern.MatchString(s) }

// isYanked reports whether a skill version was yanked. Other kinds have no yank state.
func (r *Registry) isYanked(ctx context.Context, v *metadata.ArtifactVersion) bool {
	if v.Kind != metadata.ArtifactKindSkill {
		return false
	}
	sv, err := r.repo.GetVersion(ctx, v.Namespace, v.Name, v.Version)
	if err != nil {
		return true // cannot tell: fail closed
	}
	return sv != nil && sv.Yanked
}

// Eligibility is the outcome of the consumption policy for one version.
type Eligibility struct {
	Version  *metadata.ArtifactVersion
	Evidence *metadata.EvidenceRef // the accepted scan evidence reference; nil when ineligible
	Reason   string                // why the version is ineligible; empty when eligible
}

// Eligible reports whether the version may be handed to a consumer by policy:
// signature_status verified AND scan passed on unexpired evidence AND an accepted
// (not superseded, not revoked) scan evidence reference bound to exactly this
// package digest AND not yanked. It re-derives everything from stored state on each call,
// so revocation takes effect immediately and a hand-edited tag cannot widen it.
func (r *Registry) eligibility(ctx context.Context, v *metadata.ArtifactVersion) (*Eligibility, error) {
	e := &Eligibility{Version: v}
	switch {
	case r.isYanked(ctx, v):
		e.Reason = "version is yanked"
	case v.SignatureStatus != trust.SigVerified:
		e.Reason = fmt.Sprintf("signature_status is %q, not verified", v.SignatureStatus)
	case v.ScanStatus != trust.ScanPassed:
		e.Reason = fmt.Sprintf("scan_status is %q, not passed", v.ScanStatus)
	case v.Trust == nil || v.Trust.ScanEvidenceRef == "":
		e.Reason = "no accepted evidence reference"
	case v.Trust.ScanExpiresAt == nil || !r.now().Before(*v.Trust.ScanExpiresAt):
		e.Reason = "scan evidence has expired"
	}
	if e.Reason != "" {
		return e, nil
	}
	ref, err := r.repo.GetEvidenceRef(ctx, v.Kind, v.Namespace, v.Name, v.Version, v.Trust.ScanEvidenceRef)
	if err != nil {
		return nil, err
	}
	switch {
	case ref == nil:
		e.Reason = "evidence reference does not exist"
	case ref.Status != metadata.EvidenceAccepted:
		e.Reason = "evidence reference is " + ref.Status
	case ref.Type != metadata.EvidenceTypeScan:
		e.Reason = "evidence reference has the wrong type"
	case ref.SubjectDigest != v.DigestSHA256:
		e.Reason = "evidence reference is not bound to this package digest"
	case metadata.EvidenceDigest(ref.Envelope) != ref.Digest:
		e.Reason = "stored evidence failed its integrity check"
	}
	if e.Reason == "" {
		e.Evidence = ref
	}
	return e, nil
}

// isCurrentRef reports whether ref is the reference of its type the version currently points at: the scan and provenance references recorded
// in the version's trust state, and the single accepted evaluation reference (a newer one supersedes it).
func isCurrentRef(v *metadata.ArtifactVersion, ref *metadata.EvidenceRef) bool {
	switch ref.Type {
	case metadata.EvidenceTypeScan:
		return v.Trust != nil && ref.Digest == v.Trust.ScanEvidenceRef
	case metadata.EvidenceTypeProvenance:
		return v.Trust != nil && ref.Digest == v.Trust.ProvenanceRef
	case metadata.EvidenceTypeEvaluation:
		return ref.Status == metadata.EvidenceAccepted
	}
	return false
}

// requireEligible returns the accepted evidence reference or ErrNotEligible.
func (r *Registry) requireEligible(ctx context.Context, v *metadata.ArtifactVersion) (*metadata.EvidenceRef, error) {
	e, err := r.eligibility(ctx, v)
	if err != nil {
		return nil, err
	}
	if e.Reason != "" {
		return nil, fmt.Errorf("%w: %s@%s: %s", ErrNotEligible, v.Name, v.Version, e.Reason)
	}
	return e.Evidence, nil
}

// ResolvedVersion is a version chosen by policy together with the evidence it was chosen on.
type ResolvedVersion struct {
	Version  *metadata.ArtifactVersion
	Evidence *metadata.EvidenceRef
}

// ResolveEligible resolves a reference the way consumers must:
//
//   - "", "*" and "latest" are hints, not pointers: the highest version that is eligible by policy wins;
//   - a semver range (^x.y.z, ~x.y.z) selects the highest eligible version inside the range;
//   - an exact version must itself be eligible, otherwise the answer is ErrNotEligible (never a different version);
//   - any other name is a floating tag: its target must be eligible, otherwise ErrNotEligible.
//
// Versions that are unsigned, unscanned, rejected, yanked or lack an accepted evidence reference are never returned.
func (r *Registry) ResolveEligible(ctx context.Context, kind, namespace, name, ref string) (*ResolvedVersion, error) {
	kind = strings.ToLower(kind)
	artifact, err := r.repo.GetArtifact(ctx, kind, namespace, name)
	if err != nil {
		return nil, err
	}
	if artifact == nil {
		return nil, fmt.Errorf("artifact not found")
	}
	pick := func(v *metadata.ArtifactVersion) (*ResolvedVersion, error) {
		evidence, err := r.requireEligible(ctx, v)
		if err != nil {
			return nil, err
		}
		return &ResolvedVersion{Version: v, Evidence: evidence}, nil
	}
	if ref != "" && ref != "*" && ref != "latest" && !strings.HasPrefix(ref, "^") && !strings.HasPrefix(ref, "~") {
		if v, err := r.repo.GetArtifactVersion(ctx, kind, namespace, name, ref); err != nil {
			return nil, err
		} else if v != nil {
			return pick(v)
		}
		tags, err := r.repo.ListArtifactDistTags(ctx, artifact.ID)
		if err != nil {
			return nil, err
		}
		target, ok := tags[ref]
		if !ok {
			return nil, fmt.Errorf("artifact version or tag not found")
		}
		v, err := r.repo.GetArtifactVersion(ctx, kind, namespace, name, target)
		if err != nil {
			return nil, err
		}
		if v == nil {
			return nil, fmt.Errorf("%w: tag %q points to a missing version", ErrNotEligible, ref)
		}
		return pick(v)
	}
	numbers, err := r.repo.ListArtifactVersions(ctx, artifact.ID)
	if err != nil {
		return nil, err
	}
	sort.SliceStable(numbers, func(i, j int) bool {
		cmp, _ := spec.CompareVersionsSafe(numbers[i].Version, numbers[j].Version)
		return cmp > 0
	})
	var deprecated *ResolvedVersion
	for i := range numbers {
		if !semverMatches(numbers[i].Version, ref) {
			continue
		}
		e, err := r.eligibility(ctx, &numbers[i])
		if err != nil {
			return nil, err
		}
		if e.Reason != "" {
			continue
		}
		if kind == metadata.ArtifactKindSkill {
			if sv, err := r.repo.GetVersion(ctx, namespace, name, numbers[i].Version); err == nil && sv != nil && sv.Deprecated {
				if deprecated == nil {
					deprecated = &ResolvedVersion{Version: &numbers[i], Evidence: e.Evidence}
				}
				continue // deprecated versions are only a fallback
			}
		}
		return &ResolvedVersion{Version: &numbers[i], Evidence: e.Evidence}, nil
	}
	if deprecated != nil {
		return deprecated, nil
	}
	return nil, fmt.Errorf("%w: no version of %s/%s matches %q with a verified signature and an accepted evidence reference", ErrNoEligibleVersion, namespace, name, ref)
}

// EvidenceListing is what a consumer sees of a version's evidence.
type EvidenceListing struct {
	Current    map[string]metadata.EvidenceRef `json:"current"`
	References []metadata.EvidenceRef          `json:"references,omitempty"`
}

func (r *Registry) loadVersionForEvidence(ctx context.Context, kind, namespace, name, version string) (*metadata.ArtifactVersion, error) {
	kind = strings.ToLower(kind)
	v, err := r.repo.GetArtifactVersion(ctx, kind, namespace, name, version)
	if err != nil {
		return nil, err
	}
	if v == nil {
		return nil, fmt.Errorf("%w: version not found", ErrEvidenceNotFound)
	}
	return v, nil
}

// ListEvidence lists the current accepted references of a version. Forensic callers (administrators,
// audited) additionally see every reference including superseded and revoked ones.
func (r *Registry) ListEvidence(ctx context.Context, kind, namespace, name, version string, forensic bool, actor string) (*EvidenceListing, error) {
	v, err := r.loadVersionForEvidence(ctx, kind, namespace, name, version)
	if err != nil {
		return nil, err
	}
	if !forensic {
		if reason := withdrawnReason(v.SignatureStatus, v.ScanStatus, r.isYanked(ctx, v)); reason != "" {
			return nil, fmt.Errorf("%w: %s", ErrWithdrawn, reason)
		}
	}
	all, err := r.repo.ListEvidenceRefs(ctx, v.Kind, namespace, name, version)
	if err != nil {
		return nil, err
	}
	out := &EvidenceListing{Current: map[string]metadata.EvidenceRef{}}
	for _, ref := range all {
		current := isCurrentRef(v, &ref)
		if current && ref.Status == metadata.EvidenceAccepted && ref.SubjectDigest == v.DigestSHA256 {
			out.Current[ref.Type] = ref
		}
		if forensic {
			out.References = append(out.References, ref)
		}
	}
	if forensic {
		_ = r.repo.LogAudit(ctx, &metadata.AuditLog{Action: "evidence.forensic_list", Namespace: namespace, Name: name, Version: version, Actor: actor, Success: true, Message: v.Kind})
	}
	return out, nil
}

// GetEvidence returns exactly the stored signed envelope bytes for a digest. The digest is
// recomputed from the stored bytes on every read. Consumers get the bytes only while the version is
// not yanked or rejected, the signing key is not revoked, the reference is the one the version
// currently points at, and it is bound to the package digest; forensic reads (administrators,
// audited) skip the withdrawal and state checks but never the integrity check.
func (r *Registry) GetEvidence(ctx context.Context, kind, namespace, name, version, digest string, forensic bool, actor string) (*metadata.EvidenceRef, []byte, error) {
	if !ValidEvidenceDigest(digest) {
		return nil, nil, fmt.Errorf("%w: digest must be sha256:<64 lowercase hex>", ErrEvidenceNotFound)
	}
	v, err := r.loadVersionForEvidence(ctx, kind, namespace, name, version)
	if err != nil {
		return nil, nil, err
	}
	ref, err := r.repo.GetEvidenceRef(ctx, v.Kind, namespace, name, version, digest)
	if err != nil {
		return nil, nil, err
	}
	if ref == nil {
		return nil, nil, fmt.Errorf("%w: no evidence with this digest for this version", ErrEvidenceNotFound)
	}
	if metadata.EvidenceDigest(ref.Envelope) != ref.Digest {
		_ = r.repo.LogAudit(ctx, &metadata.AuditLog{Action: "evidence.integrity_failure", Namespace: namespace, Name: name, Version: version, Success: false, Message: digest})
		return nil, nil, fmt.Errorf("%w: stored evidence does not match its digest", ErrIntegrity)
	}
	if !forensic {
		if reason := withdrawnReason(v.SignatureStatus, v.ScanStatus, r.isYanked(ctx, v)); reason != "" {
			return nil, nil, fmt.Errorf("%w: %s", ErrWithdrawn, reason)
		}
		if ref.Status != metadata.EvidenceAccepted {
			return nil, nil, fmt.Errorf("%w: evidence is %s (%s)", ErrEvidenceGone, ref.Status, ref.StatusReason)
		}
		current := isCurrentRef(v, ref)
		if !current {
			return nil, nil, fmt.Errorf("%w: evidence is not the reference this version currently points at", ErrEvidenceGone)
		}
		if ref.SubjectDigest != v.DigestSHA256 {
			return nil, nil, fmt.Errorf("%w: evidence is not bound to this package digest", ErrEvidenceGone)
		}
	} else {
		_ = r.repo.LogAudit(ctx, &metadata.AuditLog{Action: "evidence.forensic_read", Namespace: namespace, Name: name, Version: version, Actor: actor, Success: true, Message: digest + " " + ref.Status})
	}
	return ref, ref.Envelope, nil
}
