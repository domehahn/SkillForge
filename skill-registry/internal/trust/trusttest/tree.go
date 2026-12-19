package trusttest

import (
	"github.com/skillforge/skill-registry/internal/treedigest"
)

// Tree reads the skillspec tree (docs/tree-digest.md) of a tgz or zip package the way the server reads a stored package. It panics on a
// package the spec refuses: tests that need a refusal call treedigest directly.
func Tree(pkg []byte) *treedigest.Tree {
	tree, err := treedigest.ReadArchive(treedigest.FormTGZ, pkg, treedigest.DefaultLimits())
	if err != nil {
		var zerr error
		if tree, zerr = treedigest.ReadArchive(treedigest.FormZip, pkg, treedigest.DefaultLimits()); zerr != nil {
			panic("trusttest: package tree refused: " + err.Error() + " / " + zerr.Error())
		}
	}
	return tree
}

// TreeDigest is the skillspec tree digest v1 of pkg ("sha256:<hex>").
func TreeDigest(pkg []byte) string { return Tree(pkg).Digest }

// Declaration builds the signed skil.skill-declaration/v1 member.
func Declaration(namespace, license string) map[string]interface{} {
	d := map[string]interface{}{"schema": "skil.skill-declaration/v1", "namespace": namespace, "license_files": []interface{}{}, "allowed_roles": []string{}}
	if license != "" {
		d["license"] = license
	}
	return d
}

// BOM builds the signed skil.skill-bom/v1 member listing exactly the files of pkg; repo/commit set the upstream (empty: none).
func BOM(pkg []byte, license, repo, commit string) map[string]interface{} {
	tree := Tree(pkg)
	files := make([]map[string]string, 0, len(tree.Files))
	for _, f := range tree.Files {
		files = append(files, map[string]string{"path": f.Path, "sha256": Sha256Hex(f.Data)})
	}
	b := map[string]interface{}{"format": "skil.skill-bom/v1", "package_digest": "sha256:" + Sha256Hex(pkg), "tree_digest": tree.Digest,
		"files": files, "dependencies": []interface{}{}, "bom_digest": "sha256:" + Sha256Hex([]byte("test-bom"))}
	if license != "" {
		b["license"] = license
	}
	if repo != "" {
		b["upstream"] = map[string]string{"repository": repo, "commit": commit}
	}
	return b
}
