# Trust model: server-verified status, roles, keys

SkillForge never reports a version as `verified`, scan `passed` or activatable
because a client said so. Every positive status is derived by the server from
cryptographic evidence it verified itself.

## Statuses and state machines

| Field | Values | Written by |
| --- | --- | --- |
| `signature_status` | `unsigned`, `verified`, `rejected` | server only |
| `scan_status` | `pending`, `passed`, `failed`, `rejected` | server only |
| trusted key `status` | `active`, `retired`, `revoked` | administrators via key endpoints |

Allowed transitions (everything else is refused and covered by negative tests):

- signature: `unsigned -> verified`, `verified -> rejected` (signer revoked). `rejected` is terminal.
- scan: `pending -> passed|failed`, `passed -> passed` (strictly newer evidence only), `passed -> failed`, `passed -> rejected` (signer revoked). `failed` and `rejected` are terminal; ship a new version instead.
- key: `active -> retired|revoked`, `retired -> revoked`. A key id is registered at most once per namespace and never revived.

A new version always starts `unsigned` / `pending`. The repository refuses to
insert a version that is born `verified` without a verification record, and the
legacy values `signed`, `clean` and any unverifiable `verified`/`passed` found in an
existing database are demoted to `unsigned`/`pending` by migration
`meta_016_server_verified_trust`; they must be re-verified.

## Signature verification

Publish (`PUT /skills/...`, `PUT /artifacts/...`) accepts an optional header
`X-SkillForge-Provenance`: a base64 encoded DSSE envelope as produced by
`skil provenance create` (payload type `application/vnd.in-toto+json`, Ed25519 over the
DSSE PAE). The server

1. computes the sha256 of the uploaded bytes itself (and checks the storage layer stored the same digest),
2. looks up the namespace's registered keys (usage `provenance`, status `active`, not past `not_after`),
3. verifies the signature, then requires the in-toto subject sha256 to equal the digest from step 1,
4. only then stores the version as `verified`, with `signer_key_id`, `signature_verified_at` and the source repository/commit/builder from the signed statement.

An envelope that fails any step aborts the publish with `422 SIGNATURE_REJECTED`
and stores nothing. A publish without an envelope is `unsigned`. The old
`X-SkillForge-Signature` header and `skforge --sign` (an unkeyed sha256) no longer
influence any status; `--sign` now exits with an error. Pass the envelope with
`skforge publish --provenance-file`.

## Attestation endpoint

`PUT /artifacts/{kind}/{ns}/{name}/versions/{version}/attestations` takes a DSSE
envelope, not a status. By payload type:

- `application/vnd.in-toto+json`: provenance, drives `signature_status` (same checks as above).
- `application/vnd.skil.security-evidence.v1+json`: skil security evidence v1, drives `scan_status`. The server checks signature (usage `evidence`), `evidence_digest`, subject digest, name/version if present, `issued_at` not in the future, mandatory `expires_at` (at most 90 days after issue), and derives `passed` only for `PASS`/`CLEAR`/complete/closure `SAFE` evidence with no high or critical findings. `FAIL`/`BLOCK`/high findings derive `failed`. Anything else (WARN, REVIEW, incomplete) is refused.
- `application/vnd.skeval.verified-evaluation.v1+json`: skeval's Verified Evaluation (schema `skeval.verified-evaluation/v1`). The server checks the signature (usage `evaluation`, a key registered for no other usage verifies nothing here), that `verifier_key_id` is the signing key, that `subject.package_digest` is the stored archive and `subject.tree_digest` (and `artifact_digest`, if present) the tree of the stored archive, `verified_at` not in the future and a mandatory, unexpired `expires_at` at most 7 days after `verified_at`. It changes neither `signature_status` nor `scan_status` nor eligibility: it is stored as the version's `evaluation` evidence reference (a newer one supersedes it) and served by digest, so that an installer can forward it to the admission gate. Whether it counts (passed, coverage, harness adapter, model mode, pinned specification) is the gate's policy (skgate `assurance.require_evaluation`), not the registry's.

Bodies carrying `signature_status` or `scan_status` are rejected (strict decoding). The
generic `POST .../attestations` predicate store is kept for informational records; they
are flagged `verified:false` and never change a status.

Activation and promotion additionally require that scan evidence has not expired.

## Roles and separation of duties

Roles per namespace: `reader < publisher < maintainer < owner` (a chain) and `promoter`
(outside the chain).

- publish, yank, deprecate, metadata: `publisher`/`maintainer`/`owner` as before (publishing now needs at least `publisher`).
- promote (`POST .../promotions`), dist-tags, `unyank`, activation `approve` and `activate`: only `promoter` (or an administrator). No publishing role implies it, and a `promoter` cannot publish.
- the identity that published a version can never promote, tag, approve, activate or unyank it, even if it is an administrator or was granted `promoter` after publishing (`403 SELF_PROMOTION_FORBIDDEN`).
- every refused promotion decision (publisher of the version, or missing promoter role) is written to the audit log as `sod.denied` with `success = false`, actor, namespace, name, version and the decision.
- administrator authority (namespace bypass, granting `promoter`, key administration, forensic reads, namespace verification) needs an administrator account **and** a credential with the `admin` scope; a `read`/`write` token or a read-only client certificate of an administrator account acts with its scopes and namespace roles only.
- the `promoter` role can only be granted by an administrator.
- an unclaimed namespace (no members) is readable but not writable. Publishing no longer makes the publisher the owner; an administrator adds members. Authentication is mandatory in every mode (see "Authentication modes"); promotion, key administration, forensic reads and evidence retrieval always need an authenticated identity.
- `consumer` (outside the chain) is the least-privilege machine role for installers and admission clients: it may retrieve the evidence of the namespace's versions (see "Evidence retrieval") and nothing else. Reader, publisher, maintainer, owner and promoter also satisfy it; an unclaimed namespace has no consumers.

Promotion and tagging require `signature_status = verified` and a `passed`, unexpired scan.

## Keys

Administrator-only, audited (`key.register`, `key.rotate`, `key.revoke` in the audit log):

- `POST /namespaces/{ns}/keys` register `{public_key (base64 raw Ed25519), usage: provenance|evidence|evaluation, not_after?, description?}`; the id is `sha256:` + hex sha256 of the raw key, the same as `skil key generate` prints.
- `POST /namespaces/{ns}/keys/rotate` `{key_id, new_public_key}` registers the replacement and retires the old key atomically; earlier verifications remain.
- `POST /namespaces/{ns}/keys/revoke` `{key_id, reason}`: every version the key vouched for becomes `rejected`.
- `GET /namespaces/{ns}/keys` lists public keys and their lifecycle.

## Downloads

Downloads recompute the sha256 of the stored bytes and fail with `500 INTEGRITY_FAILURE`
on mismatch. Yanked versions, versions with a rejected signature and versions with a
failed or rejected scan answer `410 VERSION_WITHDRAWN`. Administrators can pass
`?forensic=true`; those reads are audited as `download.forensic`.

## Immutability

A published `(kind, namespace, name, version)` can never be republished, with or without
`force`; its digest is never rewritten. Status columns only change through the state
machine above using compare-and-swap updates.

## Evidence references (immutable)

Every envelope the server verifies and accepts (provenance at publish or via the attestation endpoint, security
evidence via the attestation endpoint) is stored as an **evidence reference** (`evidence_refs`):

- content-addressed: `digest = sha256:<hex of the exact envelope bytes>`; the bytes are stored verbatim (base64 in the column), never re-serialised;
- bound to exactly one `(kind, namespace, name, version)` and to the package digest the server computed; a deleted and re-published version can never inherit a reference;
- immutable: the table has no update/delete path in code, SQLite triggers abort any rewrite of identity, bytes, signer or time and any delete (the only mutable columns are `status`/`status_reason`, forward only), and the digest is recomputed from the stored bytes on every read (`500 INTEGRITY_FAILURE` if it ever differs; this also catches storage tampering by someone who dropped the triggers);
- never replaced: new evidence for a version creates a **new** reference. The version record (`trust.scan_evidence_ref`, `trust.provenance_ref`) points at the reference the verifier accepted; the previous scan reference becomes `superseded` (bytes untouched, forensics only). Submitting the identical bytes again is an idempotent no-op; submitting an envelope that was accepted before and is now superseded/revoked is refused (`409 EVIDENCE_REPLAY`), so evidence cannot be rolled back. A refresh of `passed` still needs strictly newer `issued_at`.
- revocable by state, not by edit: revoking a key marks every reference it signed `revoked` in the same transaction that rejects the versions it vouched for.

## Evidence retrieval (consumers)

`GET /api/v1/{skills|artifacts/{kind}}/{namespace}/{name}/versions/{version}/evidence/{digest}`

- authenticated token (`read` scope) and the `consumer` capability in that namespace (tenant). Anonymous: 401. Authenticated without role in the namespace, or a consumer of another namespace: 403. The unauthenticated development mode never serves evidence.
- returns exactly the stored envelope bytes (`application/vnd.dsse.envelope.v1+json`) with `X-Evidence-Digest`. The consumer verifies `sha256(body) == digest` and then the DSSE signature against its own trusted evidence keys: SkillForge is transport and policy, not the root of trust.
- `410` for yanked versions, rejected signatures (signer revoked), failed/rejected scans, `revoked` or `superseded` references, and a reference that is not the one the version points at; `404` for unknown versions/digests and digests of another version.
- `?forensic=true` (administrator only) skips the state checks (not the integrity check) and is audited (`evidence.forensic_read`).
- `GET .../versions/{version}/evidence` lists the current references (`current.scan`, `current.provenance`).

## Version resolution (policy, not pointers)

`GET /api/v1/skills/{ns}/{name}/resolve?constraint=...` and `GET /api/v1/artifacts/{kind}/{ns}/{name}/resolve` implement the single policy `verified-evidence`:

- only versions with `signature_status = verified`, `scan_status = passed` on unexpired evidence, an accepted evidence reference bound to the package digest, and not yanked are candidates; the check is re-derived from stored state on every request;
- `latest` (and `*` and an empty constraint) is a hint, not a pointer: the highest eligible version wins. Ranges (`^`, `~`) select the highest eligible version in range;
- an exact version must itself be eligible (`409 VERSION_NOT_ELIGIBLE`); the server never substitutes another version;
- a floating tag (any other name) resolves only if its target is eligible, also when the tag row was edited by hand;
- publishing never moves a dist-tag (`latest` is `artifacts.latest_version`, metadata only); tags are written by promotion/`dist-tags` which demand the promoter role, a verified signature, a passed unexpired scan and an accepted evidence reference; downloads via a floating reference apply the same check; deprecated versions are only a fallback;
- the answer carries `evidence_digest` and `evidence_url` so the consumer fetches exactly the evidence the version was chosen on.

## Verifiable promotion

Promotion (`POST /artifacts/{kind}/{ns}/{name}/promotions`, `PUT /skills/.../dist-tags/{tag}`) needs the promoter role, is refused for the identity that published the version, and records the digest of the evidence reference it was based on in the promotion row and in the tag row (`evidence_digest`), plus an audit entry `artifact.promote` with channel, digest and signer. The promoted state therefore reads: tag -> version -> evidence digest -> envelope bytes.

## Authentication modes

Authentication is mandatory. `skill-registry` refuses to start with `auth.enabled: false` unless the explicit development switch `auth.insecure_loopback_dev: true` (env `SKILL_REGISTRY_AUTH_INSECURE_LOOPBACK_DEV`) is set AND `server.addr` names a loopback host (`127.0.0.1:8080`, `[::1]:8080`, `localhost:8080`; `:8080` is not loopback). The switch is refused in production mode and flagged by `admin production-check`. Defence in depth: in that mode every request must come from a loopback TCP peer without `X-Forwarded-For`/`Forwarded`/`X-Real-Ip`, and the anonymous actor holds only `read`/`write` (it can publish and yank on a developer's own machine; it cannot administer, delete, mint tokens, promote, register keys or read evidence).

CI follows the same rule. The container smoke test and the Playwright E2E job run with real authentication and a per-run bootstrap administrator (`SKILL_REGISTRY_INITIAL_ADMIN_USER`/`_PASSWORD`; the specs read `SKILLFORGE_E2E_ADMIN_USER`/`_PASSWORD`). The smoke test also checks that the unconfigured image, and the dev switch on `0.0.0.0`, refuse to start. Only the cross-repository skpm contract job uses the loopback development switch, because skpm's test starts the binary itself on `127.0.0.1` and publishes anonymously.

## Mutual TLS and scoped registry identities (ADP-E06-R007)

Optional and off by default. `tls.client_auth` makes a verified client certificate the identity of every request:

```yaml
auth: {enabled: true}
tls:
  enabled: true                     # the registry terminates TLS itself
  cert_file: /etc/skillforge/tls/server.pem
  key_file: /etc/skillforge/tls/server.key
  client_auth:
    enabled: true
    ca_file: /etc/skillforge/tls/client-ca.pem   # only these CAs issue client certificates; system roots are never used
    identities:                                    # exact matches only, one matcher per identity
      - {uri_san: "spiffe://adp/ns/adp/sa/skills-reader",    username: adp-reader,    scopes: [read]}
      - {uri_san: "spiffe://adp/ns/adp/sa/skills-publisher", username: adp-publisher, scopes: [read, write]}
      - {uri_san: "spiffe://adp/ns/adp/sa/skills-promoter",  username: adp-promoter,  scopes: [read, write]}
      - {common_name: registry-admin,                       username: admin,         scopes: [read, write, admin, namespace:admin]}
```

- The listener uses `RequireAndVerifyClientCert` with the configured CA pool (TLS 1.2+). A missing certificate, a certificate from another CA, an expired or not yet valid certificate, or one without the `clientAuth` extended key usage fails the TLS handshake.
- A verified certificate must map to exactly one identity whose `username` exists as a registry user, otherwise every request (health, public reads and login included) answers `403`. Namespace roles and the separation of duties apply to that principal exactly as for a token; what it publishes is recorded with its username, so the publisher of a version can never promote it with another certificate of the same principal.
- The certificate's `scopes` bound what it can do (`read` only: no publish; no `admin`: no administrator authority even for an administrator account). A bearer token is optional; it must belong to the same principal (`401` otherwise) and only narrows the scopes (intersection). A token alone never replaces the certificate.
- Configuration is refused at start-up without `tls.enabled` and `auth.enabled`, without a CA bundle that parses, or with empty, wildcard, duplicate or unknown-scope mappings. Env: `SKILL_REGISTRY_TLS_CLIENT_AUTH_ENABLED`, `SKILL_REGISTRY_TLS_CLIENT_CA_FILE`; the identity mapping is configuration file only and is reviewed like code.
- With `client_auth` disabled, bearer authentication is unchanged.
- Limits: no CRL/OCSP checking (revoke a certificate by removing its identity mapping or rotating the client CA, and keep certificates short-lived, e.g. cert-manager/SPIFFE issued); the registry must terminate TLS itself (a TLS-terminating proxy in front defeats it; use TLS passthrough); Kubernetes `httpGet` probes cannot present a client certificate, so use `exec`/`tcpSocket` probes or a probe client certificate mapped to a `read`-only identity; the web UI needs a client certificate in the browser.

## Trust anchors, delegation and key rotation

Model: the trust anchor is the set of public keys an **administrator** registers per namespace (`provenance`, `evidence` and `evaluation` usage, separate keys). There is no transitive delegation: a key vouches for nothing but artifacts of its own namespace, a publisher cannot register keys, and an evidence signing service or CI identity gets trust only by an administrator registering its key. "Delegating" signing to CI therefore means registering the CI key (preferably with `not_after`) and revoking it when the delegation ends. Cross-namespace trust, certificate chains and keyless identities are not implemented.

Rotation: `POST /namespaces/{ns}/keys/rotate {key_id, new_public_key, overlap_hours}` registers the replacement and retires the old key in one transaction. `overlap_hours` (0..720, default 0) keeps the retired key usable for **new** submissions until `now + overlap` (never beyond its own `not_after`) so signers can switch without a flag day; afterwards it verifies nothing new. Everything the old key verified before stays valid and retrievable (retired is not revoked); a retired key can still be revoked, which rejects what it vouched for. A key id is registered once per namespace and never revived. Recommended procedure: register/rotate in, switch the signer, wait for the overlap to elapse, optionally revoke.

## Trusted time and ordering

Time is the SkillForge server's clock (`registry.now`): key `not_after`, evidence `issued_at`/`expires_at` (5 min future skew tolerated), overlap windows and `accepted_at` all use it. Ordering is not left to wall-clock: every reference has a monotonic sequence number (`seq`, the autoincrement id) and `accepted_at` never goes backwards relative to the previously accepted reference, so a clock step cannot make a later acceptance look older; a refresh of `passed` needs strictly newer `issued_at`. Limits: there is no external timestamp authority or transparency log, so SkillForge cannot prove to a third party *when* a signature was made; a compromised or badly skewed server clock can extend or cut validity windows (run NTP/chrony, alert on skew); `issued_at` is chosen by the signer. Replicas share the database, so `seq` is global; their clocks must be synchronised.

## Migration of existing deployments

1. Take a backup (`skill-registry admin backup`).
2. Deploy the new binary. Schema migrations `meta_016` (legacy statuses demoted: `signed`/`clean`/unverifiable `verified`/`passed` become `unsigned`/`pending`) and `meta_017` (evidence references, version pointers, `overlap_until`, promotion/tag `evidence_digest`) run automatically at start-up and are additive.
3. Run `skill-registry admin migrate-trust --dry-run` (or `--db-driver postgres --db-dsn ...`), review the JSON report, then run it without `--dry-run`. It never invents evidence: a `passed` scan without an accepted evidence reference is demoted to `pending`; a `verified` signature without a verification record is demoted to `unsigned`; dist-tags pointing at versions that are not verified with an accepted evidence reference are removed (`latest` tags created by older releases at publish included). The command is idempotent and audited (`trust.migrate.scan_demoted`).
4. Re-attest the affected versions: submit signed evidence (`PUT .../attestations`) for each; they become resolvable again. Until then they are not eligible for resolution, promotion or evidence retrieval, whether or not step 3 was run (eligibility is re-derived at read time).
5. Grant machine identities the `consumer` role in the namespaces they install from; remove anonymous access assumptions. Deployments that ran with `auth.enabled: false` must either enable authentication or set the explicit loopback development switch.
6. Update clients: `GET .../resolve` now applies the `verified-evidence` policy, `latest` is no longer a tag at publish, and floating references (tags, ranges, `latest`) only resolve to eligible versions.

## Web UI

The UI is read-only with respect to trust: it shows `signature_status`, `scan_status` and the evidence reference exactly as the server derived them, and contains no call that sets a status (there never was an attestation write path in the UI). Its only trust-adjacent action is "Promote as latest", which calls the promoter-gated dist-tag endpoint and is refused by the server for versions without a verified signature and accepted evidence. Informational findings (`scan_results`) are labelled as such and never presented as a pass.

## Tree binding, SBOM and curated namespaces (ADP-E06)

The server reads the **tree of the stored package** itself (skillspec tree digest v1, `docs/tree-digest.md`; vendored in
`internal/treedigest` with the shared golden vector `sha256:0dc5d8a2...45c8` and the 86 skillspec vectors). The stored bytes are re-hashed
against the recorded digest first; a package whose tree the spec refuses (links, unsafe paths, case collisions, limits) gets no evidence.

Security evidence is accepted only when:

- `subject.tree_digest` is present and equal to the stored tree (evidence emitted before skil #131, without it, is refused);
- a signed `skill` declaration (`skil.skill-declaration/v1`), if present, names the namespace the version is published in;
- a signed `sbom` (`skil.skill-bom/v1`), if present, names the package digest and the tree digest and lists **exactly** the files of the stored tree with their sha256.

`supply_chain.namespaces.<ns>: {curated: true, sources: [<exact https repository URL>, ...]}` marks a namespace as curated (imported third-party
skills). A curated namespace additionally refuses (both publish paths, audited `publish.policy_refused`) any publish without verified provenance
or with a provenance `source_repository` that is not listed or names no commit, and accepts evidence only with a declaration naming the namespace,
a license, a BOM and a BOM `upstream` equal to the verified provenance repository and commit. The configuration is reviewed like code.

## Revocation relay to the admission gate (ADP-E06)

`supply_chain.revocation_relay: {skgate_url, token_env}` relays every withdrawn version (yanked, signature rejected because its signer was revoked,
scan failed or scan evidence rejected) to skgate as a revocation for every environment (`POST /api/v1/revocations`, digest `sha256:<package
digest>`). The relay runs after each yank, signer revocation and failed scan; a relay failure never undoes the withdrawal, it is audited
(`revocation.relay`, success=false) and `skill-registry admin relay-revocations` reconciles (idempotent: digests the gate already revokes for every
environment without expiry are not posted again). Lifting a gate revocation is a human decision at the gate: an unyank here never lifts it.
The token is a skgate admin token read from the named environment variable; https only (http only on loopback).

## Known limits

- Trust anchors are per namespace and administrator-registered; there is no global/offline root, no delegation chain and no transparency log.
- skil emits evidence v1 (including subject.tree_digest, mirrored in the canonical digest) through `skil evidence emit` (skil #131); SkillForge reads the same envelope, the signed declaration and BOM, but not `checks` and not `bom_digest` (both are covered by the DSSE signature); it trusts the signer key, not the runner.
- A Verified Evaluation (skeval) has no registry transport yet; SkillForge does not store or serve it (skpm reads it from its evidence source).
- The unauthenticated mode exists for loopback development only (see above).
- Time is the server clock (see "Trusted time and ordering"); there is no trusted timestamping of signatures.
- The evidence triggers are SQLite-only; on PostgreSQL immutability rests on the code paths (no UPDATE/DELETE of envelopes exists), the digest re-check on read and database permissions (grant the application role INSERT/SELECT and UPDATE on `status` columns only).
- Evidence expiry is not checked at retrieval (the consumer and skgate check `expires_at`), only for resolution/promotion eligibility.
