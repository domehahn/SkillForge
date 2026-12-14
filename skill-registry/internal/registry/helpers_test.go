package registry

import (
	"context"
	"testing"
	"time"

	"github.com/skillforge/skill-registry/internal/trust"
	"github.com/skillforge/skill-registry/internal/trust/trusttest"
)

// attestor registers one provenance and one evidence key for a namespace and
// can then submit genuinely signed envelopes for versions in it.
type attestor struct {
	t         *testing.T
	reg       *Registry
	namespace string
	prov, ev  *trusttest.Signer
}

func newAttestor(t *testing.T, reg *Registry, namespace string) *attestor {
	t.Helper()
	a := &attestor{t: t, reg: reg, namespace: namespace, prov: trusttest.NewSigner(), ev: trusttest.NewSigner()}
	ctx := context.Background()
	if _, err := reg.RegisterTrustedKey(ctx, namespace, a.prov.PubB64, trust.UsageProvenance, "test", nil, "admin"); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.RegisterTrustedKey(ctx, namespace, a.ev.PubB64, trust.UsageEvidence, "test", nil, "admin"); err != nil {
		t.Fatal(err)
	}
	return a
}

// attest submits signed provenance and passing evidence for the exact version.
func (a *attestor) attest(kind, name, version, digest string) {
	a.t.Helper()
	ctx := context.Background()
	for _, env := range []trust.Envelope{a.prov.Provenance(digest), a.ev.Evidence(trusttest.PassingEvidence(digest, name, version, a.reg.now()))} {
		env := env
		if _, err := a.reg.SubmitSignedEvidence(ctx, kind, a.namespace, name, version, &env, "ci"); err != nil {
			a.t.Fatalf("attest: %v", err)
		}
	}
}

var _ = time.Now
