# AGENTS.md

lmoci: Go-hosted typed Oracle Cloud (OCI) host for lmscript, one native executable.

Durable project memory lives in `durable-memory/`. Start at [durable-memory/index.md](durable-memory/index.md).

Quick facts:

- Build and test: `bash test-go.sh` (see `durable-memory/build-and-test.md`).
- CI: `.github/workflows/ci.yml` (push to main; builds per-platform executables).
- Never commit secrets or credentials. Keep tests offline or on loopback.

## Relationships

```repo-map
repo: lmctl-ai/lmoci
depends_on: lmctl-ai/lmcloud, lmctl-ai/lmcode-go, lmctl-ai/lmcode-java
```
