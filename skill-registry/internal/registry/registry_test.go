package registry

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/skillforge/skill-registry/internal/metadata"
	"github.com/skillforge/skill-registry/internal/observability"
	"github.com/skillforge/skill-registry/internal/storage"
	"github.com/skillforge/skill-registry/internal/validation"
)

// testDataDir is the blob directory of the registry most recently built by setupTestRegistry.
var testDataDir string

func setupTestRegistry(t *testing.T) (*Registry, func()) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")
	dataDir := filepath.Join(tmpDir, "data")
	testDataDir = dataDir

	repo, err := metadata.NewRepository(dbPath)
	if err != nil {
		t.Fatalf("Failed to create repository: %v", err)
	}

	store, err := storage.NewStorage(dataDir)
	if err != nil {
		t.Fatalf("Failed to create storage: %v", err)
	}

	validator := validation.NewValidator(50, []string{".exe"})
	logger := observability.NewLogger()

	reg := NewRegistry(repo, store, validator, logger)

	cleanup := func() {
		repo.Close()
		os.RemoveAll(tmpDir)
	}

	return reg, cleanup
}

func TestPublish(t *testing.T) {
	reg, cleanup := setupTestRegistry(t)
	defer cleanup()

	ctx := context.Background()

	// Create a simple valid package
	data := createTestPackage(t)

	skillVersion, err := reg.Publish(ctx, "test", "hello-skill", "1.0.0", data, "tgz", PublishOptions{
		CreatedBy: "test-user",
	})

	if err != nil {
		t.Fatalf("Publish failed: %v", err)
	}

	if skillVersion.Name != "hello-skill" {
		t.Errorf("Expected name 'hello-skill', got '%s'", skillVersion.Name)
	}

	if skillVersion.Version != "1.0.0" {
		t.Errorf("Expected version '1.0.0', got '%s'", skillVersion.Version)
	}
}

func TestPublishDuplicate(t *testing.T) {
	reg, cleanup := setupTestRegistry(t)
	defer cleanup()

	ctx := context.Background()
	data := createTestPackage(t)

	// Publish once
	_, err := reg.Publish(ctx, "test", "hello-skill", "1.0.0", data, "tgz", PublishOptions{
		CreatedBy: "test-user",
	})
	if err != nil {
		t.Fatalf("First publish failed: %v", err)
	}

	// Publish again without force
	_, err = reg.Publish(ctx, "test", "hello-skill", "1.0.0", data, "tgz", PublishOptions{
		CreatedBy: "test-user",
	})
	if err == nil {
		t.Error("Expected duplicate publish to fail")
	}

	// Published versions remain immutable, even with force.
	_, err = reg.Publish(ctx, "test", "hello-skill", "1.0.0", data, "tgz", PublishOptions{
		CreatedBy: "test-user",
		Force:     true,
	})
	if err == nil {
		t.Error("Expected forced duplicate publish to fail")
	}
}

func TestDistTagsAndDownloadCount(t *testing.T) {
	reg, cleanup := setupTestRegistry(t)
	defer cleanup()
	ctx := context.Background()
	data := createTestPackage(t)

	sv, err := reg.Publish(ctx, "test", "hello-skill", "1.0.0", data, "tgz", PublishOptions{CreatedBy: "test-user"})
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.SetDistTag(ctx, "test", "hello-skill", "stable", "1.0.0", "promoter"); err == nil {
		t.Fatal("tagging an unverified version must be refused")
	}
	newAttestor(t, reg, "test").attest("skill", "hello-skill", "1.0.0", sv.DigestSHA256)
	if err := reg.SetDistTag(ctx, "test", "hello-skill", "stable", "1.0.0", "test-user"); err == nil {
		t.Fatal("self-tagging must be refused")
	}
	if err := reg.SetDistTag(ctx, "test", "hello-skill", "stable", "1.0.0", "promoter"); err != nil {
		t.Fatal(err)
	}
	tags, err := reg.ListDistTags(ctx, "test", "hello-skill")
	if err != nil {
		t.Fatal(err)
	}
	// "latest" is only a hint: publishing never moves a dist-tag, promotion does.
	if _, ok := tags["latest"]; ok || tags["stable"] != "1.0.0" {
		t.Fatalf("unexpected tags: %#v", tags)
	}
	if _, _, err := reg.Download(ctx, "test", "hello-skill", "stable"); err != nil {
		t.Fatal(err)
	}
	// "latest" is not a tag any more (hint only), so it cannot be downloaded as a floating reference.
	if _, _, err := reg.Download(ctx, "test", "hello-skill", "latest"); err == nil {
		t.Fatal("latest must not resolve to a download without a promoted tag")
	}
	skill, versions, err := reg.GetSkill(ctx, "test", "hello-skill")
	if err != nil {
		t.Fatal(err)
	}
	if skill.Downloads != 1 || versions[0].Downloads != 1 {
		t.Fatalf("unexpected download counts: skill=%d version=%d", skill.Downloads, versions[0].Downloads)
	}
}

func TestGetVersion(t *testing.T) {
	reg, cleanup := setupTestRegistry(t)
	defer cleanup()

	ctx := context.Background()
	data := createTestPackage(t)

	// Publish
	_, err := reg.Publish(ctx, "test", "hello-skill", "1.0.0", data, "tgz", PublishOptions{
		CreatedBy: "test-user",
	})
	if err != nil {
		t.Fatalf("Publish failed: %v", err)
	}

	// Get version
	skillVersion, err := reg.GetVersion(ctx, "test", "hello-skill", "1.0.0")
	if err != nil {
		t.Fatalf("GetVersion failed: %v", err)
	}

	if skillVersion.Version != "1.0.0" {
		t.Errorf("Expected version '1.0.0', got '%s'", skillVersion.Version)
	}
}

func TestDownload(t *testing.T) {
	reg, cleanup := setupTestRegistry(t)
	defer cleanup()

	ctx := context.Background()
	data := createTestPackage(t)

	// Publish
	published, err := reg.Publish(ctx, "test", "hello-skill", "1.0.0", data, "tgz", PublishOptions{
		CreatedBy: "test-user",
	})
	if err != nil {
		t.Fatalf("Publish failed: %v", err)
	}

	// Download
	downloadedData, skillVersion, err := reg.Download(ctx, "test", "hello-skill", "1.0.0")
	if err != nil {
		t.Fatalf("Download failed: %v", err)
	}

	if skillVersion.DigestSHA256 != published.DigestSHA256 {
		t.Error("Digest mismatch")
	}

	if len(downloadedData) != len(data) {
		t.Error("Downloaded data size mismatch")
	}
}

func createTestPackage(t *testing.T) []byte { return createTestPackageVersion(t, "1.0.0") }

// createTestPackageVersion builds a deterministic package (sorted entries) so digests are reproducible.
func createTestPackageVersion(t *testing.T, version string) []byte {
	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)

	skillMD := "# Hello Skill\n\nA test skill."
	sum := sha256.Sum256([]byte(skillMD))
	files := map[string]string{
		"SKILL.md":      skillMD,
		"VERSION":       version + "\n",
		"skill.yaml":    "name: hello-skill\nnamespace: test\nversion: " + version + "\ndescription: A test skill.\nowners:\n  - test-team\nlicense: MIT\ncompatible_with:\n  - codex\nentrypoint: SKILL.md\nsecurity:\n  requires_network: false\n  requires_secrets: false\n  writes_files: false\n  runs_commands: false\n",
		"CHANGELOG.md":  "# Changelog\n\n## " + version + "\n\n### Added\n- Initial test skill.\n",
		"README.md":     "# README",
		"manifest.json": `{"spec_version":1,"name":"hello-skill","namespace":"test","version":"` + version + `","entrypoint":"SKILL.md","compatible_with":["codex"],"package_type":"tgz","packaged_by":"skforge","packaged_at":"1970-01-01T00:00:00Z","files":["CHANGELOG.md","README.md","SKILL.md","VERSION","checksums.txt","manifest.json","skill.yaml"]}`,
		"checksums.txt": hex.EncodeToString(sum[:]) + "  SKILL.md\n",
	}

	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		content := files[name]
		hdr := &tar.Header{
			Name: name,
			Mode: 0644,
			Size: int64(len(content)),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("Failed to write header: %v", err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatalf("Failed to write content: %v", err)
		}
	}

	tw.Close()
	gzw.Close()

	return buf.Bytes()
}
