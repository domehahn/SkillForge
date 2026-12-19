package registry

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/skillforge/skill-registry/internal/metadata"
)

// RevocationSink is the admission gate a withdrawn version is revoked at (ADP-E06: a yank or a signer revocation in the registry must reach
// the gate, so a version withdrawn here is never admitted or executed again).
type RevocationSink interface {
	// Revoked returns the digests ("sha256:<hex>") the gate already revokes for every environment, without expiry.
	Revoked(ctx context.Context) (map[string]bool, error)
	// Revoke revokes digest for every environment.
	Revoke(ctx context.Context, digest, reason string) error
}

// RelayReport is the outcome of one relay run.
type RelayReport struct {
	Withdrawn int      `json:"withdrawn"`
	Relayed   int      `json:"relayed"`
	Present   int      `json:"already_revoked"`
	Failed    []string `json:"failed,omitempty"`
}

// SetRevocationRelay installs the gate withdrawn versions are relayed to (nil: no relay).
func (r *Registry) SetRevocationRelay(s RevocationSink) { r.relay = s }

// ErrNoRevocationRelay is returned by RelayRevocations when no relay is configured.
var ErrNoRevocationRelay = errors.New("no revocation relay is configured (supply_chain.revocation_relay)")

// RelayRevocations makes the gate revoke every withdrawn version. It is idempotent (a digest the gate already revokes is not posted again) and
// is run after every yank and signer revocation and by `skill-registry relay-revocations` (reconcile after an outage). An unrevoke at the gate
// stays a human decision there: an unyank here never lifts a gate revocation.
func (r *Registry) RelayRevocations(ctx context.Context, actor string) (*RelayReport, error) {
	if r.relay == nil {
		return nil, ErrNoRevocationRelay
	}
	withdrawn, err := r.repo.ListWithdrawnVersions(ctx)
	if err != nil {
		return nil, fmt.Errorf("list withdrawn versions: %w", err)
	}
	rep := &RelayReport{}
	present, err := r.relay.Revoked(ctx)
	if err != nil {
		r.auditRelay(ctx, actor, "", false, "read gate revocations: "+err.Error())
		return nil, fmt.Errorf("read gate revocations: %w", err)
	}
	done := map[string]bool{}
	for _, w := range withdrawn {
		d := "sha256:" + strings.ToLower(w.DigestSHA256)
		if done[d] {
			continue
		}
		done[d] = true
		rep.Withdrawn++
		if present[d] {
			rep.Present++
			continue
		}
		reason := fmt.Sprintf("skillforge: %s %s/%s@%s %s", w.Kind, w.Namespace, w.Name, w.Version, w.Reason)
		if err := r.relay.Revoke(ctx, d, reason); err != nil {
			rep.Failed = append(rep.Failed, d)
			r.auditRelay(ctx, actor, d, false, err.Error())
			continue
		}
		rep.Relayed++
		r.auditRelay(ctx, actor, d, true, reason)
	}
	if len(rep.Failed) > 0 {
		return rep, fmt.Errorf("%d revocation(s) could not be relayed", len(rep.Failed))
	}
	return rep, nil
}

func (r *Registry) auditRelay(ctx context.Context, actor, digest string, ok bool, msg string) {
	_ = r.repo.LogAudit(ctx, &metadata.AuditLog{Action: "revocation.relay", Name: digest, Actor: actor, Success: ok, Message: msg})
}

// relayAfter runs the relay after a withdrawal. A relay failure never undoes the withdrawal; it is audited and the reconcile command catches up.
func (r *Registry) relayAfter(ctx context.Context, actor string) {
	if r.relay == nil {
		return
	}
	if _, err := r.RelayRevocations(ctx, actor); err != nil {
		r.logger.Error("revocation relay incomplete; run skill-registry relay-revocations", "error", err)
	}
}

// SkgateRelay relays revocations to skgate (`POST /api/v1/revocations`, admin role). Token is a skgate admin token for this purpose only.
type SkgateRelay struct {
	BaseURL string
	Token   string
	Client  *http.Client
}

// NewSkgateRelay validates the gate URL: https only, except a loopback http URL for local tests.
func NewSkgateRelay(baseURL, token string) (*SkgateRelay, error) {
	u, err := url.Parse(strings.TrimRight(baseURL, "/"))
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("revocation relay url %q is not a URL", baseURL)
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && isLoopbackHost(u.Hostname())) {
		return nil, fmt.Errorf("revocation relay url must be https (http only on loopback), got %q", baseURL)
	}
	if strings.TrimSpace(token) == "" {
		return nil, errors.New("revocation relay needs a skgate token")
	}
	return &SkgateRelay{BaseURL: u.String(), Token: token, Client: &http.Client{Timeout: 15 * time.Second}}, nil
}

func isLoopbackHost(h string) bool { return h == "localhost" || h == "127.0.0.1" || h == "::1" }

func (s *SkgateRelay) do(ctx context.Context, method, path string, body []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, s.BaseURL+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+s.Token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("skgate %s %s: HTTP %d: %.300s", method, path, resp.StatusCode, out)
	}
	return out, nil
}

// Revoked implements RevocationSink: only revocations for every environment, without expiry and without a tenant scope count as present.
func (s *SkgateRelay) Revoked(ctx context.Context) (map[string]bool, error) {
	out, err := s.do(ctx, http.MethodGet, "/api/v1/revocations", nil)
	if err != nil {
		return nil, err
	}
	var list []struct {
		Digest      string     `json:"digest"`
		Environment string     `json:"environment"`
		Tenant      string     `json:"tenant"`
		ExpiresAt   *time.Time `json:"expires_at"`
	}
	if err := json.Unmarshal(out, &list); err != nil {
		return nil, fmt.Errorf("skgate revocations: %w", err)
	}
	m := map[string]bool{}
	for _, r := range list {
		if r.Environment == "" && r.Tenant == "" && r.ExpiresAt == nil {
			m[r.Digest] = true
		}
	}
	return m, nil
}

// Revoke implements RevocationSink.
func (s *SkgateRelay) Revoke(ctx context.Context, digest, reason string) error {
	body, _ := json.Marshal(map[string]string{"digest": digest, "reason": reason})
	_, err := s.do(ctx, http.MethodPost, "/api/v1/revocations", body)
	return err
}
