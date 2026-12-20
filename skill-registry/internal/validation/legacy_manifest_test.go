package validation

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
)

// legacyPublishPackage is a package as skpm before v2.5.0 wrote it: manifest.json without `files`.
func legacyPublishPackage(t *testing.T, manifest map[string]any) []byte {
	t.Helper()
	files := map[string]string{
		"SKILL.md":     "# GitLab Policy Reviewer\n",
		"VERSION":      "1.5.0\n",
		"skill.yaml":   canonicalSkillYAML("codex"),
		"CHANGELOG.md": "# Changelog\n\n## 1.5.0\n\n### Added\n- Added initial skill implementation.\n",
		"README.md":    "# README\n",
	}
	var sums strings.Builder
	for _, name := range []string{"CHANGELOG.md", "README.md", "SKILL.md", "VERSION", "skill.yaml"} {
		h := sha256.Sum256([]byte(files[name]))
		sums.WriteString(hex.EncodeToString(h[:]) + "  " + name + "\n")
	}
	m := map[string]any{"spec_version": 1, "name": "gitlab-policy-reviewer", "namespace": "default", "version": "1.5.0",
		"entrypoint": "SKILL.md", "compatible_with": []string{"codex"}, "package_type": "tgz",
		"packaged_by": "skpm 2.3.0", "packaged_at": "1970-01-01T00:00:00Z"}
	for k, v := range manifest {
		m[k] = v
	}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	files["manifest.json"] = string(raw)
	files["checksums.txt"] = sums.String()
	return createTestTarGz(t, files)
}

func TestPublishAcceptsALegacyManifestWithoutFilesAndSaysSo(t *testing.T) {
	result, err := NewValidator(50, nil).ValidatePackageWithProfile(legacyPublishPackage(t, nil), "tgz", ProfilePublish)
	if err != nil {
		t.Fatal(err)
	}
	if !result.Valid {
		t.Fatalf("a package from skpm < 2.5.0 must stay publishable, errors: %#v", result.Errors)
	}
	found := false
	for _, w := range result.Warnings {
		found = found || strings.Contains(w, "lists no files")
	}
	if !found {
		t.Fatalf("the derived file list must be visible as a warning, warnings: %#v", result.Warnings)
	}
}

func TestPublishStillRefusesAMalformedFilesList(t *testing.T) {
	data := legacyPublishPackage(t, map[string]any{"files": []string{"SKILL.md", "SKILL.md"}})
	result, err := NewValidator(50, nil).ValidatePackageWithProfile(data, "tgz", ProfilePublish)
	if err != nil {
		t.Fatal(err)
	}
	if result.Valid {
		t.Fatal("a manifest that lists files must still be validated")
	}
	assertHasError(t, result.Errors, "duplicate file path")
}

func TestPublishStillRefusesALegacyManifestWithAMissingRequiredField(t *testing.T) {
	data := legacyPublishPackage(t, map[string]any{"package_type": ""})
	result, err := NewValidator(50, nil).ValidatePackageWithProfile(data, "tgz", ProfilePublish)
	if err != nil {
		t.Fatal(err)
	}
	if result.Valid {
		t.Fatal("deriving files must not relax any other manifest requirement")
	}
	assertHasError(t, result.Errors, "package_type must not be empty")
}
