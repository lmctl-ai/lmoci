# How to build and test

Run `bash test-go.sh` to build `bin/lmoci` (CGO disabled) and run the Go host verification and optional ocisim conformance steps. Install Go 1.26.10 or newer and put its `bin` directory on `PATH`. Install `lmctl` so `lmscript` is on `PATH`. The script discovers both tools, with `GO_BIN` and `LMSCRIPT_BIN` overrides for nonstandard installs. An lmcloud checkout beside this repository enables conformance, or set `LMCLOUD_DIR` explicitly. `scripts/test-release-version.sh` checks version stamping. CI runs in `.github/workflows/ci.yml` on Linux, macOS and Windows runners.
