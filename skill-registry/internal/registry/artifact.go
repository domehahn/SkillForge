package registry

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/domehahn/sklib/spec"
	"github.com/skillforge/skill-registry/internal/metadata"
	"github.com/skillforge/skill-registry/internal/trust"
	"github.com/skillforge/skill-registry/internal/validation"
)

type ArtifactPublishResult struct {
	Artifact *metadata.Artifact        `json:"artifact"`
	Version  *metadata.ArtifactVersion `json:"version"`
	Warnings []string                  `json:"warnings"`
}

// PublishArtifact publishes an unsigned artifact version.
func (r *Registry) PublishArtifact(ctx context.Context, kind, namespace, name, version string, data []byte, packageType, actor string) (*ArtifactPublishResult, error) {
	return r.PublishArtifactWithProvenance(ctx, kind, namespace, name, version, data, packageType, actor, nil)
}

// PublishArtifactWithProvenance publishes an artifact version. A non-nil envelope
// must verify against the namespace's registered keys and bind the digest the
// server computes from data, otherwise the publish is refused and nothing is stored.
func (r *Registry) PublishArtifactWithProvenance(ctx context.Context, kind, namespace, name, version string, data []byte, packageType, actor string, env *trust.Envelope) (*ArtifactPublishResult, error) {
	kind = strings.ToLower(kind)
	if err := validation.ValidateArtifactKind(kind); err != nil {
		return nil, err
	}
	if err := validation.ValidateNamespace(namespace); err != nil {
		return nil, err
	}
	if err := validation.ValidateSkillName(name); err != nil {
		return nil, err
	}
	if err := validation.ValidatePublishVersion(version); err != nil {
		return nil, err
	}
	if existing, err := r.repo.GetArtifactVersion(ctx, kind, namespace, name, version); err != nil {
		return nil, err
	} else if existing != nil {
		return nil, fmt.Errorf("version %s already exists; published versions are immutable", version)
	}

	manifest, warnings, err := r.validator.ValidateArtifactPackage(data, packageType, kind)
	if err != nil {
		return nil, fmt.Errorf("artifact validation failed: %w", err)
	}
	if manifest.Metadata.Name != "" && manifest.Metadata.Name != name {
		return nil, fmt.Errorf("manifest name %q does not match published name %q", manifest.Metadata.Name, name)
	}
	if manifest.Metadata.Namespace != "" && manifest.Metadata.Namespace != namespace {
		return nil, fmt.Errorf("manifest namespace %q does not match published namespace %q", manifest.Metadata.Namespace, namespace)
	}
	if manifest.Metadata.Version != "" && manifest.Metadata.Version != version {
		return nil, fmt.Errorf("manifest version %q does not match published version %q", manifest.Metadata.Version, version)
	}
	manifest.Metadata.Name, manifest.Metadata.Namespace, manifest.Metadata.Version = name, namespace, version

	lockfile, err := r.ResolveDependencies(ctx, manifest.Spec.Dependencies, kind+"/"+namespace+"/"+name+"@"+version)
	if err != nil {
		return nil, fmt.Errorf("dependency resolution failed: %w", err)
	}
	provRes, err := r.verifyPublishProvenance(ctx, namespace, name, version, data, env, actor)
	if err != nil {
		return nil, err
	}
	if err := r.checkPublishPolicy(ctx, namespace, name, version, actor, provRes); err != nil {
		return nil, err
	}
	digest, err := r.storage.StoreArtifact(kind, namespace, name, version, data)
	if err != nil {
		return nil, err
	}
	if digest != digestHex(data) {
		return nil, fmt.Errorf("%w: storage digest does not match uploaded bytes", ErrIntegrity)
	}
	artifact := &metadata.Artifact{
		Kind: kind, Namespace: namespace, Name: name, Description: manifest.Metadata.Description,
		LatestVersion: metadata.HighestStable([]string{version}), Visibility: manifest.Metadata.Visibility, Tags: manifest.Metadata.Tags,
		Owners: manifest.Metadata.Owners,
	}
	if err := r.repo.CreateArtifact(ctx, artifact); err != nil {
		return nil, err
	}
	// Namespace ownership is never claimed implicitly by publishing: an administrator adds members.
	descriptor := &metadata.OCIDescriptor{
		MediaType: "application/vnd.skillforge.artifact.manifest.v1+json",
		Digest:    "sha256:" + digest, Size: int64(len(data)),
		ArtifactType: "application/vnd.skillforge." + kind + ".v1",
		Annotations: map[string]string{
			"org.opencontainers.image.title":   name,
			"org.opencontainers.image.version": version,
			"dev.skillforge.namespace":         namespace,
		},
	}
	artifactVersion := &metadata.ArtifactVersion{
		ArtifactID: artifact.ID, Kind: kind, Namespace: namespace, Name: name, Version: version,
		DigestSHA256: digest, PackageType: packageType, SizeBytes: int64(len(data)),
		Entrypoint: manifest.Spec.Entrypoint, Manifest: manifest, Lockfile: lockfile,
		OCIDescriptor: descriptor, SignatureStatus: trust.SigUnsigned, ScanStatus: trust.ScanPending,
		ValidationStatus: "valid", Source: "local", CreatedBy: actor,
	}
	if provRes != nil {
		artifactVersion.SignatureStatus = trust.SigVerified
		artifactVersion.Trust = versionTrustFrom(provRes, r.now(), env)
	}
	if err := r.repo.CreateArtifactVersion(ctx, artifactVersion); err != nil {
		return nil, err
	}
	// No dist-tag moves at publish: "latest" is only a hint (artifacts.latest_version), floating
	// tags are written solely by promotion, which demands a verified signature and accepted evidence.
	_ = r.repo.LogAudit(ctx, &metadata.AuditLog{Action: "artifact.publish", Namespace: namespace, Name: name, Version: version, Actor: actor, Success: true, Message: kind})
	r.deliverWebhookEvent(ctx, namespace, "artifact.published", map[string]interface{}{"artifact": artifact, "version": artifactVersion})
	if members, err := r.repo.ListNamespaceMembers(ctx, namespace); err == nil {
		for _, m := range members {
			if m.Username == actor {
				continue
			}
			_ = r.repo.AddNotification(ctx, &metadata.Notification{
				Username: m.Username,
				Type:     "publish",
				Message:  fmt.Sprintf("%s published %s/%s@%s", actor, namespace, name, version),
				Link:     "/artifacts/" + kind + "/" + namespace + "/" + name,
			})
		}
	}
	return &ArtifactPublishResult{Artifact: artifact, Version: artifactVersion, Warnings: warnings}, nil
}

func (r *Registry) ListArtifacts(ctx context.Context, kind, query, namespace, sort string, limit, offset int, verified bool) ([]metadata.Artifact, int, error) {
	if kind != "" {
		if err := validation.ValidateArtifactKind(kind); err != nil {
			return nil, 0, err
		}
	}
	return r.repo.ListArtifacts(ctx, kind, query, namespace, sort, limit, offset, verified)
}

// KindFacets returns per-kind artifact counts for a query.
func (r *Registry) KindFacets(ctx context.Context, query string) (map[string]int, error) {
	return r.repo.KindFacets(ctx, query)
}

// NamespaceStats returns summary stats for a namespace.
func (r *Registry) NamespaceStats(ctx context.Context, namespace string) (int, int64, error) {
	return r.repo.NamespaceStats(ctx, namespace)
}

func (r *Registry) GetArtifact(ctx context.Context, kind, namespace, name string) (*metadata.Artifact, []metadata.ArtifactVersion, map[string]string, error) {
	artifact, err := r.repo.GetArtifact(ctx, kind, namespace, name)
	if err != nil || artifact == nil {
		return artifact, nil, nil, err
	}
	versions, err := r.repo.ListArtifactVersions(ctx, artifact.ID)
	if err != nil {
		return nil, nil, nil, err
	}
	tags, err := r.repo.ListArtifactDistTags(ctx, artifact.ID)
	return artifact, versions, tags, err
}

func (r *Registry) ResolveArtifactVersion(ctx context.Context, kind, namespace, name, ref string) (*metadata.ArtifactVersion, error) {
	if version, err := r.repo.GetArtifactVersion(ctx, kind, namespace, name, ref); err != nil {
		return nil, err
	} else if version != nil {
		return version, nil
	}
	artifact, err := r.repo.GetArtifact(ctx, kind, namespace, name)
	if err != nil || artifact == nil {
		return nil, fmt.Errorf("artifact not found")
	}
	tags, err := r.repo.ListArtifactDistTags(ctx, artifact.ID)
	if err != nil {
		return nil, err
	}
	if version, ok := tags[ref]; ok {
		return r.repo.GetArtifactVersion(ctx, kind, namespace, name, version)
	}
	versions, err := r.repo.ListArtifactVersions(ctx, artifact.ID)
	if err != nil {
		return nil, err
	}
	sort.Slice(versions, func(i, j int) bool {
		cmp, _ := spec.CompareVersionsSafe(versions[i].Version, versions[j].Version)
		return cmp > 0
	})
	for i := range versions {
		if semverMatches(versions[i].Version, ref) {
			return &versions[i], nil
		}
	}
	return nil, fmt.Errorf("artifact version or tag not found")
}

func (r *Registry) DownloadArtifact(ctx context.Context, kind, namespace, name, ref string) ([]byte, *metadata.ArtifactVersion, error) {
	return r.downloadArtifact(ctx, kind, namespace, name, ref, false)
}

// DownloadArtifactForensic serves a version even if it is yanked or rejected.
// Callers must have verified an administrator and must audit the access.
func (r *Registry) DownloadArtifactForensic(ctx context.Context, kind, namespace, name, ref, actor string) ([]byte, *metadata.ArtifactVersion, error) {
	data, v, err := r.downloadArtifact(ctx, kind, namespace, name, ref, true)
	if err == nil {
		_ = r.repo.LogAudit(ctx, &metadata.AuditLog{Action: "download.forensic", Namespace: namespace, Name: name, Version: v.Version, Actor: actor, Success: true, Message: kind})
	}
	return data, v, err
}

func (r *Registry) downloadArtifact(ctx context.Context, kind, namespace, name, ref string, forensic bool) ([]byte, *metadata.ArtifactVersion, error) {
	version, err := r.ResolveArtifactVersion(ctx, kind, namespace, name, ref)
	if err != nil {
		return nil, nil, err
	}
	if version == nil {
		return nil, nil, fmt.Errorf("artifact version or tag not found")
	}
	// A floating reference (tag, range, "latest") is a hint: it may only hand out a version that is verified
	// and carries an accepted evidence reference. An explicit version keeps the existing withdrawal rules.
	if !forensic && ref != version.Version {
		if _, err := r.requireEligible(ctx, version); err != nil {
			return nil, nil, err
		}
	}
	if !forensic {
		yanked := false
		if version.Kind == metadata.ArtifactKindSkill {
			if sv, svErr := r.repo.GetVersion(ctx, version.Namespace, version.Name, version.Version); svErr == nil && sv != nil {
				yanked = sv.Yanked
			}
		}
		if reason := withdrawnReason(version.SignatureStatus, version.ScanStatus, yanked); reason != "" {
			return nil, nil, fmt.Errorf("%w: %s", ErrWithdrawn, reason)
		}
	}
	data, err := r.storage.Retrieve(version.DigestSHA256)
	if err != nil {
		return nil, nil, err
	}
	if digestHex(data) != version.DigestSHA256 {
		_ = r.repo.LogAudit(ctx, &metadata.AuditLog{Action: "download.integrity_failure", Namespace: namespace, Name: name, Version: version.Version, Success: false, Message: "stored bytes do not match recorded digest"})
		return nil, nil, fmt.Errorf("%w: stored bytes do not match recorded digest", ErrIntegrity)
	}
	_ = r.repo.IncrementArtifactDownload(ctx, version.ArtifactID, version.Version)
	return data, version, nil
}

func (r *Registry) DeleteArtifactVersion(ctx context.Context, kind, namespace, name, version, actor string) error {
	if err := validation.ValidateArtifactKind(kind); err != nil {
		return err
	}
	if err := r.repo.DeleteArtifactVersion(ctx, kind, namespace, name, version); err != nil {
		return err
	}
	return r.repo.LogAudit(ctx, &metadata.AuditLog{
		Action: "artifact.delete", Namespace: namespace, Name: name, Version: version,
		Actor: actor, Success: true, Message: kind,
	})
}

func (r *Registry) PromoteArtifact(ctx context.Context, kind, namespace, name, version, channel, actor string) error {
	if err := validation.ValidateDistTag(channel); err != nil {
		return err
	}
	if err := refuseLatestPreRelease(channel, version); err != nil {
		return err
	}
	artifact, err := r.repo.GetArtifact(ctx, kind, namespace, name)
	if err != nil || artifact == nil {
		return fmt.Errorf("artifact not found")
	}
	v, err := r.repo.GetArtifactVersion(ctx, kind, namespace, name, version)
	if err != nil {
		return err
	}
	if v == nil {
		return fmt.Errorf("artifact version not found")
	}
	if err := r.RefuseSelfPromotion(ctx, "promote", kind, namespace, name, version, v.CreatedBy, actor); err != nil {
		return err
	}
	if v.SignatureStatus != trust.SigVerified {
		return fmt.Errorf("promotion requires a server-verified signature (status is %q)", v.SignatureStatus)
	}
	if err := r.requireCurrentScanPass(v); err != nil {
		return err
	}
	evidence, err := r.requireEligible(ctx, v)
	if err != nil {
		return err
	}
	if err := r.repo.SetArtifactDistTagWithEvidence(ctx, artifact.ID, channel, version, actor, evidence.Digest); err != nil {
		return err
	}
	promotion := &metadata.Promotion{Kind: kind, Namespace: namespace, Name: name, Version: version, Channel: channel, Actor: actor, EvidenceDigest: evidence.Digest}
	if err := r.repo.RecordPromotion(ctx, promotion); err != nil {
		return err
	}
	_ = r.repo.LogAudit(ctx, &metadata.AuditLog{Action: "artifact.promote", Namespace: namespace, Name: name, Version: version, Actor: actor, Success: true,
		Message: fmt.Sprintf("%s channel=%s evidence=%s signer=%s", kind, channel, evidence.Digest, evidence.SignerKeyID)})
	r.deliverWebhookEvent(ctx, namespace, "artifact.promoted", promotion)
	return nil
}

// requireCurrentScanPass demands server-derived scan status "passed" backed by unexpired evidence.
func (r *Registry) requireCurrentScanPass(v *metadata.ArtifactVersion) error {
	if v.ScanStatus != trust.ScanPassed {
		return fmt.Errorf("a passed scan from verified evidence is required (scan status is %q)", v.ScanStatus)
	}
	if v.Trust == nil || v.Trust.ScanExpiresAt == nil || !r.now().Before(*v.Trust.ScanExpiresAt) {
		return fmt.Errorf("scan evidence has expired or is missing; submit fresh signed evidence")
	}
	return nil
}

// CreateArtifactAttestation stores an informational, UNVERIFIED attestation. It
// is flagged verified=false and never changes any version status; signed
// evidence goes through SubmitSignedEvidence.
func (r *Registry) CreateArtifactAttestation(ctx context.Context, kind, namespace, name, version, attestationType, digest, actor string, predicate map[string]interface{}) (*metadata.Attestation, error) {
	artifactVersion, err := r.ResolveArtifactVersion(ctx, kind, namespace, name, version)
	if err != nil {
		return nil, err
	}
	if attestationType == "" {
		return nil, fmt.Errorf("attestation type must not be empty")
	}
	cleanDigest := strings.TrimPrefix(digest, "sha256:")
	if cleanDigest != artifactVersion.DigestSHA256 || len(cleanDigest) != 64 {
		return nil, fmt.Errorf("ATTESTATION_DIGEST_MISMATCH: evidence must reference the published artifact")
	}
	if len(predicate) == 0 {
		return nil, fmt.Errorf("ATTESTATION_INVALID: predicate is required")
	}
	predicateBytes, _ := json.Marshal(predicate)
	if len(predicateBytes) > 1048576 {
		return nil, fmt.Errorf("ATTESTATION_SIZE_EXCEEDED: predicate size must be <= 1MB")
	}
	if attestationType == "scan" {
		subject, ok := predicate["subject"].(map[string]interface{})
		if !ok || strings.TrimPrefix(fmt.Sprintf("%v", subject["sha256"]), "sha256:") != cleanDigest {
			return nil, fmt.Errorf("ATTESTATION_SUBJECT_MISMATCH: predicate does not identify the published artifact")
		}
		if predicate["version"] != float64(1) && predicate["version"] != 1 {
			return nil, fmt.Errorf("ATTESTATION_SCHEMA_UNSUPPORTED: expected version 1")
		}
	}
	attestation := &metadata.Attestation{ArtifactVersionID: artifactVersion.ID, Type: attestationType, Digest: cleanDigest, Predicate: predicate, CreatedBy: actor}
	if err := r.repo.CreateAttestation(ctx, attestation); err != nil {
		return nil, err
	}
	r.deliverWebhookEvent(ctx, namespace, "attestation.added", map[string]interface{}{
		"attestation_id": attestation.ID, "type": attestationType, "digest": digest,
		"kind": kind, "namespace": namespace, "name": name, "version": version, "actor": actor,
	})
	return attestation, nil
}

func (r *Registry) ListArtifactAttestations(ctx context.Context, kind, namespace, name, version string) ([]metadata.Attestation, error) {
	artifactVersion, err := r.ResolveArtifactVersion(ctx, kind, namespace, name, version)
	if err != nil {
		return nil, err
	}
	return r.repo.ListAttestations(ctx, artifactVersion.ID)
}

func (r *Registry) ListPromotions(ctx context.Context, kind, namespace, name string) ([]metadata.Promotion, error) {
	return r.repo.ListPromotions(ctx, kind, namespace, name)
}

func (r *Registry) UpsertNamespaceMember(ctx context.Context, namespace, username, role string) (*metadata.NamespaceMember, error) {
	if err := validation.ValidateNamespace(namespace); err != nil {
		return nil, err
	}
	switch role {
	case "reader", "consumer", "publisher", "promoter", "maintainer", "owner":
	default:
		return nil, fmt.Errorf("role must be reader, consumer, publisher, promoter, maintainer, or owner")
	}
	member := &metadata.NamespaceMember{Namespace: namespace, Username: username, Role: role}
	return member, r.repo.UpsertNamespaceMember(ctx, member)
}

func (r *Registry) ListNamespaceMembers(ctx context.Context, namespace string) ([]metadata.NamespaceMember, error) {
	return r.repo.ListNamespaceMembers(ctx, namespace)
}

func (r *Registry) RemoveNamespaceMember(ctx context.Context, namespace, username string) error {
	return r.repo.RemoveNamespaceMember(ctx, namespace, username)
}

func (r *Registry) AuthorizeNamespace(ctx context.Context, namespace, username, requiredRole string) (bool, error) {
	members, err := r.repo.ListNamespaceMembers(ctx, namespace)
	if err != nil {
		return false, err
	}
	if len(members) == 0 {
		// An unclaimed namespace is readable but nobody may write to it until an
		// administrator adds members; first publisher does not become owner.
		return requiredRole == "reader", nil
	}
	role, err := r.repo.NamespaceRole(ctx, namespace, username)
	if err != nil {
		return false, err
	}
	return RoleAllows(role, requiredRole), nil
}

func (r *Registry) CreateWebhook(ctx context.Context, namespace, url string, events []string) (*metadata.Webhook, error) {
	if err := validation.ValidateNamespace(namespace); err != nil {
		return nil, err
	}
	if !strings.HasPrefix(url, "https://") && !strings.HasPrefix(url, "http://") {
		return nil, fmt.Errorf("webhook URL must use http or https")
	}
	webhook := &metadata.Webhook{Namespace: namespace, URL: url, Events: events}
	return webhook, r.repo.CreateWebhook(ctx, webhook)
}

func (r *Registry) ListWebhooks(ctx context.Context, namespace string) ([]metadata.Webhook, error) {
	return r.repo.ListWebhooks(ctx, namespace)
}

func (r *Registry) deliverWebhookEvent(ctx context.Context, namespace, event string, payload interface{}) {
	if !r.HasStableWebhookSigningKey() {
		r.logger.Warn("webhook delivery skipped: configure SKILL_REGISTRY_WEBHOOK_SIGNING_KEY")
		return
	}
	hooks, err := r.repo.ListWebhooks(ctx, namespace)
	if err != nil {
		r.logger.Warn("failed to list webhooks", "error", err)
		return
	}
	now := time.Now().UTC()
	eventID := fmt.Sprintf("%d-%d", now.UnixNano(), time.Now().Nanosecond())
	eventEnvelope := map[string]interface{}{
		"schema_version": "1.0",
		"event_id":       eventID,
		"event":          event,
		"namespace":      namespace,
		"timestamp":      now.Format(time.RFC3339),
		"payload":        payload,
	}
	body, err := json.Marshal(eventEnvelope)
	if err != nil {
		r.logger.Error("failed to marshal webhook event", "error", err)
		return
	}

	for _, hook := range hooks {
		if !hook.Active || !containsEvent(hook.Events, event) {
			continue
		}
		go func(hook metadata.Webhook) {
			deliveryID := fmt.Sprintf("del-%d-%s", time.Now().UnixNano(), eventID)
			timestampStr := fmt.Sprintf("%d", time.Now().Unix())
			mac := hmac.New(sha256.New, r.webhookSigningKey)
			mac.Write([]byte(timestampStr + "." + string(body)))
			signature := hex.EncodeToString(mac.Sum(nil))

			var respCode int
			var durationMs int64
			var success bool

			for attempt := 1; attempt <= 3; attempt++ {
				startTime := time.Now()
				req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, hook.URL, bytes.NewReader(body))
				if err != nil {
					break
				}
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("X-SkillForge-Event", event)
				req.Header.Set("X-SkillForge-Delivery-ID", deliveryID)
				req.Header.Set("X-SkillForge-Timestamp", timestampStr)
				req.Header.Set("X-SkillForge-Signature", "sha256="+signature)

				client := &http.Client{Timeout: 5 * time.Second}
				resp, err := client.Do(req)
				durationMs = time.Since(startTime).Milliseconds()
				if err == nil {
					respCode = resp.StatusCode
					resp.Body.Close()
					if respCode >= 200 && respCode < 300 {
						success = true
						break
					}
				} else {
					respCode = 0
				}
				time.Sleep(time.Duration(attempt*100) * time.Millisecond)
			}

			_ = r.repo.LogWebhookDelivery(context.Background(), &metadata.WebhookDelivery{
				WebhookID:  hook.ID,
				Namespace:  namespace,
				Event:      event,
				StatusCode: respCode,
				DurationMs: durationMs,
				Success:    success,
			})
		}(hook)
	}
}

func containsEvent(events []string, event string) bool {
	for _, candidate := range events {
		if candidate == "*" || candidate == event {
			return true
		}
	}
	return false
}

func (r *Registry) ResolveDependencies(ctx context.Context, dependencies []metadata.ArtifactDependency, root string) (*metadata.ArtifactLockfile, error) {
	lock := &metadata.ArtifactLockfile{APIVersion: "skillforge.dev/v1", Root: root, CreatedAt: time.Now()}
	seen := map[string]bool{}
	var visit func(metadata.ArtifactDependency, []string) error
	visit = func(dep metadata.ArtifactDependency, path []string) error {
		key := dep.Kind + "/" + dep.Namespace + "/" + dep.Name
		for _, item := range path {
			if item == key {
				return fmt.Errorf("dependency cycle: %s -> %s", strings.Join(path, " -> "), key)
			}
		}
		version, err := r.ResolveArtifactVersion(ctx, dep.Kind, dep.Namespace, dep.Name, dep.Version)
		if err != nil {
			if dep.Optional {
				return nil
			}
			return fmt.Errorf("%s: %w", key, err)
		}
		resolvedKey := key + "@" + version.Version
		if seen[resolvedKey] {
			return nil
		}
		seen[resolvedKey] = true
		lock.Resolved = append(lock.Resolved, metadata.ResolvedArtifact{
			Kind: dep.Kind, Namespace: dep.Namespace, Name: dep.Name,
			Version: version.Version, DigestSHA256: version.DigestSHA256,
		})
		if version.Manifest != nil {
			for _, child := range version.Manifest.Spec.Dependencies {
				if err := visit(child, append(path, key)); err != nil {
					return err
				}
			}
		}
		return nil
	}
	for _, dep := range dependencies {
		if err := visit(dep, nil); err != nil {
			return nil, err
		}
	}
	sort.Slice(lock.Resolved, func(i, j int) bool {
		a, b := lock.Resolved[i], lock.Resolved[j]
		return a.Kind+"/"+a.Namespace+"/"+a.Name < b.Kind+"/"+b.Namespace+"/"+b.Name
	})
	return lock, nil
}

func (r *Registry) ArtifactGraph(ctx context.Context, kind, namespace, name, ref string) (*metadata.ArtifactGraph, error) {
	root, err := r.ResolveArtifactVersion(ctx, kind, namespace, name, ref)
	if err != nil {
		return nil, err
	}
	graph := &metadata.ArtifactGraph{
		Nodes: []metadata.ResolvedArtifact{},
		Edges: []metadata.ArtifactEdge{},
	}
	nodes := map[string]metadata.ResolvedArtifact{}
	edges := map[string]metadata.ArtifactEdge{}
	var walk func(*metadata.ArtifactVersion) error
	walk = func(version *metadata.ArtifactVersion) error {
		from := version.Kind + "/" + version.Namespace + "/" + version.Name + "@" + version.Version
		nodes[from] = metadata.ResolvedArtifact{Kind: version.Kind, Namespace: version.Namespace, Name: version.Name, Version: version.Version, DigestSHA256: version.DigestSHA256}
		if version.Manifest == nil {
			return nil
		}
		for _, dep := range version.Manifest.Spec.Dependencies {
			child, err := r.ResolveArtifactVersion(ctx, dep.Kind, dep.Namespace, dep.Name, dep.Version)
			if err != nil {
				if dep.Optional {
					continue
				}
				return err
			}
			to := child.Kind + "/" + child.Namespace + "/" + child.Name + "@" + child.Version
			edges[from+"->"+to] = metadata.ArtifactEdge{From: from, To: to}
			if _, exists := nodes[to]; !exists {
				if err := walk(child); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := walk(root); err != nil {
		return nil, err
	}
	for _, node := range nodes {
		graph.Nodes = append(graph.Nodes, node)
	}
	for _, edge := range edges {
		graph.Edges = append(graph.Edges, edge)
	}
	return graph, nil
}

func semverParts(version string) [3]int {
	base := strings.SplitN(version, "-", 2)[0]
	parts := strings.Split(base, ".")
	var result [3]int
	for i := 0; i < len(parts) && i < 3; i++ {
		result[i], _ = strconv.Atoi(parts[i])
	}
	return result
}

// semverMatches reports whether version satisfies a floating reference ("", "*", "latest", ^x.y.z, ~x.y.z) or equals an exact one.
// A pre-release is never selected by a floating reference (npm semantics): "", "*" and "latest" never match it, and a range matches it only
// if the range base is itself a pre-release of the same MAJOR.MINOR.PATCH (^1.1.0-rc.1 matches 1.1.0-rc.2, not 1.2.0-rc.1). A pre-release
// is reached by its exact version or by a dist-tag pointing at it, so a consumer of "latest" or "^1" never gets one by accident.
// refuseLatestPreRelease keeps "latest" stable: a pre-release can carry any other channel (next, rc, beta) for the consumers that opt in to it.
func refuseLatestPreRelease(tag, version string) error {
	if tag == "latest" && spec.IsPreRelease(version) {
		return fmt.Errorf("%w: the latest tag never names a pre-release (%s); use another channel such as next", ErrNotEligible, version)
	}
	return nil
}

func semverMatches(version, constraint string) bool {
	if constraint == "" || constraint == "*" || constraint == "latest" {
		return !spec.IsPreRelease(version)
	}
	if strings.HasPrefix(constraint, "^") || strings.HasPrefix(constraint, "~") {
		base := constraint[1:]
		v, b := semverParts(version), semverParts(base)
		cmp, err := spec.CompareVersionsSafe(version, base)
		if err != nil || cmp < 0 {
			return false
		}
		if spec.IsPreRelease(version) && (!spec.IsPreRelease(base) || v != b) {
			return false
		}
		if constraint[0] == '^' {
			return v[0] == b[0]
		}
		return v[0] == b[0] && v[1] == b[1]
	}
	return version == constraint
}

func (r *Registry) UpdateArtifactMeta(ctx context.Context, kind, namespace, name string, description, readme *string, tags []string, visibility *string) error {
	return r.repo.UpdateArtifactMeta(ctx, kind, namespace, name, description, readme, tags, visibility)
}

func (r *Registry) GetNamespaceBio(ctx context.Context, namespace string) string {
	return r.repo.GetNamespaceBio(ctx, namespace)
}

func (r *Registry) SetNamespaceBio(ctx context.Context, namespace, bio string) error {
	return r.repo.SetNamespaceBio(ctx, namespace, bio)
}

func (r *Registry) GetNamespaceVerified(ctx context.Context, namespace string) bool {
	return r.repo.GetNamespaceVerified(ctx, namespace)
}

func (r *Registry) SetNamespaceVerified(ctx context.Context, namespace string, verified bool) error {
	return r.repo.SetNamespaceVerified(ctx, namespace, verified)
}

func (r *Registry) GetDisplayName(ctx context.Context, namespace string) string {
	return r.repo.GetDisplayName(ctx, namespace)
}

func (r *Registry) SetDisplayName(ctx context.Context, namespace, displayName string) error {
	return r.repo.SetDisplayName(ctx, namespace, displayName)
}

func (r *Registry) ListAdminNamespaces(ctx context.Context) ([]metadata.NamespaceInfo, error) {
	return r.repo.ListAdminNamespaces(ctx)
}

func (r *Registry) GetArtifactDownloadTrend(ctx context.Context, kind, namespace, name string, days int) ([]metadata.DayCount, error) {
	a, err := r.repo.GetArtifact(ctx, kind, namespace, name)
	if err != nil || a == nil {
		return nil, err
	}
	return r.repo.GetArtifactDownloadTrend(ctx, a.ID, days)
}

func (r *Registry) SetVersionReleaseNotes(ctx context.Context, kind, namespace, name, version, notes string) error {
	return r.repo.SetVersionReleaseNotes(ctx, kind, namespace, name, version, notes)
}

func (r *Registry) LogWebhookDelivery(ctx context.Context, d *metadata.WebhookDelivery) error {
	return r.repo.LogWebhookDelivery(ctx, d)
}

func (r *Registry) ListWebhookDeliveries(ctx context.Context, webhookID int64) ([]metadata.WebhookDelivery, error) {
	return r.repo.ListWebhookDeliveries(ctx, webhookID)
}

func (r *Registry) DeleteWebhook(ctx context.Context, webhookID int64) error {
	return r.repo.DeleteWebhook(ctx, webhookID)
}

func (r *Registry) GetArtifactUsedBy(ctx context.Context, namespace, name string) ([]metadata.DependentArtifact, error) {
	return r.repo.GetArtifactUsedBy(ctx, namespace, name)
}

func (r *Registry) ListTopPublishers(ctx context.Context, limit int) ([]metadata.PublisherInfo, error) {
	return r.repo.ListTopPublishers(ctx, limit)
}

func (r *Registry) GetPinnedArtifacts(ctx context.Context, namespace string) []string {
	return r.repo.GetPinnedArtifacts(ctx, namespace)
}

func (r *Registry) SetPinnedArtifacts(ctx context.Context, namespace string, pinned []string) error {
	return r.repo.SetPinnedArtifacts(ctx, namespace, pinned)
}

func (r *Registry) AddNotification(ctx context.Context, n *metadata.Notification) error {
	return r.repo.AddNotification(ctx, n)
}

func (r *Registry) GetNotifications(ctx context.Context, username string) ([]metadata.Notification, error) {
	return r.repo.GetNotifications(ctx, username)
}

func (r *Registry) MarkNotificationsRead(ctx context.Context, username string) error {
	return r.repo.MarkNotificationsRead(ctx, username)
}

func (r *Registry) DeleteNotification(ctx context.Context, id int64, username string) error {
	return r.repo.DeleteNotification(ctx, id, username)
}

func (r *Registry) StarArtifact(ctx context.Context, kind, namespace, name, username string) error {
	artifact, err := r.repo.GetArtifact(ctx, kind, namespace, name)
	if err != nil || artifact == nil {
		return fmt.Errorf("artifact not found")
	}
	return r.repo.StarArtifact(ctx, artifact.ID, username)
}

func (r *Registry) UnstarArtifact(ctx context.Context, kind, namespace, name, username string) error {
	artifact, err := r.repo.GetArtifact(ctx, kind, namespace, name)
	if err != nil || artifact == nil {
		return fmt.Errorf("artifact not found")
	}
	return r.repo.UnstarArtifact(ctx, artifact.ID, username)
}

func (r *Registry) GetStarInfo(ctx context.Context, kind, namespace, name, username string) (int64, bool) {
	artifact, err := r.repo.GetArtifact(ctx, kind, namespace, name)
	if err != nil || artifact == nil {
		return 0, false
	}
	count := r.repo.GetStarCount(ctx, artifact.ID)
	starred := username != "" && r.repo.IsStarred(ctx, artifact.ID, username)
	return count, starred
}

func (r *Registry) ListScanResults(ctx context.Context, kind, namespace, name, version string) ([]metadata.ScanResult, error) {
	v, err := r.ResolveArtifactVersion(ctx, kind, namespace, name, version)
	if err != nil {
		return nil, err
	}
	return r.repo.ListScanResults(ctx, v.ID)
}

func (r *Registry) AddScanResult(ctx context.Context, s *metadata.ScanResult) error {
	return r.repo.AddScanResult(ctx, s)
}

func (r *Registry) ClearScanResults(ctx context.Context, kind, namespace, name, version string) error {
	v, err := r.ResolveArtifactVersion(ctx, kind, namespace, name, version)
	if err != nil {
		return err
	}
	return r.repo.ClearScanResults(ctx, v.ID)
}

func (r *Registry) ListComments(ctx context.Context, kind, namespace, name string) ([]metadata.ArtifactComment, error) {
	return r.repo.ListComments(ctx, kind, namespace, name)
}

func (r *Registry) AddComment(ctx context.Context, c *metadata.ArtifactComment) error {
	return r.repo.AddComment(ctx, c)
}

func (r *Registry) UpdateComment(ctx context.Context, id int64, username, body string) error {
	return r.repo.UpdateComment(ctx, id, username, body)
}

func (r *Registry) DeleteComment(ctx context.Context, id int64, username string) error {
	return r.repo.DeleteComment(ctx, id, username)
}

func (r *Registry) CreateCollection(ctx context.Context, c *metadata.Collection) error {
	return r.repo.CreateCollection(ctx, c)
}

func (r *Registry) GetCollection(ctx context.Context, owner, slug string) (*metadata.Collection, error) {
	return r.repo.GetCollection(ctx, owner, slug)
}

func (r *Registry) ListCollections(ctx context.Context, owner string) ([]metadata.Collection, error) {
	return r.repo.ListCollections(ctx, owner)
}

func (r *Registry) UpdateCollection(ctx context.Context, owner, slug, name, description string, artifacts []metadata.CollectionArtifact, visibility string) error {
	return r.repo.UpdateCollection(ctx, owner, slug, name, description, artifacts, visibility)
}

func (r *Registry) DeleteCollection(ctx context.Context, owner, slug string) error {
	return r.repo.DeleteCollection(ctx, owner, slug)
}

func (r *Registry) GetNamespaceInsights(ctx context.Context, namespace string, days int) ([]metadata.ArtifactInsight, error) {
	return r.repo.GetNamespaceInsights(ctx, namespace, days)
}

func (r *Registry) TransferArtifact(ctx context.Context, kind, fromNS, name, toNS string) error {
	return r.repo.TransferArtifact(ctx, kind, fromNS, name, toNS)
}

func (r *Registry) FollowNamespace(ctx context.Context, follower, namespace string) error {
	return r.repo.FollowNamespace(ctx, follower, namespace)
}

func (r *Registry) UnfollowNamespace(ctx context.Context, follower, namespace string) error {
	return r.repo.UnfollowNamespace(ctx, follower, namespace)
}

func (r *Registry) IsFollowing(ctx context.Context, follower, namespace string) bool {
	return r.repo.IsFollowing(ctx, follower, namespace)
}

func (r *Registry) GetFollowerCount(ctx context.Context, namespace string) int64 {
	return r.repo.GetFollowerCount(ctx, namespace)
}

func (r *Registry) GetFollowing(ctx context.Context, follower string) ([]string, error) {
	return r.repo.GetFollowing(ctx, follower)
}

// RoleAllows implements the namespace role model. reader < publisher < maintainer < owner
// form a chain; "promoter" is deliberately outside the chain: it can read and
// promote/approve/activate but cannot publish, and no publishing role can promote.
// "consumer" is the least-privileged machine role (installers, admission clients): it may
// fetch the evidence of a namespace's versions and nothing else, and is not part of the chain.
// Every other role (chain, promoter) also satisfies "consumer".
func RoleAllows(role, required string) bool {
	chain := map[string]int{"reader": 1, "publisher": 2, "maintainer": 3, "owner": 4}
	if role == "consumer" {
		return required == "consumer"
	}
	if required == "consumer" {
		_, ok := chain[role]
		return ok || role == "promoter"
	}
	if role == "promoter" {
		return required == "reader" || required == "promoter"
	}
	if required == "promoter" {
		return false
	}
	have, ok := chain[role]
	need, ok2 := chain[required]
	return ok && ok2 && have >= need
}
