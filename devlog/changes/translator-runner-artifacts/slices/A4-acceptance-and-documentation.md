# A4 — Prove all three modes and document the contract

Depends on approved A1, A2 and A3. Read [FEATURE.md](../FEATURE.md) and root `AGENTS.md`.

**Owns:** e2e scenarios and harness assertions, Translator/EDS/SM-facing documentation and user examples. Do not change production behavior to make tests pass. Report such mismatches to the owning slice.

1. Create scenarios through the real EDS recipe interface. Observe the accepted DB row, ConfigMap (or absence), effective Job, actual Pod completion and Result rows. A ready message alone does not demonstrate a runnable translation.
2. Image-only: generated digest from the authorized repository, NULL config, no extra volume. Map-only: exact declared base digest runs the mounted Python entrypoint and returns a result without a scenario image build. Both: accepted generated digest **and** mounted inputs; use a recognizable public fixture to prove those inputs are actually consumed. Verify non-root, read-only mounts, no credentials in map data and unchanged seed provenance in all modes.
3. Exercise multiple completions and an additional wave sharing one immutable map. Verify owner-scoped cleanup on experiment deletion, isolation from a different experiment and no leaked objects. Cover collisions and interruption between map/Job creation in bounded integration tests if not deterministic in live smoke.
4. Publish one digest-pinned image set and run the same suite via manifest and Helm with explicit coordinator authorization, expected context and clean teardown. Retain all pre-existing checks, including deterministic-stream manifest comparison. Reports should record mode, references/digests, counts and outcomes, not file bodies, Secret payloads or private infrastructure.
5. Document EDS recipe examples, the message and storage contract, file/mount layout, credential boundary, omitted-mode compatibility, both byte limits, the fresh-install-only database policy (retained incompatible storage is not upgraded), restart behavior and failure diagnostics. Distinguish the Operator's Translator settings ConfigMap from SM's per-translation runner ConfigMap.

**Completion:** `make test-fast`, both live installer receipts, validated documentation links/examples, and independent exact-HEAD review. If a required live gate cannot run, report `verification-blocked`. No automatic merge to `main` or push of `origin/main`.