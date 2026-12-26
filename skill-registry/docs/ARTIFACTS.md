# SkillForge Artifacts

SkillForge stores reusable agent ecosystem components as immutable, versioned artifacts.

Supported kinds:

- `skill`
- `agent`
- `flow`
- `prompt`
- `tool`
- `bundle`
- `mcp`
- `instructions`
- `hook`
- `plugin`
- `policy`
- `container`
- `model-runtime`
- `model-profile`

Executable artifact kinds use `skillforge.dev/v2`. Publishing stores and
validates artifacts but does not execute them. Runtime activation uses an
audited desired-state workflow; a separate controller owns reconciliation.
Container images must be digest-pinned. Credentials belong in secret
references, not literal manifest environment values.

## Hook packages (`kind: hook`)

A hook is its own artifact kind, not a skill with a different name
(skillspec decision D3, `docs/artifact-kinds.md` there).

- A package whose `skill.yaml` declares `kind: hook` is accepted only on the
  hook route (`/api/v1/artifacts/hook/{namespace}/{name}/versions/{version}`).
  The skill routes, `skforge validate` and `skforge package` refuse it
  (`NOT_A_SKILL`). A package that declares `kind: skill` is refused on the
  hook route. The kind is read strictly: two contract files that disagree, an
  unknown kind, a `hook:` block without `kind: hook` or a manifest that cannot
  be read unambiguously are refused (`INVALID_KIND`); nothing is guessed.
- The hook contract (`hook.events`, `hook.input_contracts`,
  `hook.output_contract`, `hook.command`, `hook.timeout_seconds`) is validated
  at publish. `hook.command[0]` must be a regular file inside the package.
  Without an `artifact.yaml` the registry derives the v2 hook manifest from
  the contract; with one, `spec.hook` must not contradict the contract.
- Signed security evidence is bound to the kind: evidence whose
  `subject.artifact_type` is `hook-package` is accepted only for a hook
  version, and a hook version accepts nothing else. Skill versions keep
  accepting `skill-package`, `compiled-skill` and an absent type. All other
  evidence checks (digest, tree digest, signer, freshness, completeness) are
  unchanged and identical for both kinds.

A hook that is published with an `artifact.yaml` only (no `skill.yaml` with
`kind: hook`) is stored as before, but the scanner cannot issue
`hook-package` evidence for it, so it can never be admitted for execution.

## Manifest

Every generic artifact contains an `artifact.yaml`:

```yaml
apiVersion: skillforge.dev/v1
kind: agent
metadata:
  namespace: platform
  name: reviewer
  version: 1.0.0
  visibility: internal
spec:
  entrypoint: AGENT.md
  runtime: openai
  dependencies:
    - kind: skill
      namespace: platform
      name: documentation-review
      version: ^1.0.0
```

Dependencies support exact versions, dist-tags, `^` major-compatible ranges, `~` minor-compatible ranges, and optional dependencies.

Publishing resolves dependencies recursively and stores a digest-pinned lockfile. Cyclic dependencies fail validation.

## CLI

```bash
skforge artifact init agent ./reviewer-agent
skforge artifact publish skill demo/documentation-review@1.0.0 ./examples/hello-skill
skforge artifact publish agent demo/reviewer-agent@1.0.0 ./examples/reviewer-agent
skforge artifact publish flow demo/review-flow@1.0.0 ./examples/review-flow
skforge artifact graph flow demo/review-flow@0.1.0
skforge artifact lock flow demo/review-flow@0.1.0
skforge artifact promote flow demo/review-flow@1.0.0 production
skforge artifact attest flow demo/review-flow@1.0.0 scan sha256:...
skforge artifact install flow demo/review-flow@production ./installed-artifacts
skforge namespace member demo alice owner
skforge webhook add demo https://example.com/hook artifact.published,artifact.promoted
```

## Governance

Namespace memberships use `reader`, `publisher`, `maintainer`, `owner` (a chain) and `promoter` (separate; promotes, approves and activates but cannot publish) roles. Signature status and scan status are derived by the server from verified signed evidence and cannot be set by clients; see [TRUST_MODEL.md](TRUST_MODEL.md). Webhook registrations, promotion history and OCI-compatible descriptors are stored alongside artifact metadata.

Webhook delivery currently emits JSON payloads for `artifact.published` and `artifact.promoted` with an `X-SkillForge-Event` header.

## Local runtimes

An optional local profile starts an OCI registry, Ollama and an
OpenAI-compatible LiteLLM gateway. It downloads no model automatically:

```bash
docker compose --profile local-runtime up -d oci-registry ollama model-gateway
```

The endpoints bind to loopback at ports 5001, 11434 and 4000 by default.
The registry application does not start containers or mount the Docker socket.

## Activation API

`GET /api/v1/activations?namespace=team` lists desired state. Maintainers use
`POST /api/v1/activations/{kind}/{namespace}/{name}/actions` with
`{"action":"install","version":"1.0.0"}`, then `approve`, `activate`,
`disable` or `rollback`. A controller reports observed state to the matching
`/status` endpoint with its current generation; stale reports are rejected.
