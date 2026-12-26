package validation

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"sort"
	"strings"
	"testing"
)

func tgzFiles(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if err := tw.WriteHeader(&tar.Header{Name: n, Mode: 0o644, Size: int64(len(files[n])), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write([]byte(files[n]))
	}
	_ = tw.Close()
	_ = gz.Close()
	return buf.Bytes()
}

const testHookContract = "kind: hook\nhook:\n  events: [PreToolUse]\n  input_contracts: [PreToolUse/v1]\n  output_contract: hook-decision/v1\n  command: [bin/hook]\n  timeout_seconds: 30\n"
const testIdentity = "name: guard\nversion: 1.0.0\ndescription: d\ncompatible_with: [generic]\n"

func TestReadDeclaredPackage(t *testing.T) {
	b := func(m map[string]string) map[string][]byte {
		out := map[string][]byte{}
		for k, v := range m {
			out[k] = []byte(v)
		}
		return out
	}
	d, err := readDeclaredPackage(b(map[string]string{"SKILL.md": "x"}))
	if err != nil || d.Kind != packageKindSkill || d.Declared {
		t.Fatalf("no contract: %+v %v", d, err)
	}
	d, err = readDeclaredPackage(b(map[string]string{"skill.yaml": testIdentity}))
	if err != nil || d.Kind != packageKindSkill || !d.Declared {
		t.Fatalf("skill contract: %+v %v", d, err)
	}
	// below a packaging root, as skil and skpm strip it
	d, err = readDeclaredPackage(b(map[string]string{"guard-1.0.0/skill.yaml": testIdentity + testHookContract, "guard-1.0.0/bin/hook": "x"}))
	if err != nil || d.Kind != packageKindHook || d.Name != "guard" || d.Hook.TimeoutSeconds != 30 {
		t.Fatalf("hook below a packaging root: %+v %v", d, err)
	}
	// a nested example manifest is not the package contract
	d, err = readDeclaredPackage(b(map[string]string{"skill.yaml": testIdentity, "examples/skill.yaml": testIdentity + testHookContract, "SKILL.md": "x"}))
	if err != nil || d.Kind != packageKindSkill {
		t.Fatalf("nested example manifest: %+v %v", d, err)
	}
	for name, files := range map[string]map[string]string{
		"unknown kind":            {"skill.yaml": testIdentity + "kind: plugin\n"},
		"kind twice":              {"skill.yaml": testIdentity + "kind: skill\nkind: hook\n"},
		"kind list":               {"skill.yaml": testIdentity + "kind: [hook]\n"},
		"two documents":           {"skill.yaml": testIdentity + "---\nkind: hook\n"},
		"unreadable":              {"skill.yaml": "name: [x\n"},
		"hook without kind":       {"skill.yaml": testIdentity + strings.Replace(testHookContract, "kind: hook\n", "", 1), "bin/hook": "x"},
		"kind without hook":       {"skill.yaml": testIdentity + "kind: hook\n"},
		"manifests disagree":      {"skill.yaml": testIdentity, "skil.yaml": testIdentity + testHookContract, "bin/hook": "x"},
		"case variant disagrees":  {"skill.yaml": testIdentity, "SKIL.YML": testIdentity + testHookContract, "bin/hook": "x"},
		"executable missing":      {"skill.yaml": testIdentity + testHookContract},
		"absolute executable":     {"skill.yaml": testIdentity + strings.Replace(testHookContract, "[bin/hook]", "[/bin/sh]", 1)},
		"escaping executable":     {"skill.yaml": testIdentity + strings.Replace(testHookContract, "[bin/hook]", "[../x]", 1)},
		"timeout out of range":    {"skill.yaml": testIdentity + strings.Replace(testHookContract, "timeout_seconds: 30", "timeout_seconds: 0", 1), "bin/hook": "x"},
		"malformed event":         {"skill.yaml": testIdentity + strings.Replace(testHookContract, "[PreToolUse]", "['pre tool']", 1), "bin/hook": "x"},
		"unversioned contract":    {"skill.yaml": testIdentity + strings.Replace(testHookContract, "hook-decision/v1", "hook-decision", 1), "bin/hook": "x"},
		"unknown contract member": {"skill.yaml": testIdentity + testHookContract + "  image: x\n", "bin/hook": "x"},
	} {
		if d, err := readDeclaredPackage(b(files)); err == nil {
			t.Errorf("%s: read as %s without an error", name, d.Kind)
		}
	}
}

// The skill validator (skforge validate/package and the skill publish route) never accepts a hook package or an ambiguous kind.
func TestSkillValidationRefusesHookPackages(t *testing.T) {
	v := NewValidator(50, nil)
	codes := func(files map[string]string) string {
		res, err := v.ValidatePackage(tgzFiles(t, files), "tgz")
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, i := range res.StructuredErrors {
			out = append(out, i.Code)
		}
		if res.Valid && len(out) > 0 {
			t.Fatalf("valid with errors %v", out)
		}
		return strings.Join(out, ",")
	}
	if c := codes(map[string]string{"SKILL.md": "# s\n", "skill.yaml": testIdentity}); strings.Contains(c, "KIND") || strings.Contains(c, "NOT_A_SKILL") {
		t.Fatalf("a skill package was refused for its kind: %s", c)
	}
	if c := codes(map[string]string{"SKILL.md": "# s\n", "skill.yaml": testIdentity + "kind: skill\n"}); strings.Contains(c, "KIND") || strings.Contains(c, "NOT_A_SKILL") {
		t.Fatalf("an explicit skill was refused for its kind: %s", c)
	}
	if c := codes(map[string]string{"SKILL.md": "# s\n", "skill.yaml": testIdentity + testHookContract, "bin/hook": "x"}); !strings.Contains(c, "NOT_A_SKILL") {
		t.Fatalf("a hook package passed the skill validation: %s", c)
	}
	if c := codes(map[string]string{"SKILL.md": "# s\n", "skill.yaml": testIdentity + "kind: plugin\n"}); !strings.Contains(c, "INVALID_KIND") {
		t.Fatalf("an unknown kind passed the skill validation: %s", c)
	}
	if c := codes(map[string]string{"SKILL.md": "# s\n", "skill.yaml": testIdentity, "skil.yaml": testIdentity + testHookContract, "bin/hook": "x"}); !strings.Contains(c, "INVALID_KIND") {
		t.Fatalf("disagreeing manifests passed the skill validation: %s", c)
	}
}

func TestValidateArtifactPackageBindsKindToRoute(t *testing.T) {
	v := NewValidator(50, nil)
	hook := tgzFiles(t, map[string]string{"skill.yaml": testIdentity + testHookContract, "bin/hook": "x", "SKILL.md": "# g\n"})
	m, _, err := v.ValidateArtifactPackage(hook, "tgz", "hook")
	if err != nil || m.Kind != "hook" || m.Spec.Hook == nil || m.Spec.Hook.Command[0] != "bin/hook" || m.Metadata.Name != "guard" || m.Spec.Entrypoint != "skill.yaml" {
		t.Fatalf("hook package on the hook route: %v %+v", err, m)
	}
	for _, kind := range []string{"skill", "agent", "prompt", "tool", "bundle", "plugin", "policy"} {
		if _, _, err := v.ValidateArtifactPackage(hook, "tgz", kind); err == nil || !strings.Contains(err.Error(), "declares kind hook") {
			t.Errorf("hook package accepted as %s: %v", kind, err)
		}
	}
	skill := tgzFiles(t, map[string]string{"skill.yaml": testIdentity, "SKILL.md": "# s\n"})
	if _, _, err := v.ValidateArtifactPackage(skill, "tgz", "hook"); err == nil || !strings.Contains(err.Error(), "never published as a hook") {
		t.Fatalf("skill package accepted as a hook: %v", err)
	}
	if _, _, err := v.ValidateArtifactPackage(skill, "tgz", "skill"); err != nil {
		t.Fatalf("skill package refused as a skill: %v", err)
	}
	// the registry's own hook form (artifact.yaml, no package contract) is unchanged
	native := tgzFiles(t, map[string]string{"artifact.yaml": "apiVersion: skillforge.dev/v2\nkind: hook\nmetadata:\n  name: n\n  version: 1.0.0\nspec:\n  hook:\n    event: pre-tool\n    command: [run]\n", "hook.yaml": "x"})
	if m, _, err := v.ValidateArtifactPackage(native, "tgz", "hook"); err != nil || m.Spec.Hook.Event != "pre-tool" || len(m.Spec.Hook.Events) != 0 {
		t.Fatalf("registry-native hook: %v", err)
	}
	// and it still needs a known event when it names no contract events
	bad := tgzFiles(t, map[string]string{"artifact.yaml": "apiVersion: skillforge.dev/v2\nkind: hook\nmetadata:\n  name: n\n  version: 1.0.0\nspec:\n  hook:\n    command: [run]\n", "hook.yaml": "x"})
	if _, _, err := v.ValidateArtifactPackage(bad, "tgz", "hook"); err == nil || !strings.Contains(err.Error(), "spec.hook.event") {
		t.Fatalf("hook without an event: %v", err)
	}
}
