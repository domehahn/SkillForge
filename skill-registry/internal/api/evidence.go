package api

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/domehahn/sklib/registryapi"
	"github.com/go-chi/chi/v5"
	"github.com/skillforge/skill-registry/internal/auth"
	"github.com/skillforge/skill-registry/internal/registry"
)

// EvidenceMediaType is the media type of a DSSE envelope served by the evidence endpoint.
const EvidenceMediaType = "application/vnd.dsse.envelope.v1+json"

// requireConsumer authorises evidence retrieval: an authenticated identity (a token; the
// unauthenticated development mode never qualifies) that is an administrator or holds a role in the
// namespace that satisfies "consumer" (the dedicated consumer role, or reader and above, or promoter).
// An unclaimed namespace has no consumers: nothing is served from it.
func (h *Handler) requireConsumer(w http.ResponseWriter, r *http.Request, namespace string) bool {
	user := auth.UserFromContext(r.Context())
	if user == nil {
		WriteError(w, http.StatusUnauthorized, "UNAUTHORIZED", "An authenticated token is required to retrieve evidence")
		return false
	}
	if auth.IsAdmin(r.Context()) {
		return true
	}
	allowed, err := h.registry.AuthorizeNamespace(r.Context(), namespace, auth.ActorFromContext(r.Context()), "consumer")
	if err != nil {
		WriteError(w, http.StatusInternalServerError, "ACL_FAILED", "Failed to evaluate namespace permissions")
		return false
	}
	if !allowed {
		WriteError(w, http.StatusForbidden, "FORBIDDEN", "The consumer role in this namespace is required")
		return false
	}
	return true
}

// kindParam is "skill" on the /skills/... aliases and the URL kind on /artifacts/....
func kindParam(r *http.Request) string {
	if k := chi.URLParam(r, "kind"); k != "" {
		return k
	}
	return "skill"
}

// GetEvidence serves exactly the stored signed envelope bytes for an evidence digest.
func (h *Handler) GetEvidence(w http.ResponseWriter, r *http.Request) {
	namespace := chi.URLParam(r, "namespace")
	if !h.requireConsumer(w, r, namespace) {
		return
	}
	forensic, ok := h.forensicAllowed(w, r)
	if !ok {
		return
	}
	digest := chi.URLParam(r, "digest")
	ref, raw, err := h.registry.GetEvidence(r.Context(), kindParam(r), namespace, chi.URLParam(r, "name"), chi.URLParam(r, "version"), digest, forensic, auth.ActorFromContext(r.Context()))
	if err != nil {
		writeTrustError(w, err, "EVIDENCE_FAILED")
		return
	}
	w.Header().Set("Content-Type", EvidenceMediaType)
	w.Header().Set("X-Evidence-Digest", ref.Digest)
	w.Header().Set("X-Evidence-Type", ref.Type)
	w.Header().Set("X-Evidence-Signer-Key", ref.SignerKeyID)
	w.Header().Set("X-Evidence-State", ref.Status)
	w.Header().Set("ETag", `"`+ref.Digest+`"`)
	w.Header().Set("Cache-Control", "private, no-store") // availability can change (revocation); the bytes never do
	w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

// ListEvidence lists the evidence references of a version.
func (h *Handler) ListEvidence(w http.ResponseWriter, r *http.Request) {
	namespace := chi.URLParam(r, "namespace")
	if !h.requireConsumer(w, r, namespace) {
		return
	}
	forensic, ok := h.forensicAllowed(w, r)
	if !ok {
		return
	}
	out, err := h.registry.ListEvidence(r.Context(), kindParam(r), namespace, chi.URLParam(r, "name"), chi.URLParam(r, "version"), forensic, auth.ActorFromContext(r.Context()))
	if err != nil {
		writeTrustError(w, err, "EVIDENCE_FAILED")
		return
	}
	WriteJSON(w, http.StatusOK, out)
}

// resolvedBody is the answer of the policy resolution endpoints.
type resolvedBody struct {
	registryapi.ResolveResponse
	Kind            string `json:"kind"`
	SignatureStatus string `json:"signature_status"`
	ScanStatus      string `json:"scan_status"`
	EvidenceDigest  string `json:"evidence_digest"`
	EvidenceURL     string `json:"evidence_url"`
	SignerKeyID     string `json:"signer_key_id,omitempty"`
	Policy          string `json:"policy"`
}

// ResolvePolicy is the only resolution policy: consider only versions with signature_status verified and an accepted
// evidence reference; "latest" is a hint, not a pointer.
const ResolvePolicy = "verified-evidence"

func (h *Handler) resolveByPolicy(w http.ResponseWriter, r *http.Request, kind string) {
	namespace, name := chi.URLParam(r, "namespace"), chi.URLParam(r, "name")
	if p := r.URL.Query().Get("policy"); p != "" && p != ResolvePolicy {
		WriteError(w, http.StatusBadRequest, "UNKNOWN_POLICY", "the only resolution policy is "+ResolvePolicy)
		return
	}
	ref := r.URL.Query().Get("constraint")
	if ref == "" {
		ref = r.URL.Query().Get("ref")
	}
	res, err := h.registry.ResolveEligible(r.Context(), kind, namespace, name, ref)
	if err != nil {
		if errors.Is(err, registry.ErrNotEligible) || errors.Is(err, registry.ErrNoEligibleVersion) {
			writeTrustError(w, err, "RESOLVE_FAILED")
			return
		}
		WriteError(w, http.StatusNotFound, "NO_MATCHING_VERSION", err.Error())
		return
	}
	v := res.Version
	scheme := "http"
	if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
		scheme = "https"
	}
	prefix := scheme + "://" + r.Host + "/api/v1/"
	base, evidenceBase := "skills/"+namespace+"/"+name+"/versions/"+v.Version, ""
	if kind != "skill" {
		base = "artifacts/" + kind + "/" + namespace + "/" + name + "/versions/" + v.Version
	}
	evidenceBase = base + "/evidence/" + res.Evidence.Digest
	WriteJSON(w, http.StatusOK, resolvedBody{
		ResolveResponse: registryapi.ResolveResponse{Namespace: namespace, Name: name, Version: v.Version,
			DownloadURL: prefix + base + "/download", SHA256: v.DigestSHA256, PackageType: v.PackageType},
		Kind: kind, SignatureStatus: v.SignatureStatus, ScanStatus: v.ScanStatus,
		EvidenceDigest: res.Evidence.Digest, EvidenceURL: prefix + evidenceBase, SignerKeyID: res.Evidence.SignerKeyID,
		Policy: ResolvePolicy,
	})
}

// ResolveSkill resolves a skill reference by policy (see ResolvePolicy).
func (h *Handler) ResolveSkill(w http.ResponseWriter, r *http.Request) {
	h.resolveByPolicy(w, r, "skill")
}

// ResolveArtifact resolves an artifact reference by policy (see ResolvePolicy).
func (h *Handler) ResolveArtifact(w http.ResponseWriter, r *http.Request) {
	h.resolveByPolicy(w, r, chi.URLParam(r, "kind"))
}
