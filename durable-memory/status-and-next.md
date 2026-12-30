# Status and next

CI is green apart from transient runner problems: the run of 2026-11-19 failed only because a macOS arm64 hosted runner was not acquired (capacity), and was fixed by re-running. The Go host exposes a generic SDK surface under `lmoci oci`. See [oci-operations.md](oci-operations.md) for its contract and coverage. The legacy JVM API remains available separately.
