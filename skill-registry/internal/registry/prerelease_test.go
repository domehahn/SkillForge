package registry

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// A pre-release is reachable only by its exact version (or a tag set on purpose); floating references never select one.
func TestSemverMatchesNeverSelectsAPreReleaseForAFloatingReference(t *testing.T) {
	cases := []struct {
		version, constraint string
		want                bool
	}{
		{"1.1.0-rc.1", "", false}, {"1.1.0-rc.1", "*", false}, {"1.1.0-rc.1", "latest", false},
		{"1.1.0-rc.1", "^1.0.0", false}, {"1.1.0-rc.1", "~1.1.0", false},
		{"1.1.0-rc.2", "^1.1.0-rc.1", true}, {"1.1.0-rc.2", "~1.1.0-rc.1", true},
		{"1.2.0-rc.1", "^1.1.0-rc.1", false}, // a pre-release of another core
		{"1.1.0-rc.1", "^1.1.0-rc.2", false}, // below the base
		{"1.1.0", "^1.1.0-rc.1", true}, {"1.1.0-rc.1", "1.1.0-rc.1", true},
		{"1.0.0", "latest", true}, {"1.4.2", "^1.0.0", true}, {"2.0.0", "^1.0.0", false}, {"1.1.3", "~1.1.0", true}, {"1.2.0", "~1.1.0", false},
		{"1.0.0", "^not-semver", false},
	}
	for _, c := range cases {
		if got := semverMatches(c.version, c.constraint); got != c.want {
			t.Errorf("semverMatches(%q, %q) = %v, want %v", c.version, c.constraint, got, c.want)
		}
	}
}

func TestPreReleaseIsPublishableButNeverLatest(t *testing.T) {
	reg, cleanup := setupTestRegistry(t)
	defer cleanup()
	ctx := context.Background()
	publish := func(version string) {
		t.Helper()
		data := artifactPackage(t, map[string]string{
			"artifact.yaml": artifactManifest("prompt", "demo", "summary", version, "PROMPT.md", ""),
			"PROMPT.md":     "# summary " + version,
		})
		if _, err := reg.PublishArtifact(ctx, "prompt", "demo", "summary", version, data, "tgz", "tester"); err != nil {
			t.Fatalf("publish %s: %v", version, err)
		}
	}
	publish("1.1.0-rc.1") // only a pre-release so far: there is no latest
	if _, err := reg.ResolveArtifactVersion(ctx, "prompt", "demo", "summary", "latest"); err == nil {
		t.Fatal("latest must not resolve to the only, pre-release version")
	}
	publish("1.0.0")
	publish("1.1.0-rc.11")
	publish("1.1.0-rc.2")
	for ref, want := range map[string]string{"latest": "1.0.0", "*": "1.0.0", "^1.0.0": "1.0.0", "~1.0.0": "1.0.0", "1.1.0-rc.1": "1.1.0-rc.1",
		"^1.1.0-rc.1": "1.1.0-rc.11"} { // SemVer precedence: rc.11 > rc.2 (numeric identifiers compare numerically)
		v, err := reg.ResolveArtifactVersion(ctx, "prompt", "demo", "summary", ref)
		if err != nil {
			t.Fatalf("resolve %q: %v", ref, err)
		}
		if v.Version != want {
			t.Errorf("resolve %q = %s, want %s", ref, v.Version, want)
		}
	}
	a, err := reg.repo.GetArtifact(ctx, "prompt", "demo", "summary")
	if err != nil || a == nil {
		t.Fatalf("artifact: %v", err)
	}
	if a.LatestVersion == "1.1.0-rc.1" || a.LatestVersion == "1.1.0-rc.11" {
		t.Fatalf("latest hint names a pre-release: %s", a.LatestVersion)
	}
}

func TestTheLatestTagNeverNamesAPreRelease(t *testing.T) {
	reg, cleanup := setupTestRegistry(t)
	defer cleanup()
	ctx := context.Background()
	data := artifactPackage(t, map[string]string{
		"artifact.yaml": artifactManifest("prompt", "demo", "summary", "1.1.0-rc.1", "PROMPT.md", ""),
		"PROMPT.md":     "# summary",
	})
	if _, err := reg.PublishArtifact(ctx, "prompt", "demo", "summary", "1.1.0-rc.1", data, "tgz", "tester"); err != nil {
		t.Fatal(err)
	}
	for _, err := range []error{
		reg.PromoteArtifact(ctx, "prompt", "demo", "summary", "1.1.0-rc.1", "latest", "release-manager"),
		reg.SetDistTag(ctx, "demo", "summary", "latest", "1.1.0-rc.1", "release-manager"),
	} {
		if !errors.Is(err, ErrNotEligible) || !strings.Contains(err.Error(), "never names a pre-release") {
			t.Fatalf("latest -> pre-release must be refused before any other check, got %v", err)
		}
	}
	if err := refuseLatestPreRelease("next", "1.1.0-rc.1"); err != nil {
		t.Fatalf("another channel may name a pre-release: %v", err)
	}
}

// A pre-release skill package passes the publish profile (sklib accepts SemVer pre-releases in manifest.json) and is reachable by its exact
// version, while the skill's latest hint stays on the highest stable version (regression: v0.3.0 refused every pre-release at publish).
func TestPreReleaseSkillPassesThePublishProfileAndLatestStaysStable(t *testing.T) {
	reg, cleanup := setupTestRegistry(t)
	defer cleanup()
	ctx := context.Background()
	for _, v := range []string{"1.0.0", "1.1.0-rc.1"} {
		if _, err := reg.Publish(ctx, "test", "hello-skill", v, createTestPackageVersion(t, v), "tgz", PublishOptions{CreatedBy: "test-user"}); err != nil {
			t.Fatalf("publish %s: %v", v, err)
		}
	}
	skill, err := reg.repo.GetSkill(ctx, "test", "hello-skill")
	if err != nil || skill == nil {
		t.Fatalf("skill: %v", err)
	}
	if skill.LatestVersion != "1.0.0" {
		t.Fatalf("latest hint = %q, want the highest stable 1.0.0", skill.LatestVersion)
	}
	if v, err := reg.repo.GetVersion(ctx, "test", "hello-skill", "1.1.0-rc.1"); err != nil || v == nil {
		t.Fatalf("the exact pre-release version must be stored and reachable: %v", err)
	}
}
