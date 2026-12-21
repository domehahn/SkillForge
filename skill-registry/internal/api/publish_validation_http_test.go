package api_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/skillforge/skill-registry/internal/trust/trusttest"
)

// A publish whose version (build metadata, skillspec pre-release contract v1), name or namespace is refused by validation is a client error:
// 400 VALIDATION_FAILED with the reason, never 500 PUBLISH_FAILED. Regression: after #62 the build-metadata refusal surfaced as 500 on
// PUT /api/v1/skills/{namespace}/{name}/versions/{version}, which hid the reason from the publisher.
func TestPublishRefusedByValidationIsABadRequest(t *testing.T) {
	f := newEvidenceFixture(t)
	for _, c := range []struct{ path, version string }{
		{"/api/v1/skills/acme/meta-skill/versions/1.0.0+upstream.dc4eb4d", "1.0.0+upstream.dc4eb4d"},
		{"/api/v1/skills/acme/meta-skill/versions/1.0.0-rc.1+build.7", "1.0.0-rc.1+build.7"},
		{"/api/v1/skills/acme/meta-skill/versions/v1.0.0", "v1.0.0"},
	} {
		pkg := buildTgzPackage(t, "acme", "meta-skill", c.version)
		out := f.a.expect(http.StatusBadRequest, "pub", "PUT", c.path, pkg, provHeader(f.prov.Provenance(trusttest.Sha256Hex(pkg))))
		if !strings.Contains(string(out), "VALIDATION_FAILED") || !strings.Contains(string(out), "invalid version") {
			t.Fatalf("%s: want VALIDATION_FAILED with the reason, got %s", c.version, out)
		}
	}
	// the same package under a version without build metadata is published
	f.publish(t, "meta-skill", "1.0.0", true)
}
