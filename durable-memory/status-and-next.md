# Status and next

CI is green apart from transient runner problems: the run of 2026-11-19 failed only because a macOS arm64 hosted runner was not acquired (capacity), and was fixed by re-running. Next: port the legacy provider-specific OCI methods in `schema/lmoci.dsl.json` to Go (see `go-port-findings.md`).
