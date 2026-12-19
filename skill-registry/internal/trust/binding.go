package trust

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
)

// Members of skil's SecurityEvidenceV1 that are signed (DSSE) but not part of evidence_digest (skil internal/evidence/declaration.go, WP10).
const (
	skillDeclarationSchemaV1 = "skil.skill-declaration/v1"
	skillBOMFormatV1         = "skil.skill-bom/v1"
)

type fileRef struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
}

type skillDeclaration struct {
	Schema    string `json:"schema"`
	Namespace string `json:"namespace,omitempty"`
	License   string `json:"license,omitempty"`
}

type upstream struct {
	Repository string `json:"repository"`
	Commit     string `json:"commit"`
}

type skillBOM struct {
	Format        string    `json:"format"`
	PackageDigest string    `json:"package_digest"`
	TreeDigest    string    `json:"tree_digest,omitempty"`
	Files         []fileRef `json:"files"`
	License       string    `json:"license,omitempty"`
	Upstream      *upstream `json:"upstream,omitempty"`
	BOMDigest     string    `json:"bom_digest"`
}

// NamespacePolicy is the supply-chain policy of one namespace (server configuration, reviewed like code).
type NamespacePolicy struct {
	// Curated namespaces hold imported third-party skills (ADP-E06): every version must be published with verified provenance from one of
	// Sources, and its security evidence must carry a signed skill declaration naming this namespace and a license, and a signed per-skill
	// BOM whose files are exactly the stored tree and whose upstream is the verified provenance.
	Curated bool
	// Sources are the exact provenance source_repository values a curated namespace accepts.
	Sources []string
}

// ProvenanceFacts are the verified facts of a version's provenance.
type ProvenanceFacts struct {
	SourceRepository string
	SourceCommit     string
}

// CheckPublishProvenance applies a namespace policy at publish: a curated namespace refuses an unsigned publish and provenance from a source it
// does not list.
func (p *NamespacePolicy) CheckPublishProvenance(prov *ProvenanceFacts) error {
	if p == nil || !p.Curated {
		return nil
	}
	if prov == nil {
		return errors.New("curated namespace: a publish needs verified provenance (X-SkillForge-Provenance); unsigned versions are refused")
	}
	if !slices.Contains(p.Sources, prov.SourceRepository) {
		return fmt.Errorf("curated namespace: provenance source repository %q is not one of the curated sources", prov.SourceRepository)
	}
	if prov.SourceCommit == "" {
		return errors.New("curated namespace: provenance names no source commit")
	}
	return nil
}

// bindTreeAndDeclaration binds the evidence to what the server stores: the tree digest of the stored archive, the signed BOM to its files, the
// signed declaration to the namespace, and (curated namespaces) the BOM upstream to the verified provenance.
func bindTreeAndDeclaration(ev *securityEvidenceV1, subject EvidenceSubject) error {
	if subject.Tree != nil {
		if ev.Subject.TreeDigest == "" {
			return errors.New("evidence carries no subject.tree_digest; the stored package tree cannot be bound")
		}
		if ev.Subject.TreeDigest != subject.Tree.Digest {
			return fmt.Errorf("evidence subject.tree_digest %s is not the tree of the stored package (%s)", ev.Subject.TreeDigest, subject.Tree.Digest)
		}
	}
	if d := ev.Skill; d != nil {
		if d.Schema != skillDeclarationSchemaV1 {
			return fmt.Errorf("unsupported skill declaration schema %q", d.Schema)
		}
		if d.Namespace != "" && d.Namespace != subject.Namespace {
			return fmt.Errorf("the signed skill declaration names namespace %q, the version is published in %q", d.Namespace, subject.Namespace)
		}
	}
	if b := ev.SBOM; b != nil {
		if err := checkBOM(b, subject); err != nil {
			return err
		}
	}
	pol := subject.Policy
	if pol == nil || !pol.Curated {
		return nil
	}
	switch {
	case subject.Tree == nil:
		return errors.New("curated namespace: the stored package tree could not be read")
	case subject.Provenance == nil:
		return errors.New("curated namespace: evidence is accepted only for a version with verified provenance")
	case ev.Skill == nil || ev.Skill.Namespace != subject.Namespace:
		return errors.New("curated namespace: evidence needs a signed skill declaration naming this namespace")
	case strings.TrimSpace(ev.Skill.License) == "":
		return errors.New("curated namespace: the signed skill declaration names no license")
	case ev.SBOM == nil:
		return errors.New("curated namespace: evidence needs a signed per-skill BOM")
	case ev.SBOM.Upstream == nil || ev.SBOM.Upstream.Repository != subject.Provenance.SourceRepository || ev.SBOM.Upstream.Commit != subject.Provenance.SourceCommit:
		return errors.New("curated namespace: the signed BOM upstream is not the verified provenance source and commit")
	}
	return nil
}

func checkBOM(b *skillBOM, subject EvidenceSubject) error {
	if b.Format != skillBOMFormatV1 {
		return fmt.Errorf("unsupported skill BOM format %q", b.Format)
	}
	if !strings.EqualFold(strings.TrimPrefix(b.PackageDigest, "sha256:"), subject.DigestHex) {
		return errors.New("the signed BOM names another package digest")
	}
	if subject.Tree == nil {
		return nil
	}
	if b.TreeDigest != subject.Tree.Digest {
		return errors.New("the signed BOM tree_digest is not the tree of the stored package")
	}
	want := make([]string, 0, len(subject.Tree.Files))
	for _, f := range subject.Tree.Files {
		sum := sha256.Sum256(f.Data)
		want = append(want, f.Path+"\x00"+hex.EncodeToString(sum[:]))
	}
	got := make([]string, 0, len(b.Files))
	for _, f := range b.Files {
		got = append(got, f.Path+"\x00"+strings.ToLower(f.SHA256))
	}
	sort.Strings(want)
	sort.Strings(got)
	if !slices.Equal(want, got) {
		return errors.New("the signed BOM file list is not exactly the files of the stored package")
	}
	return nil
}
