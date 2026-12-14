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

Bodies carrying `signature_status` or `scan_status` are rejected (strict decoding). The
generic `POST .../attestations` predicate store is kept for informational records; they
are flagged `verified:false` and never change a status.

Activation and promotion additionally require that scan evidence has not expired.

## Roles and separation of duties

Roles per namespace: `reader < publisher < maintainer < owner` (a chain) and `promoter`
(outside the chain).

- publish, yank, deprecate, metadata: `publisher`/`maintainer`/`owner` as before (publishing now needs at least `publisher`).
- promote (`POST .../promotions`), dist-tags, `unyank`, activation `approve` and `activate`: only `promoter` (or an administrator). No publishing role implies it, and a `promoter` cannot publish.
- the identity that published a version can never promote, tag, approve or activate it, even if it is an administrator.
- the `promoter` role can only be granted by an administrator.
- an unclaimed namespace (no members) is readable but not writable. Publishing no longer makes the publisher the owner; an administrator adds members. With authentication disabled (development only) publishing roles are open, but promotion, key administration and forensic reads still need an authenticated identity and therefore fail closed.

Promotion and tagging require `signature_status = verified` and a `passed`, unexpired scan.

## Keys

Administrator-only, audited (`key.register`, `key.rotate`, `key.revoke` in the audit log):

- `POST /namespaces/{ns}/keys` register `{public_key (base64 raw Ed25519), usage: provenance|evidence, not_after?, description?}`; the id is `sha256:` + hex sha256 of the raw key, the same as `skil key generate` prints.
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

## Known limits

- Trust anchors are per namespace; there is no global/offline root and no transparency log.
- skil does not emit evidence v1 from its CLI today; the golden evidence fixture was produced with skil's own `internal/evidence` code.
- Dev mode without authentication leaves publish/yank open by design.
- Verification time is the server clock; there is no trusted timestamping of signatures.
