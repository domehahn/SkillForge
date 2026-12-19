package registry

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/skillforge/skill-registry/internal/trust"
	"github.com/skillforge/skill-registry/internal/trust/trusttest"
)

type fakeGate struct {
	mu      sync.Mutex
	revoked map[string]string
	fail    bool
	posts   int
}

func (g *fakeGate) Revoked(context.Context) (map[string]bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	m := map[string]bool{}
	for d := range g.revoked {
		m[d] = true
	}
	return m, nil
}

func (g *fakeGate) Revoke(_ context.Context, d, reason string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.fail {
		return errors.New("gate unreachable")
	}
	g.posts++
	g.revoked[d] = reason
	return nil
}

func TestYankAndSignerRevocationAreRelayedToTheGate(t *testing.T) {
	reg, cleanup := setupTestRegistry(t)
	defer cleanup()
	ctx := context.Background()
	if _, err := reg.RelayRevocations(ctx, "admin"); !errors.Is(err, ErrNoRevocationRelay) {
		t.Fatalf("without a relay the reconcile must say so, got %v", err)
	}
	gate := &fakeGate{revoked: map[string]string{}}
	reg.SetRevocationRelay(gate)
	a := newAttestor(t, reg, "test")
	d := skillDigest(t)
	prov := a.prov.Provenance(d)
	if _, err := publishSkill(t, reg, &prov, "alice"); err != nil {
		t.Fatal(err)
	}
	want := "sha256:" + d
	if rep, err := reg.RelayRevocations(ctx, "admin"); err != nil || rep.Withdrawn != 0 || len(gate.revoked) != 0 {
		t.Fatalf("nothing withdrawn yet: %+v %v", rep, err)
	}

	// A failed relay never undoes the yank; the reconcile catches up once the gate is reachable again.
	gate.fail = true
	if err := reg.YankVersion(ctx, "test", "hello-skill", "1.0.0", "compromised upstream", "admin"); err != nil {
		t.Fatalf("yank must succeed even when the relay fails: %v", err)
	}
	if v, _ := reg.repo.GetVersion(ctx, "test", "hello-skill", "1.0.0"); v == nil || !v.Yanked {
		t.Fatal("version must stay yanked")
	}
	gate.fail = false
	rep, err := reg.RelayRevocations(ctx, "admin")
	if err != nil || rep.Relayed != 1 || !strings.Contains(gate.revoked[want], "yanked") {
		t.Fatalf("reconcile must relay the yank: %+v %v %v", rep, err, gate.revoked)
	}
	// Idempotent: a revoked digest is not posted again.
	rep, err = reg.RelayRevocations(ctx, "admin")
	if err != nil || rep.Relayed != 0 || rep.Present != 1 || gate.posts != 1 {
		t.Fatalf("second run must be a no-op: %+v %v posts=%d", rep, err, gate.posts)
	}
	// An unyank here never lifts the gate revocation (a human decision at the gate).
	if err := reg.UnyankVersion(ctx, "test", "hello-skill", "1.0.0", "admin"); err != nil {
		t.Fatal(err)
	}
	if _, ok := gate.revoked[want]; !ok {
		t.Fatal("unyank must not lift the gate revocation")
	}

	// Revoking the signer withdraws every version it signed: relayed immediately.
	delete(gate.revoked, want)
	if _, err := reg.RevokeTrustedKey(ctx, "test", a.prov.KeyID, "key compromised", "admin"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(gate.revoked[want], "signature rejected") {
		t.Fatalf("a signer revocation must reach the gate: %v", gate.revoked)
	}
}

func TestFailedScanIsRelayedToTheGate(t *testing.T) {
	reg, cleanup := setupTestRegistry(t)
	defer cleanup()
	ctx := context.Background()
	gate := &fakeGate{revoked: map[string]string{}}
	reg.SetRevocationRelay(gate)
	a := newAttestor(t, reg, "test")
	d := skillDigest(t)
	if _, err := publishSkill(t, reg, nil, "alice"); err != nil {
		t.Fatal(err)
	}
	bad := passingFor(reg, d, "hello-skill", "1.0.0", reg.now().Add(-time.Minute))
	bad.Status, bad.Verdict = "FAIL", "BLOCK"
	env := a.ev.Evidence(bad)
	if out, err := reg.SubmitSignedEvidence(ctx, "skill", "test", "hello-skill", "1.0.0", &env, "ci"); err != nil || out.ScanStatus != trust.ScanFailed {
		t.Fatalf("failing evidence: %v", err)
	}
	if !strings.Contains(gate.revoked["sha256:"+d], "scan failed") {
		t.Fatalf("a failed scan must reach the gate: %v", gate.revoked)
	}
}

// The HTTP contract of skgate's revocation API (internal/api/server.go: strict decode, admin bearer token, Revocation JSON).
func TestSkgateRelayHTTPContract(t *testing.T) {
	var stored []map[string]interface{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer admin-token" {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		switch r.Method {
		case http.MethodGet:
			_ = json.NewEncoder(w).Encode(stored)
		case http.MethodPost:
			var in struct {
				Digest string `json:"digest"`
				Reason string `json:"reason,omitempty"`
			}
			dec := json.NewDecoder(r.Body)
			dec.DisallowUnknownFields()
			if err := dec.Decode(&in); err != nil || in.Digest == "" {
				http.Error(w, `{"code":"SKGATE-REVOCATION-INVALID"}`, 400)
				return
			}
			stored = append(stored, map[string]interface{}{"id": "rev-1", "digest": in.Digest, "environment": "", "reason": in.Reason})
			w.WriteHeader(201)
		}
	}))
	defer srv.Close()
	if _, err := NewSkgateRelay("http://gate.example", "t"); err == nil {
		t.Fatal("plain http to a non-loopback gate must be refused")
	}
	if _, err := NewSkgateRelay(srv.URL, ""); err == nil {
		t.Fatal("a relay without a token must be refused")
	}
	bad, _ := NewSkgateRelay(srv.URL, "wrong")
	if err := bad.Revoke(context.Background(), "sha256:"+strings.Repeat("a", 64), "x"); err == nil {
		t.Fatal("a refused request must be an error")
	}
	s, err := NewSkgateRelay(srv.URL, "admin-token")
	if err != nil {
		t.Fatal(err)
	}
	d := "sha256:" + strings.Repeat("a", 64)
	if err := s.Revoke(context.Background(), d, "skillforge: yanked"); err != nil {
		t.Fatal(err)
	}
	m, err := s.Revoked(context.Background())
	if err != nil || !m[d] {
		t.Fatalf("revoked set: %v %v", m, err)
	}
	stored = append(stored, map[string]interface{}{"digest": "sha256:" + strings.Repeat("b", 64), "environment": "staging"})
	if m, _ := s.Revoked(context.Background()); m["sha256:"+strings.Repeat("b", 64)] {
		t.Fatal("an environment-scoped revocation does not count as revoked everywhere")
	}
}

// TestSkgateRelayAgainstARealGate runs the relay against a REAL skgate when SKILLFORGE_TEST_SKGATE_URL and SKILLFORGE_TEST_SKGATE_TOKEN name a
// throw-away test gate (ADP E06 runs it against the pinned skgate binary). It is skipped otherwise.
func TestSkgateRelayAgainstARealGate(t *testing.T) {
	url, token := os.Getenv("SKILLFORGE_TEST_SKGATE_URL"), os.Getenv("SKILLFORGE_TEST_SKGATE_TOKEN")
	if url == "" || token == "" {
		t.Skip("SKILLFORGE_TEST_SKGATE_URL/SKILLFORGE_TEST_SKGATE_TOKEN not set (real skgate integration)")
	}
	reg, cleanup := setupTestRegistry(t)
	defer cleanup()
	ctx := context.Background()
	relay, err := NewSkgateRelay(url, token)
	if err != nil {
		t.Fatal(err)
	}
	reg.SetRevocationRelay(relay)
	pkg := createTestPackage(t)
	d := trusttest.Sha256Hex(pkg)
	if _, err := publishSkill(t, reg, nil, "alice"); err != nil {
		t.Fatal(err)
	}
	if err := reg.YankVersion(ctx, "test", "hello-skill", "1.0.0", "real gate relay test", "admin"); err != nil {
		t.Fatal(err)
	}
	m, err := relay.Revoked(ctx)
	if err != nil || !m["sha256:"+d] {
		t.Fatalf("the real gate must list the relayed revocation: %v %v", m, err)
	}
	rep, err := reg.RelayRevocations(ctx, "admin")
	if err != nil || rep.Relayed != 0 || rep.Present != 1 {
		t.Fatalf("reconcile against the real gate must be idempotent: %+v %v", rep, err)
	}
}
