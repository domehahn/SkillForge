Fixtures generated from skil 944c32cea63e436d1f024fe4776b950f25ba3ed2 (built from a clean `git archive`, skil not modified):

- `demo-skill.tgz`: `skil package build` of a directory holding skill.yaml, SKILL.md, VERSION, CHANGELOG.md, checksums.txt and an artifact.yaml (kind skill, namespace acme, demo-skill 1.0.0).
- `provenance.json`: `skil provenance create demo-skill.tgz --repository https://github.com/acme/demo --commit 0123456789abcdef0123456789abcdef01234567 --builder ci --signing-key <key from skil key generate>`.
- `evidence-v1.json`: skil `internal/evidence` `NewSecurityEvidenceV1(...).SignDSSE(...)` over the tgz digest with a synthetic clean, complete scan result (skil has no CLI that emits evidence v1). Valid for 24h from 2026-12-14T19:01Z, so tests inject a clock.
- `evidence-tree-v1.json` (+ `evidence-tree-public-key.b64`): produced by the REAL `skil evidence emit` of skil PR #131 (f18e1ef: `package build/sign`, `provenance create`, `eval --runtime isolated`, `evidence emit`), CLEAR/complete, with `subject.tree_digest`. Subject sha256 c5d239a5... (e2e-skill 1.0.0), valid 24h from 2026-12-15T11:42Z.
- `*-public-key.b64`: the matching public keys. Private keys are not committed.
