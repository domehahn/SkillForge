package registry

import (
	"context"
	"strings"
	"testing"

	"github.com/skillforge/skill-registry/internal/trust"
)

const hookContract = `kind: hook
hook:
  events: [PreToolUse]
  input_contracts: [PreToolUse/v1]
  output_contract: hook-decision/v1
  command: [bin/hook, --strict]
  timeout_seconds: 30
`

// hookPackage is a supply-chain hook package as skpm builds it: skill.yaml with `kind: hook` and the contract, no artifact.yaml.
func hookPackage(t *testing.T, extra map[string]string) []byte {
	files := map[string]string{
		"skill.yaml": "name: path-guard\nnamespace: demo\nversion: 1.0.0\ndescription: Denies writes below protected paths.\nowners: [platform-security]\ncompatible_with: [generic]\n" + hookContract,
		"SKILL.md":   "# path-guard\n",
		"bin/hook":   "#!/bin/sh\necho '{\"decision\":\"deny\"}'\n",
	}
	for k, v := range extra {
		if v == "" {
			delete(files, k)
		} else {
			files[k] = v
		}
	}
	return artifactPackage(t, files)
}

// A hook package is published as a hook artifact: the registry manifest is derived from the package contract, the artifact is listed and
// filtered by its kind, and it accepts hook evidence only.
func TestHookPackageIsPublishedListedAndBoundToHookEvidence(t *testing.T) {
	reg, cleanup := setupTestRegistry(t)
	defer cleanup()
	ctx := context.Background()
	res, err := reg.PublishArtifact(ctx, "hook", "demo", "path-guard", "1.0.0", hookPackage(t, nil), "tgz", "owner")
	if err != nil {
		t.Fatal(err)
	}
	h := res.Version.Manifest.Spec.Hook
	if res.Version.Kind != "hook" || h == nil || len(h.Events) != 1 || h.Events[0] != "PreToolUse" || h.OutputContract != "hook-decision/v1" ||
		len(h.Command) != 2 || h.Command[0] != "bin/hook" || h.TimeoutSeconds != 30 || res.Version.Manifest.APIVersion != "skillforge.dev/v2" {
		t.Fatalf("hook manifest was not derived from the package contract: %+v / %+v", res.Version, h)
	}
	hooks, n, err := reg.ListArtifacts(ctx, "hook", "", "demo", "", 10, 0, false)
	if err != nil || n != 1 || len(hooks) != 1 || hooks[0].Kind != "hook" || hooks[0].Name != "path-guard" {
		t.Fatalf("listing by kind hook: %v %d %+v", err, n, hooks)
	}
	if skills, n, err := reg.ListArtifacts(ctx, "skill", "", "demo", "", 10, 0, false); err != nil || n != 0 || len(skills) != 0 {
		t.Fatalf("the hook is listed as a skill: %v %d %+v", err, n, skills)
	}

	// evidence: only what the scanner signed as a hook package is accepted for the hook
	digest := res.Version.DigestSHA256
	a := newAttestor(t, reg, "demo")
	for _, typ := range []string{"", "skill-package", "mcp-server"} { // "" = the fixture default compiled-skill
		o := passingFor(reg, digest, "path-guard", "1.0.0", reg.now())
		o.ArtifactType = typ
		env := a.ev.Evidence(o)
		if _, err := reg.SubmitSignedEvidence(ctx, "hook", "demo", "path-guard", "1.0.0", &env, "ci"); err == nil || !strings.Contains(err.Error(), "the version is a hook") {
			t.Fatalf("evidence of artifact type %q was accepted for a hook: %v", typ, err)
		}
	}
	o := passingFor(reg, digest, "path-guard", "1.0.0", reg.now())
	o.ArtifactType = "hook-package"
	env := a.ev.Evidence(o)
	out, err := reg.SubmitSignedEvidence(ctx, "hook", "demo", "path-guard", "1.0.0", &env, "ci")
	if err != nil || out.ScanStatus != trust.ScanPassed {
		t.Fatalf("hook-package evidence for the hook: %v %+v", err, out)
	}
}

// Kind confusion at publish, both directions, on every route.
func TestKindConfusionAtPublishIsRefused(t *testing.T) {
	reg, cleanup := setupTestRegistry(t)
	defer cleanup()
	ctx := context.Background()
	hook := hookPackage(t, nil)
	// a hook package on any non-hook artifact route
	for _, kind := range []string{"skill", "prompt", "tool", "plugin"} {
		if _, err := reg.PublishArtifact(ctx, kind, "demo", "path-guard", "1.0.0", hook, "tgz", "owner"); err == nil || !strings.Contains(err.Error(), "declares kind hook") {
			t.Errorf("a hook package was published as %s: %v", kind, err)
		}
	}
	// a hook package on the skill route (/api/v1/skills/...)
	if _, err := reg.Publish(ctx, "demo", "path-guard", "1.0.0", hook, "tgz", PublishOptions{CreatedBy: "owner"}); err == nil || !strings.Contains(err.Error(), "declares kind hook") {
		t.Errorf("a hook package was published as a skill: %v", err)
	}
	// a skill package on the hook route, with and without an artifact.yaml that claims to be a hook
	skillYAML := "name: path-guard\nnamespace: demo\nversion: 1.0.0\ndescription: d\ncompatible_with: [generic]\n"
	hookManifest := "apiVersion: skillforge.dev/v2\nkind: hook\nmetadata:\n  namespace: demo\n  name: path-guard\n  version: 1.0.0\nspec:\n  entrypoint: hook.yaml\n  hook:\n    event: pre-tool\n    command: [bin/hook]\n"
	for name, files := range map[string]map[string]string{
		"skill.yaml without kind":        {"skill.yaml": skillYAML, "SKILL.md": "# s\n"},
		"skill.yaml with kind skill":     {"skill.yaml": skillYAML + "kind: skill\n", "SKILL.md": "# s\n"},
		"skill contract + artifact.yaml": {"skill.yaml": skillYAML, "artifact.yaml": hookManifest, "hook.yaml": "x", "bin/hook": "x"},
	} {
		if _, err := reg.PublishArtifact(ctx, "hook", "demo", "path-guard", "1.0.0", artifactPackage(t, files), "tgz", "owner"); err == nil || !strings.Contains(err.Error(), "never published as a hook") {
			t.Errorf("%s was published as a hook: %v", name, err)
		}
	}
	// an ambiguous or broken kind is published nowhere
	for name, extra := range map[string]map[string]string{
		"unknown kind":            {"skill.yaml": skillYAML + "kind: plugin\n"},
		"kind twice":              {"skill.yaml": skillYAML + "kind: skill\nkind: hook\n"},
		"hook without contract":   {"skill.yaml": skillYAML + "kind: hook\n"},
		"contract without kind":   {"skill.yaml": skillYAML + strings.Replace(hookContract, "kind: hook\n", "", 1)},
		"two manifests disagree":  {"skil.yaml": skillYAML},
		"executable not packaged": {"bin/hook": ""},
		"unknown contract member": {"skill.yaml": skillYAML + hookContract + "  network: true\n"},
	} {
		data := hookPackage(t, extra)
		for _, kind := range []string{"hook", "skill"} {
			if _, err := reg.PublishArtifact(ctx, kind, "demo", "path-guard", "1.0.0", data, "tgz", "owner"); err == nil {
				t.Errorf("%s was published as %s", name, kind)
			}
		}
		if _, err := reg.Publish(ctx, "demo", "path-guard", "1.0.0", data, "tgz", PublishOptions{CreatedBy: "owner"}); err == nil {
			t.Errorf("%s was published on the skill route", name)
		}
	}
	if _, n, err := reg.ListArtifacts(ctx, "", "", "demo", "", 10, 0, false); err != nil || n != 0 {
		t.Fatalf("a refused publish left an artifact behind: %v %d", err, n)
	}
}

// An artifact.yaml next to the package contract must say the same; it cannot swap the command, the timeout or the events.
func TestHookManifestMustAgreeWithThePackageContract(t *testing.T) {
	reg, cleanup := setupTestRegistry(t)
	defer cleanup()
	ctx := context.Background()
	manifest := func(hook string) string {
		return "apiVersion: skillforge.dev/v2\nkind: hook\nmetadata:\n  namespace: demo\n  name: path-guard\n  version: 1.0.0\nspec:\n  entrypoint: skill.yaml\n  hook:\n" + hook
	}
	for name, hook := range map[string]string{
		"another command": "    event: pre-tool\n    command: [bin/other]\n",
		"another timeout": "    event: pre-tool\n    timeout_seconds: 3600\n",
		"other events":    "    events: [PostToolUse]\n",
		"an image":        "    event: pre-tool\n    image: example.test/hook@sha256:" + strings.Repeat("a", 64) + "\n",
	} {
		data := hookPackage(t, map[string]string{"artifact.yaml": manifest(hook), "bin/other": "x"})
		if _, err := reg.PublishArtifact(ctx, "hook", "demo", "path-guard", "1.0.0", data, "tgz", "owner"); err == nil || !strings.Contains(err.Error(), "spec.hook") {
			t.Errorf("%s: %v", name, err)
		}
	}
	data := hookPackage(t, map[string]string{"artifact.yaml": manifest("    event: pre-tool\n    command: [bin/hook, --strict]\n    failure_policy: fail-closed\n")})
	res, err := reg.PublishArtifact(ctx, "hook", "demo", "path-guard", "1.0.0", data, "tgz", "owner")
	if err != nil {
		t.Fatal(err)
	}
	if h := res.Version.Manifest.Spec.Hook; h.Event != "pre-tool" || h.TimeoutSeconds != 30 || len(h.Events) != 1 || h.FailurePolicy != "fail-closed" {
		t.Fatalf("agreeing manifest: %+v", h)
	}
}

// Hook evidence is never accepted for a skill, on the skill route's artifact; skill evidence stays accepted.
func TestSkillVersionRefusesHookEvidence(t *testing.T) {
	reg, cleanup := setupTestRegistry(t)
	defer cleanup()
	ctx := context.Background()
	v, err := publishSkill(t, reg, nil, "owner")
	if err != nil {
		t.Fatal(err)
	}
	a := newAttestor(t, reg, "test")
	o := passingFor(reg, v.DigestSHA256, "hello-skill", "1.0.0", reg.now())
	o.ArtifactType = "hook-package"
	env := a.ev.Evidence(o)
	if _, err := reg.SubmitSignedEvidence(ctx, "skill", "test", "hello-skill", "1.0.0", &env, "ci"); err == nil || !strings.Contains(err.Error(), "hook package") {
		t.Fatalf("hook evidence was accepted for a skill: %v", err)
	}
	// what skil signs for a skill package (the older compiled-skill is what every other test of this package submits)
	o = passingFor(reg, v.DigestSHA256, "hello-skill", "1.0.0", reg.now())
	o.ArtifactType = "skill-package"
	env = a.ev.Evidence(o)
	if _, err := reg.SubmitSignedEvidence(ctx, "skill", "test", "hello-skill", "1.0.0", &env, "ci"); err != nil {
		t.Fatalf("skill-package evidence refused for a skill: %v", err)
	}
}
