package api

import (
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/skillforge/skill-registry/internal/auth"
	"github.com/skillforge/skill-registry/internal/metadata"
	"github.com/skillforge/skill-registry/internal/registry"
	"github.com/skillforge/skill-registry/internal/trust"
)

// ProvenanceHeader carries a base64 encoded DSSE provenance envelope on publish.
const ProvenanceHeader = "X-SkillForge-Provenance"

// requireAdmin demands an authenticated administrator. It fails closed when
// authentication is disabled: there is no identity to hold accountable.
func (h *Handler) requireAdmin(w http.ResponseWriter, r *http.Request) bool {
	if auth.IsAdmin(r.Context()) {
		return true
	}
	WriteError(w, http.StatusForbidden, "FORBIDDEN", "Administrator role and an admin-scoped credential required")
	return false
}

func isAdmin(r *http.Request) bool {
	return auth.IsAdmin(r.Context())
}

// requirePromoter demands the promoter role (or an administrator). Publishing
// roles never imply it. It fails closed without an authenticated identity.
func (h *Handler) requirePromoter(w http.ResponseWriter, r *http.Request, namespace string) bool {
	if isAdmin(r) {
		return true
	}
	if auth.UserFromContext(r.Context()) == nil {
		h.registry.AuditPromotionRoleDenied(r.Context(), r.Method, namespace, r.URL.Path, auth.ActorFromContext(r.Context()))
		WriteError(w, http.StatusForbidden, "FORBIDDEN", "Authenticated promoter role required")
		return false
	}
	allowed, err := h.registry.AuthorizeNamespace(r.Context(), namespace, auth.ActorFromContext(r.Context()), "promoter")
	if err != nil {
		WriteError(w, http.StatusInternalServerError, "ACL_FAILED", "Failed to evaluate namespace permissions")
		return false
	}
	if !allowed {
		h.registry.AuditPromotionRoleDenied(r.Context(), r.Method, namespace, r.URL.Path, auth.ActorFromContext(r.Context()))
		WriteError(w, http.StatusForbidden, "FORBIDDEN", "Promoter role required")
		return false
	}
	return true
}

// provenanceFromHeader decodes the optional provenance header. ok=false means a response was written.
func (h *Handler) provenanceFromHeader(w http.ResponseWriter, r *http.Request) (*trust.Envelope, bool) {
	raw := r.Header.Get(ProvenanceHeader)
	if raw == "" {
		return nil, true
	}
	decoded, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		WriteError(w, http.StatusBadRequest, "INVALID_PROVENANCE", "provenance header must be base64 encoded DSSE JSON")
		return nil, false
	}
	env, err := registry.ParseEnvelope(decoded)
	if err != nil {
		WriteError(w, http.StatusBadRequest, "INVALID_PROVENANCE", err.Error())
		return nil, false
	}
	return env, true
}

// writeTrustError maps registry sentinel errors to HTTP statuses.
func writeTrustError(w http.ResponseWriter, err error, fallbackCode string) {
	switch {
	case errors.Is(err, registry.ErrSignatureRejected):
		WriteError(w, http.StatusUnprocessableEntity, "SIGNATURE_REJECTED", err.Error())
	case errors.Is(err, registry.ErrWithdrawn):
		WriteError(w, http.StatusGone, "VERSION_WITHDRAWN", err.Error())
	case errors.Is(err, registry.ErrEvidenceGone):
		WriteError(w, http.StatusGone, "EVIDENCE_GONE", err.Error())
	case errors.Is(err, registry.ErrEvidenceNotFound):
		WriteError(w, http.StatusNotFound, "EVIDENCE_NOT_FOUND", err.Error())
	case errors.Is(err, registry.ErrNotEligible):
		WriteError(w, http.StatusConflict, "VERSION_NOT_ELIGIBLE", err.Error())
	case errors.Is(err, registry.ErrNoEligibleVersion):
		WriteError(w, http.StatusNotFound, "NO_ELIGIBLE_VERSION", err.Error())
	case errors.Is(err, registry.ErrEvidenceReplay):
		WriteError(w, http.StatusConflict, "EVIDENCE_REPLAY", err.Error())
	case errors.Is(err, registry.ErrSelfPromotion):
		WriteError(w, http.StatusForbidden, "SELF_PROMOTION_FORBIDDEN", err.Error())
	case errors.Is(err, registry.ErrIntegrity):
		WriteError(w, http.StatusInternalServerError, "INTEGRITY_FAILURE", "Stored artifact failed integrity verification")
	case errors.Is(err, metadata.ErrKeyExists), errors.Is(err, metadata.ErrStatusConflict):
		WriteError(w, http.StatusConflict, "CONFLICT", err.Error())
	default:
		WriteError(w, http.StatusBadRequest, fallbackCode, err.Error())
	}
}

// forensicAllowed reports whether the caller asked for, and is entitled to, a forensic read.
func (h *Handler) forensicAllowed(w http.ResponseWriter, r *http.Request) (forensic, ok bool) {
	if r.URL.Query().Get("forensic") != "true" {
		return false, true
	}
	if !h.requireAdmin(w, r) {
		return false, false
	}
	return true, true
}

// SubmitAttestationEnvelope verifies a signed DSSE envelope and derives statuses from it.
func (h *Handler) submitEnvelope(w http.ResponseWriter, r *http.Request) {
	if !h.requireNamespaceRole(w, r, chi.URLParam(r, "namespace"), "publisher") {
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 2*trust.MaxEnvelopeBytes+1))
	if err != nil {
		WriteError(w, http.StatusBadRequest, "READ_ERROR", "Failed to read request body")
		return
	}
	env, err := registry.ParseEnvelope(body)
	if err != nil {
		WriteError(w, http.StatusBadRequest, "INVALID_ENVELOPE", err.Error())
		return
	}
	actor := auth.ActorFromContext(r.Context())
	out, err := h.registry.SubmitSignedEvidence(r.Context(), chi.URLParam(r, "kind"), chi.URLParam(r, "namespace"), chi.URLParam(r, "name"), chi.URLParam(r, "version"), env, actor)
	if err != nil {
		writeTrustError(w, err, "ATTESTATION_FAILED")
		return
	}
	h.logAudit(r, actor, "attestation.verified", chi.URLParam(r, "namespace")+"/"+chi.URLParam(r, "name")+"@"+chi.URLParam(r, "version"))
	WriteJSON(w, http.StatusOK, out)
}

// ---- trusted keys ----

func (h *Handler) ListTrustedKeys(w http.ResponseWriter, r *http.Request) {
	namespace := chi.URLParam(r, "namespace")
	if !h.requireNamespaceRole(w, r, namespace, "reader") {
		return
	}
	keys, err := h.registry.ListTrustedKeys(r.Context(), namespace)
	if err != nil {
		WriteError(w, http.StatusBadRequest, "LIST_FAILED", err.Error())
		return
	}
	WriteJSON(w, http.StatusOK, map[string]interface{}{"keys": keys})
}

type keyRequest struct {
	KeyID        string     `json:"key_id"`
	PublicKey    string     `json:"public_key"`
	NewPublicKey string     `json:"new_public_key"`
	Usage        string     `json:"usage"`
	Description  string     `json:"description"`
	NotAfter     *time.Time `json:"not_after"`
	Reason       string     `json:"reason"`
	// OverlapHours keeps the retired key usable for new submissions for this long (0..720).
	OverlapHours int `json:"overlap_hours"`
}

func (h *Handler) parseKeyRequest(w http.ResponseWriter, r *http.Request) (*keyRequest, bool) {
	var req keyRequest
	if err := ParseJSON(r, &req); err != nil {
		WriteError(w, http.StatusBadRequest, "INVALID_REQUEST", err.Error())
		return nil, false
	}
	return &req, true
}

func (h *Handler) RegisterTrustedKey(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdmin(w, r) {
		return
	}
	req, ok := h.parseKeyRequest(w, r)
	if !ok {
		return
	}
	namespace := chi.URLParam(r, "namespace")
	actor := auth.ActorFromContext(r.Context())
	if req.KeyID != "" {
		// The id is always derived server-side; a mismatching claim is refused.
		pub, perr := trust.ParsePublicKey(req.PublicKey)
		if perr != nil || trust.KeyID(pub) != req.KeyID {
			WriteError(w, http.StatusBadRequest, "KEY_ID_MISMATCH", "key_id does not match sha256 of the public key")
			return
		}
	}
	key, err := h.registry.RegisterTrustedKey(r.Context(), namespace, req.PublicKey, req.Usage, req.Description, req.NotAfter, actor)
	if err != nil {
		writeTrustError(w, err, "KEY_REGISTRATION_FAILED")
		return
	}
	h.logAudit(r, actor, "key.register", namespace+"/"+key.KeyID)
	WriteJSON(w, http.StatusCreated, key)
}

func (h *Handler) RotateTrustedKey(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdmin(w, r) {
		return
	}
	req, ok := h.parseKeyRequest(w, r)
	if !ok {
		return
	}
	namespace := chi.URLParam(r, "namespace")
	actor := auth.ActorFromContext(r.Context())
	key, err := h.registry.RotateTrustedKey(r.Context(), namespace, req.KeyID, req.NewPublicKey, req.NotAfter, req.Description, actor, time.Duration(req.OverlapHours)*time.Hour)
	if err != nil {
		writeTrustError(w, err, "KEY_ROTATION_FAILED")
		return
	}
	h.logAudit(r, actor, "key.rotate", namespace+"/"+req.KeyID+"->"+key.KeyID)
	WriteJSON(w, http.StatusCreated, key)
}

func (h *Handler) RevokeTrustedKey(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdmin(w, r) {
		return
	}
	req, ok := h.parseKeyRequest(w, r)
	if !ok {
		return
	}
	namespace := chi.URLParam(r, "namespace")
	actor := auth.ActorFromContext(r.Context())
	impact, err := h.registry.RevokeTrustedKey(r.Context(), namespace, strings.TrimSpace(req.KeyID), req.Reason, actor)
	if err != nil {
		writeTrustError(w, err, "KEY_REVOCATION_FAILED")
		return
	}
	h.logAudit(r, actor, "key.revoke", namespace+"/"+req.KeyID)
	WriteJSON(w, http.StatusOK, map[string]interface{}{"status": "revoked", "impact": impact})
}
