package registry

import (
	"context"
	"fmt"

	"github.com/skillforge/skill-registry/internal/metadata"
	"github.com/skillforge/skill-registry/internal/treedigest"
	"github.com/skillforge/skill-registry/internal/trust"
)

// SetNamespacePolicies installs the per-namespace supply-chain policies (server configuration `supply_chain.namespaces`).
func (r *Registry) SetNamespacePolicies(p map[string]trust.NamespacePolicy) {
	r.policies = make(map[string]*trust.NamespacePolicy, len(p))
	for ns, pol := range p {
		pol := pol
		pol.Sources = append([]string(nil), pol.Sources...)
		r.policies[ns] = &pol
	}
}

func (r *Registry) policyFor(namespace string) *trust.NamespacePolicy {
	return r.policies[namespace]
}

func provenanceFacts(res *trust.ProvenanceResult) *trust.ProvenanceFacts {
	if res == nil {
		return nil
	}
	return &trust.ProvenanceFacts{SourceRepository: res.SourceRepository, SourceCommit: res.SourceCommit}
}

// checkPublishPolicy refuses a publish the namespace policy does not allow (curated: verified provenance from a curated source only).
func (r *Registry) checkPublishPolicy(ctx context.Context, namespace, name, version, actor string, prov *trust.ProvenanceResult) error {
	if err := r.policyFor(namespace).CheckPublishProvenance(provenanceFacts(prov)); err != nil {
		_ = r.repo.LogAudit(ctx, &metadata.AuditLog{Action: "publish.policy_refused", Namespace: namespace, Name: name, Version: version, Actor: actor, Success: false, Message: err.Error()})
		return fmt.Errorf("%w: %v", ErrSignatureRejected, err)
	}
	return nil
}

// storedTree reads the tree of the STORED archive of a version (skillspec docs/tree-digest.md). The bytes are re-hashed against the recorded
// digest first; a package whose tree the spec refuses (links, unsafe paths, collisions, ...) yields an error, so no evidence is accepted for it.
func (r *Registry) storedTree(v *metadata.ArtifactVersion) (*treedigest.Tree, error) {
	data, err := r.storage.Retrieve(v.DigestSHA256)
	if err != nil {
		return nil, fmt.Errorf("read stored package: %w", err)
	}
	if digestHex(data) != v.DigestSHA256 {
		return nil, fmt.Errorf("%w: stored bytes do not match recorded digest", ErrIntegrity)
	}
	form, err := treedigest.FormFromName("package." + v.PackageType)
	if err != nil {
		return nil, fmt.Errorf("package type %q: %w", v.PackageType, err)
	}
	tree, err := treedigest.ReadArchive(form, data, treedigest.DefaultLimits())
	if err != nil {
		return nil, fmt.Errorf("stored package tree refused (%s): %w", treedigest.RefusalCode(err), err)
	}
	return tree, nil
}
