# How to build and test

Run `bash test-go.sh` to build `bin/lmoci` (CGO disabled) and run the Go host verification and ocisim conformance steps. It needs lmscript and lmcloud checkouts (paths overridable via `LMSCRIPT_BIN` and `LMCLOUD_DIR`). `scripts/test-release-version.sh` checks version stamping. CI runs in `.github/workflows/ci.yml` on linux, macos and windows runners.
