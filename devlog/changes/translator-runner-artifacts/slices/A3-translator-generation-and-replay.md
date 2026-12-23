# A3 — Generate and replay the selected outputs

Depends on A1. Use the runner file contract shared with A2. Read [FEATURE.md](../FEATURE.md) and root `AGENTS.md`.

**Owns:** reference Translator's generator, workflow, ready publisher, outcome marker and generated Python runner tests. A1 owns request decoding; A2 owns the Pod spec. Translator must not create Kubernetes resources. No change to PPS or seed derivation.

| Recipe | Translator work | Observable result |
|---|---|---|
| Image only | Existing generate/build/push | Existing image-only ready shape, no map |
| ConfigMap only | Emit the Python entrypoint, required local modules and scenario parameters from the recipe | Map data only; no build, push or generated-image lookup. Python executes these files using the declared runner base |
| Both | Build and push executable model; emit external scenario parameters | Authorized generated digest plus map; runner actually reads mounted parameters, not a second baked copy |

Emit `main.py` for map-only and `scenario.json` for both file-bearing modes under `/opt/cbse/config`. Enforce the inclusive 512 KiB decoded map and 1 MiB serialized ready-message limits independently before publication, subject to lower broker limits. No automatic mode switch. Generate from trusted Translator templates and typed recipe values; do not interpolate recipe strings as Python code. A read-only filesystem must suffice. Do not copy the existing generated `resultdb.json` or any connection/registry material into the map, ready message or replay marker. Keep credentials on their existing protected path for unchanged image-only operation; test access via the agreed Secret mount where required. Preserve `cbse_random`, append-only Result writes and exact result provenance.

Treat the whole translation attempt as the replay unit: persist/recover matching file bytes and, when needed, the accepted digest across restarts and publish-before-ACK failures. In both mode never emit a partial success; never rebuild a successfully pushed image just because publishing its ready message failed. Reject non-recoverable mismatches rather than pairing a prior digest with newly changed files.

**Acceptance:** spy builder/registry tests prove zero scenario builds/pushes for map-only, one for successful image modes; inject failures before/after durable outcome and PubAck; compare replay content to first outcome. Execute the actual reference model in each mode using non-root permissions, read-only mounted files and identical test coordinates; check results and absence of credential fixtures from public outputs. `make test-fast` and authorized manifest smoke required.