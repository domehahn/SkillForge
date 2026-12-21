package registry

import (
	"context"
	"crypto/rand"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/domehahn/sklib/spec"
	"github.com/skillforge/skill-registry/internal/metadata"
	"github.com/skillforge/skill-registry/internal/storage"
	"github.com/skillforge/skill-registry/internal/trust"
	"github.com/skillforge/skill-registry/internal/validation"
)

// compatibleMap converts a spec.Skill's CompatibleWith slice to the agent-compatibility map stored in the DB.
func compatibleMap(s *spec.Skill) map[string]string {
	out := make(map[string]string, len(s.CompatibleWith))
	for _, p := range s.CompatibleWith {
		out[string(p)] = "supported"
	}
	return out
}

// Registry orchestrates skill publishing and retrieval
type Registry struct {
	repo              *metadata.Repository
	storage           storage.Backend
	validator         *validation.Validator
	logger            *slog.Logger
	webhookSigningKey []byte
	now               func() time.Time
	policies          map[string]*trust.NamespacePolicy
	relay             RevocationSink
}

// NewRegistry creates a new registry instance. storage may be either
// *storage.Storage (filesystem, single-node) or *storage.S3Storage
// (S3-compatible, shared across replicas) — anything satisfying
// storage.Backend.
func NewRegistry(repo *metadata.Repository, storage storage.Backend, validator *validation.Validator, logger *slog.Logger) *Registry {
	ephemeralKey := make([]byte, 32)
	if _, err := rand.Read(ephemeralKey); err != nil {
		ephemeralKey = []byte(fmt.Sprintf("ephemeral-%d", time.Now().UnixNano()))
	}
	return &Registry{
		repo:              repo,
		storage:           storage,
		validator:         validator,
		logger:            logger,
		webhookSigningKey: ephemeralKey,
		now:               time.Now,
	}
}

// SetClock overrides the time source used for key expiry and evidence freshness (tests only).
func (r *Registry) SetClock(now func() time.Time) { r.now = now }

// SetWebhookSigningKey configures stable deployment-owned webhook key material.
// When unset, NewRegistry uses a random process-local key suitable only for local development.
func (r *Registry) SetWebhookSigningKey(key string) {
	if key != "" {
		r.webhookSigningKey = []byte(key)
	}
}

func (r *Registry) HasStableWebhookSigningKey() bool {
	return len(r.webhookSigningKey) >= 32
}

// PublishOptions contains options for publishing a skill
type PublishOptions struct {
	Force            bool
	CreatedBy        string
	Source           string
	OverrideMetadata bool
	// ProvenanceEnvelope is an optional DSSE provenance envelope. It is verified
	// against the namespace's registered keys; the version is only "verified"
	// when that succeeds, and the publish is refused when it does not.
	ProvenanceEnvelope *trust.Envelope
}

// Publish publishes a skill package
func (r *Registry) Publish(ctx context.Context, namespace, name, version string, data []byte, packageType string, opts PublishOptions) (*metadata.SkillVersion, error) {
	// Validate name and version
	if err := validation.ValidateSkillName(name); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	if err := validation.ValidateNamespace(namespace); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	if err := validation.ValidatePublishVersion(version); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}

	// Validate package using publish-grade rules. Production publish does not accept SKILL.md-only packages.
	result, err := r.validator.ValidatePackageWithProfile(data, packageType, validation.ProfilePublish)
	if err != nil {
		return nil, fmt.Errorf("validation failed: %w", err)
	}
	if !result.Valid {
		return nil, fmt.Errorf("package validation failed: %s", strings.Join(result.Errors, "; "))
	}
	if result.Metadata == nil {
		return nil, fmt.Errorf("package validation failed: skill.yaml metadata is required")
	}
	if result.Metadata.Name != name {
		return nil, fmt.Errorf("package validation failed: manifest name %q does not match published name %q", result.Metadata.Name, name)
	}
	if result.Metadata.Namespace != "" && result.Metadata.Namespace != namespace {
		return nil, fmt.Errorf("package validation failed: manifest namespace %q does not match published namespace %q", result.Metadata.Namespace, namespace)
	}
	if result.Metadata.Version != version {
		return nil, fmt.Errorf("package validation failed: manifest version %q does not match published version %q", result.Metadata.Version, version)
	}

	// Check if version already exists
	existing, err := r.repo.GetVersion(ctx, namespace, name, version)
	if err != nil {
		return nil, fmt.Errorf("failed to check existing version: %w", err)
	}
	if existing != nil {
		return nil, fmt.Errorf("version %s already exists; published versions are immutable", version)
	}

	provRes, err := r.verifyPublishProvenance(ctx, namespace, name, version, data, opts.ProvenanceEnvelope, opts.CreatedBy)
	if err != nil {
		return nil, err
	}
	if err := r.checkPublishPolicy(ctx, namespace, name, version, opts.CreatedBy, provRes); err != nil {
		return nil, err
	}

	// Store package
	digest, err := r.storage.Store(namespace, name, version, data)
	if err != nil {
		return nil, fmt.Errorf("failed to store package: %w", err)
	}
	if digest != digestHex(data) {
		return nil, fmt.Errorf("%w: storage digest does not match uploaded bytes", ErrIntegrity)
	}

	latest, err := r.calculateLatest(ctx, namespace, name, version)
	if err != nil {
		return nil, fmt.Errorf("failed to calculate latest: %w", err)
	}

	// Create or update skill
	skill := &metadata.Skill{
		Name:          name,
		Namespace:     namespace,
		LatestVersion: latest,
		Visibility:    "public",
	}

	if result.Metadata != nil {
		skill.Description = result.Metadata.Description
		skill.Tags = result.Metadata.Tags
		skill.Owners = result.Metadata.Owners
	}

	if err := r.repo.CreateOrUpdateSkill(ctx, skill); err != nil {
		return nil, fmt.Errorf("failed to create skill: %w", err)
	}

	// Create version
	skillVersion := &metadata.SkillVersion{
		SkillID:          skill.ID,
		Name:             name,
		Namespace:        namespace,
		Version:          version,
		Description:      skill.Description,
		DigestSHA256:     digest,
		PackageType:      packageType,
		SizeBytes:        int64(len(data)),
		CreatedAt:        time.Now(),
		CreatedBy:        opts.CreatedBy,
		EntrypointPath:   "SKILL.md",
		Manifest:         metadata.SkillManifestFromSpec(result.Metadata),
		ValidationStatus: "valid",
		SignatureStatus:  trust.SigUnsigned,
		Source:           "local",
	}
	if provRes != nil {
		skillVersion.SignatureStatus = trust.SigVerified
		skillVersion.Trust = versionTrustFrom(provRes, r.now(), opts.ProvenanceEnvelope)
		skillVersion.Provenance = &metadata.Provenance{SourceRepository: provRes.SourceRepository, SourceCommit: provRes.SourceCommit,
			BuilderIdentity: provRes.Builder, BuildTimestamp: provRes.BuiltAt, PackageDigest: digest}
	}

	if opts.Source != "" {
		skillVersion.Source = opts.Source
	}

	if result.Metadata != nil {
		skillVersion.EntrypointPath = result.Metadata.Entrypoint
		skillVersion.AgentCompatibility = compatibleMap(result.Metadata)
	}

	if err := r.repo.CreateVersion(ctx, skillVersion); err != nil {
		return nil, fmt.Errorf("failed to create version: %w", err)
	}
	// "latest" stays a hint (skills.latest_version, updated by CreateOrUpdateSkill); no dist-tag moves at publish.
	if err := r.mirrorSkillArtifact(ctx, skill, skillVersion, opts.CreatedBy); err != nil {
		return nil, fmt.Errorf("failed to mirror skill artifact: %w", err)
	}

	// Log audit entry
	auditLog := &metadata.AuditLog{
		Action:    "publish",
		Namespace: namespace,
		Name:      name,
		Version:   version,
		Actor:     opts.CreatedBy,
		Success:   true,
	}
	r.repo.LogAudit(ctx, auditLog)

	r.logger.Info("skill published",
		"namespace", namespace,
		"name", name,
		"version", version,
		"digest", digest,
	)

	r.deliverWebhookEvent(ctx, namespace, "skill.published", map[string]interface{}{
		"namespace": namespace, "name": name, "version": version, "digest": digest,
	})

	return skillVersion, nil
}

// Metrics returns a snapshot of registry-wide counters.
func (r *Registry) Metrics(ctx context.Context) (*metadata.MetricsSnapshot, error) {
	return r.repo.GetMetricsSnapshot(ctx)
}

// Ping checks that the underlying database is reachable.
func (r *Registry) Ping(ctx context.Context) error {
	return r.repo.Ping(ctx)
}

// StoragePing checks that the storage backend is reachable.
func (r *Registry) StoragePing(ctx context.Context) error {
	if r.storage == nil {
		return fmt.Errorf("storage backend is nil")
	}
	return r.storage.Ping(ctx)
}

func (r *Registry) calculateLatest(ctx context.Context, namespace, name, candidate string) (string, error) {
	skill, err := r.repo.GetSkill(ctx, namespace, name)
	if err != nil || skill == nil {
		return metadata.HighestStable([]string{candidate}), err
	}
	versions, err := r.repo.ListVersions(ctx, skill.ID)
	if err != nil {
		return "", err
	}
	return metadata.HighestStable(append([]string{candidate}, versionsToStrings(versions)...)), nil
}

func versionsToStrings(versions []metadata.SkillVersion) []string {
	out := make([]string, 0, len(versions))
	for _, v := range versions {
		if !v.Yanked {
			out = append(out, v.Version)
		}
	}
	return out
}

func (r *Registry) mirrorSkillArtifact(ctx context.Context, skill *metadata.Skill, version *metadata.SkillVersion, actor string) error {
	artifact := &metadata.Artifact{
		Kind: metadata.ArtifactKindSkill, Namespace: skill.Namespace, Name: skill.Name,
		Description: skill.Description, LatestVersion: skill.LatestVersion, Visibility: skill.Visibility,
		Tags: skill.Tags, Owners: skill.Owners,
	}
	if err := r.repo.CreateArtifact(ctx, artifact); err != nil {
		return err
	}
	if existing, err := r.repo.GetArtifactVersion(ctx, artifact.Kind, artifact.Namespace, artifact.Name, version.Version); err != nil {
		return err
	} else if existing == nil {
		manifest := &metadata.ArtifactManifest{
			APIVersion: "skillforge.dev/v1", Kind: metadata.ArtifactKindSkill,
			Metadata: metadata.ArtifactMetadata{
				Namespace: skill.Namespace, Name: skill.Name, Version: version.Version,
				Description: skill.Description, Visibility: skill.Visibility, Tags: skill.Tags, Owners: skill.Owners,
			},
			Spec: metadata.ArtifactSpec{Entrypoint: version.EntrypointPath},
		}
		artifactVersion := &metadata.ArtifactVersion{
			ArtifactID: artifact.ID, Kind: artifact.Kind, Namespace: artifact.Namespace, Name: artifact.Name,
			Version: version.Version, DigestSHA256: version.DigestSHA256, PackageType: version.PackageType,
			SizeBytes: version.SizeBytes, Entrypoint: version.EntrypointPath, Manifest: manifest,
			Lockfile: &metadata.ArtifactLockfile{APIVersion: "skillforge.dev/v1", Root: "skill/" + skill.Namespace + "/" + skill.Name + "@" + version.Version, CreatedAt: time.Now()},
			OCIDescriptor: &metadata.OCIDescriptor{
				MediaType: "application/vnd.skillforge.artifact.manifest.v1+json", Digest: "sha256:" + version.DigestSHA256,
				Size: version.SizeBytes, ArtifactType: "application/vnd.skillforge.skill.v1",
			},
			SignatureStatus: version.SignatureStatus, ScanStatus: trust.ScanPending, Trust: version.Trust, ValidationStatus: version.ValidationStatus,
			Source: version.Source, CreatedBy: actor,
		}
		if err := r.repo.CreateArtifactVersion(ctx, artifactVersion); err != nil {
			return err
		}
	}
	return nil
}

// GetSkill retrieves a skill with its versions
func (r *Registry) GetSkill(ctx context.Context, namespace, name string) (*metadata.Skill, []metadata.SkillVersion, error) {
	skill, err := r.repo.GetSkill(ctx, namespace, name)
	if err != nil {
		return nil, nil, err
	}
	if skill == nil {
		return nil, nil, fmt.Errorf("skill not found")
	}

	versions, err := r.repo.ListVersions(ctx, skill.ID)
	if err != nil {
		return nil, nil, err
	}

	skill.Downloads, _ = r.repo.DownloadCount(ctx, namespace, name, "")
	for i := range versions {
		versions[i].Downloads, _ = r.repo.DownloadCount(ctx, namespace, name, versions[i].Version)
	}
	return skill, versions, nil
}

// WithdrawnReason says why a version must not be served to consumers any more (yanked, signer revoked, failed scan), or "" when it is servable. The
// scan status is read from the artifact record; when it cannot be read the version is treated as not servable (fail closed).
func (r *Registry) WithdrawnReason(ctx context.Context, namespace, name string, v metadata.SkillVersion) string {
	scan := trust.ScanPending
	av, err := r.repo.GetArtifactVersion(ctx, metadata.ArtifactKindSkill, namespace, name, v.Version)
	if err != nil {
		return "trust state of this version cannot be read"
	}
	if av != nil {
		scan = av.ScanStatus
	}
	return withdrawnReason(v.SignatureStatus, scan, v.Yanked)
}

// GetVersion retrieves a specific version
func (r *Registry) GetVersion(ctx context.Context, namespace, name, version string) (*metadata.SkillVersion, error) {
	skillVersion, err := r.repo.GetVersion(ctx, namespace, name, version)
	if err != nil {
		return nil, err
	}
	if skillVersion == nil {
		tags, tagErr := r.repo.ListDistTags(ctx, namespace, name)
		if tagErr != nil {
			return nil, tagErr
		}
		if taggedVersion, ok := tags[version]; ok {
			skillVersion, err = r.repo.GetVersion(ctx, namespace, name, taggedVersion)
			if err != nil {
				return nil, err
			}
		}
	}
	if skillVersion == nil {
		return nil, fmt.Errorf("version not found")
	}

	return skillVersion, nil
}

// Download retrieves package data for a version
func (r *Registry) Download(ctx context.Context, namespace, name, version string) ([]byte, *metadata.SkillVersion, error) {
	return r.download(ctx, namespace, name, version, false, "")
}

// DownloadForensic serves yanked or rejected versions to an administrator and audits the access.
func (r *Registry) DownloadForensic(ctx context.Context, namespace, name, version, actor string) ([]byte, *metadata.SkillVersion, error) {
	return r.download(ctx, namespace, name, version, true, actor)
}

func (r *Registry) download(ctx context.Context, namespace, name, version string, forensic bool, actor string) ([]byte, *metadata.SkillVersion, error) {
	skillVersion, err := r.GetVersion(ctx, namespace, name, version)
	if err != nil {
		return nil, nil, err
	}
	if !forensic && skillVersion.Version != version {
		// A floating tag may only hand out a version that is verified and carries an accepted evidence reference.
		av, avErr := r.repo.GetArtifactVersion(ctx, metadata.ArtifactKindSkill, namespace, name, skillVersion.Version)
		if avErr != nil {
			return nil, nil, avErr
		}
		if av == nil {
			return nil, nil, fmt.Errorf("%w: tag %q points to a version without a trust record", ErrNotEligible, version)
		}
		if _, err := r.requireEligible(ctx, av); err != nil {
			return nil, nil, err
		}
	}
	if !forensic {
		scan := trust.ScanPending
		if av, avErr := r.repo.GetArtifactVersion(ctx, metadata.ArtifactKindSkill, namespace, name, skillVersion.Version); avErr == nil && av != nil {
			scan = av.ScanStatus
		}
		if reason := withdrawnReason(skillVersion.SignatureStatus, scan, skillVersion.Yanked); reason != "" {
			return nil, nil, fmt.Errorf("%w: %s", ErrWithdrawn, reason)
		}
	}

	data, err := r.storage.Retrieve(skillVersion.DigestSHA256)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to retrieve package: %w", err)
	}
	if digestHex(data) != skillVersion.DigestSHA256 {
		_ = r.repo.LogAudit(ctx, &metadata.AuditLog{Action: "download.integrity_failure", Namespace: namespace, Name: name, Version: skillVersion.Version, Success: false, Message: "stored bytes do not match recorded digest"})
		return nil, nil, fmt.Errorf("%w: stored bytes do not match recorded digest", ErrIntegrity)
	}
	if forensic {
		_ = r.repo.LogAudit(ctx, &metadata.AuditLog{Action: "download.forensic", Namespace: namespace, Name: name, Version: skillVersion.Version, Actor: actor, Success: true})
	}

	if err := r.repo.IncrementDownload(ctx, namespace, name, skillVersion.Version); err != nil {
		r.logger.Warn("failed to record download", "error", err)
	}
	return data, skillVersion, nil
}

// ListSkills lists skills with filters
func (r *Registry) ListSkills(ctx context.Context, filters map[string]interface{}, limit, offset int) (*metadata.SkillList, error) {
	list, err := r.repo.ListSkills(ctx, filters, limit, offset)
	if err != nil {
		return nil, err
	}
	for i := range list.Skills {
		list.Skills[i].Downloads, _ = r.repo.DownloadCount(ctx, list.Skills[i].Namespace, list.Skills[i].Name, "")
	}
	return list, nil
}

func (r *Registry) ListDistTags(ctx context.Context, namespace, name string) (map[string]string, error) {
	return r.repo.ListDistTags(ctx, namespace, name)
}

func (r *Registry) SetDistTag(ctx context.Context, namespace, name, tag, version, actor string) error {
	if err := validation.ValidateNamespace(namespace); err != nil {
		return err
	}
	if err := validation.ValidateSkillName(name); err != nil {
		return err
	}
	if err := validation.ValidateDistTag(tag); err != nil {
		return err
	}
	if err := validation.ValidateVersion(version); err != nil {
		return err
	}
	if err := refuseLatestPreRelease(tag, version); err != nil {
		return err
	}
	av, err := r.repo.GetArtifactVersion(ctx, metadata.ArtifactKindSkill, namespace, name, version)
	if err != nil {
		return err
	}
	if av == nil {
		return fmt.Errorf("version not found")
	}
	if err := r.RefuseSelfPromotion(ctx, "dist-tag", metadata.ArtifactKindSkill, namespace, name, version, av.CreatedBy, actor); err != nil {
		return err
	}
	if av.SignatureStatus != trust.SigVerified {
		return fmt.Errorf("tagging requires a server-verified signature (status is %q)", av.SignatureStatus)
	}
	if err := r.requireCurrentScanPass(av); err != nil {
		return err
	}
	evidence, err := r.requireEligible(ctx, av)
	if err != nil {
		return err
	}
	if err := r.repo.SetDistTag(ctx, namespace, name, tag, version, actor); err != nil {
		return err
	}
	if artifact, err := r.repo.GetArtifact(ctx, metadata.ArtifactKindSkill, namespace, name); err == nil && artifact != nil {
		if err := r.repo.SetArtifactDistTagWithEvidence(ctx, artifact.ID, tag, version, actor, evidence.Digest); err != nil {
			return err
		}
	}
	if err := r.repo.RecordPromotion(ctx, &metadata.Promotion{Kind: metadata.ArtifactKindSkill, Namespace: namespace, Name: name, Version: version, Channel: tag, Actor: actor, EvidenceDigest: evidence.Digest}); err != nil {
		return err
	}
	return r.repo.LogAudit(ctx, &metadata.AuditLog{
		Action: "dist-tag", Namespace: namespace, Name: name, Version: version,
		Actor: actor, Success: true, Message: tag + " evidence=" + evidence.Digest,
	})
}

func (r *Registry) DeprecateVersion(ctx context.Context, namespace, name, version, reason, actor string) error {
	if reason == "" {
		return fmt.Errorf("reason is required")
	}
	if _, err := r.GetVersion(ctx, namespace, name, version); err != nil {
		return err
	}
	if err := r.repo.DeprecateVersion(ctx, namespace, name, version, reason, actor); err != nil {
		return err
	}
	return r.repo.LogAudit(ctx, &metadata.AuditLog{
		Action: "deprecate", Namespace: namespace, Name: name, Version: version,
		Actor: actor, Success: true, Message: reason,
	})
}

func (r *Registry) YankVersion(ctx context.Context, namespace, name, version, reason, actor string) error {
	if reason == "" {
		return fmt.Errorf("reason is required")
	}
	if _, err := r.GetVersion(ctx, namespace, name, version); err != nil {
		return err
	}
	if err := r.repo.YankVersion(ctx, namespace, name, version, reason, actor); err != nil {
		return err
	}
	err := r.repo.LogAudit(ctx, &metadata.AuditLog{
		Action: "yank", Namespace: namespace, Name: name, Version: version,
		Actor: actor, Success: true, Message: reason,
	})
	r.relayAfter(ctx, actor)
	return err
}

func (r *Registry) UnyankVersion(ctx context.Context, namespace, name, version, actor string) error {
	sv, err := r.GetVersion(ctx, namespace, name, version)
	if err != nil {
		return err
	}
	// Re-exposing a withdrawn version is a promotion decision: never by the identity that published it.
	if err := r.RefuseSelfPromotion(ctx, "unyank", metadata.ArtifactKindSkill, namespace, name, sv.Version, sv.CreatedBy, actor); err != nil {
		return err
	}
	if err := r.repo.UnyankVersion(ctx, namespace, name, version, actor); err != nil {
		return err
	}
	return r.repo.LogAudit(ctx, &metadata.AuditLog{
		Action: "unyank", Namespace: namespace, Name: name, Version: version,
		Actor: actor, Success: true,
	})
}

// DeleteVersion soft-deletes a version
func (r *Registry) DeleteVersion(ctx context.Context, namespace, name, version string, actor string) error {
	if err := r.repo.DeleteVersion(ctx, namespace, name, version); err != nil {
		return err
	}

	// Log audit entry
	auditLog := &metadata.AuditLog{
		Action:    "delete",
		Namespace: namespace,
		Name:      name,
		Version:   version,
		Actor:     actor,
		Success:   true,
	}
	r.repo.LogAudit(ctx, auditLog)

	r.logger.Info("skill version deleted",
		"namespace", namespace,
		"name", name,
		"version", version,
		"actor", actor,
	)

	return nil
}

// Validate validates a package without publishing
func (r *Registry) Validate(ctx context.Context, data []byte, packageType string) (*validation.ValidationResult, error) {
	return r.validator.ValidatePackage(data, packageType)
}
