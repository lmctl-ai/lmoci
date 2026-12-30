#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Go host verification and ocisim conformance runner for lmoci (no make).
set -euo pipefail

ROOT=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
cd "$ROOT"
# Tests select fake/loopback mode explicitly: never inherit live or endpoint overrides.
unset LMOCI_LIVE LMCLOUD_ENDPOINT LMCLOUD_STORAGE_ENDPOINT LMCLOUD_QUEUE_ENDPOINT \
  LMOCI_ENDPOINT LMOCI_STORAGE_ENDPOINT LMOCI_QUEUE_ENDPOINT OCI_ENDPOINT OCI_OBJECT_STORAGE_ENDPOINT OCI_QUEUE_ENDPOINT

GO_BIN="${GO_BIN:-$(command -v go || true)}"
LMSCRIPT_BIN="${LMSCRIPT_BIN:-$(command -v lmscript || true)}"
LMCLOUD_DIR="${LMCLOUD_DIR:-$ROOT/../lmcloud}"
SIM_SH="${SIM_SH:-$LMCLOUD_DIR/scripts/sim.sh}"
export LMCLOUD_SIM_DIR="${LMCLOUD_SIM_DIR:-$ROOT/.cache/sims}"

[ -n "$GO_BIN" ] || { echo "go not found; install Go 1.26.10+ and put its bin directory on PATH, or set GO_BIN=/path/to/go" >&2; exit 2; }
[ -x "$LMSCRIPT_BIN" ] || { echo "lmscript not found; install lmctl and put lmscript on PATH, or set LMSCRIPT_BIN=/path/to/lmscript" >&2; exit 2; }

echo "==> [1/9] Building Go host bin/lmoci (CGO_ENABLED=0 -trimpath)"
mkdir -p bin
CGO_ENABLED=0 "$GO_BIN" build -trimpath -ldflags "-s -w" -o bin/lmoci ./cmd/lmoci
BIN="$ROOT/bin/lmoci"

if [[ "$(uname -s)" == "Linux" ]]; then
  echo "==> [2/9] Checking Linux binary linkage (static or glibc allowlist)"
  if command -v readelf >/dev/null 2>&1; then
    needed="$(readelf -d "$BIN" 2>/dev/null | grep '(NEEDED)' || true)"
    if [[ -n "$needed" ]]; then
      bad="$(echo "$needed" | grep -vE '\[(libc\.so\.6|libm\.so\.6|libpthread\.so\.0|libdl\.so\.2|librt\.so\.1|ld-linux[^]]*)\]' || true)"
      [[ -z "$bad" ]] || { echo "disallowed NEEDED libraries on Linux: $bad" >&2; exit 1; }
    fi
  elif command -v ldd >/dev/null 2>&1; then
    ldd_out="$(ldd "$BIN" 2>&1 || true)"
    case "$ldd_out" in
      *"not a dynamic executable"*|*"statically linked"*) ;;
      *)
        bad="$(echo "$ldd_out" | awk '/=>/ {print $1}' | grep -vE '^(libc\.so\.6|libm\.so\.6|libpthread\.so\.0|libdl\.so\.2|librt\.so\.1|ld-linux.*|linux-vdso\.so\..*)$' || true)"
        [[ -z "$bad" ]] || { echo "disallowed dynamic libs on Linux: $bad" >&2; exit 1; }
        ;;
    esac
  fi
fi

echo "==> [3/9] Checking --version, --help, --notices, Go SDK pin, and lmcloud.lock"
VER=$("$BIN" --version)
[[ "$VER" == "lmoci 0.2.0" ]] || { echo "unexpected --version: $VER" >&2; exit 1; }
"$BIN" --help | grep -q "lmoci 0.2.0"
"$BIN" --notices | grep -q "github.com/oracle/oci-go-sdk/v65"
grep -q "2027887521b3" go.mod
python3 - <<'PY'
import json, re
with open("sdk.lock", encoding="utf-8") as f:
    lock = json.load(f)
assert lock["repo"] == "lmctl-ai/lmcode-java"
assert re.fullmatch(r"[0-9a-f]{40}", lock["commit"])
PY
./scripts/sync-lmcloud-schema.sh --verify
# The bytes the host serves come from hostkit's schema package; they must match the lmcloud.lock pin.
want_sha="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["sha256"])' lmcloud.lock)"
got_sha="$("$BIN" --lmcode-schema --json | sha256sum | awk '{print $1}')"
[[ "$got_sha" == "$want_sha" ]] || { echo "served schema sha256 $got_sha != lmcloud.lock $want_sha" >&2; exit 1; }

echo "==> [4/9] Checking --lmcode-schema [--json] byte parity (top-level and 'cloud' subcommand)"
cmp -s <("$BIN" --lmcode-schema) "$ROOT/schema/lmcloud.dsl.json"
cmp -s <("$BIN" --lmcode-schema --json) "$ROOT/schema/lmcloud.dsl.json"
cmp -s <("$BIN" cloud --lmcode-schema --json) "$ROOT/schema/lmcloud.dsl.json"
if [[ -f "$LMCLOUD_DIR/schema/lmcloud.dsl.json" ]]; then
  cmp -s <("$BIN" --lmcode-schema --json) "$LMCLOUD_DIR/schema/lmcloud.dsl.json"
fi

echo "==> [5/9] Checking --lmcode-signatures parity against lmscript"
diff -u <("$LMSCRIPT_BIN" --lmcode-signatures "$ROOT/schema/lmcloud.dsl.json") <("$BIN" --lmcode-signatures)
diff -u <("$LMSCRIPT_BIN" --lmcode-signatures "$ROOT/schema/lmcloud.dsl.json" --without-std) <("$BIN" --lmcode-signatures --without-std)
diff -u <("$LMSCRIPT_BIN" --lmcode-signatures "$ROOT/schema/lmcloud.dsl.json" --without-std) <("$BIN" cloud --lmcode-signatures --without-std)

echo "==> [6/9] Checking CLI failure frames (unknown flag, corrupt bytecode, invalid LMOCI_MAX_MEMORY_MB)"
set +e
"$BIN" --unknown-flag >/dev/null 2>&1
RC_FLAG=$?
TMP_BAD=$(mktemp)
printf 'CORRUPT_BYTECODE' > "$TMP_BAD"
"$BIN" --lmcode "$TMP_BAD" >/dev/null 2>&1
RC_BAD=$?
LMOCI_MAX_MEMORY_MB=not-a-number "$BIN" --lmcode "$TMP_BAD" >/dev/null 2>&1
RC_MEM=$?
rm -f "$TMP_BAD"
set -e
[[ "$RC_FLAG" -eq 2 && "$RC_BAD" -eq 3 && "$RC_MEM" -eq 2 ]] || {
  echo "expected exit codes flag=2 bad=3 mem=2; got flag=$RC_FLAG bad=$RC_BAD mem=$RC_MEM" >&2
  exit 1
}

echo "==> [7/9] Checking real and dry invocation through lmscript run_lmcode"
"$LMSCRIPT_BIN" -e '
s = load_schema(schema="schema/lmcloud.dsl.json");
p = _lmcode_ s;
  let prov = cloud.provider();
  let c = cloud.bucket_create("lmoci-smoke-bucket");
  let ex = cloud.bucket_exists("lmoci-smoke-bucket");
  let d = cloud.bucket_delete("lmoci-smoke-bucket");
  lmcode_return_put("prov", prov);
  lmcode_return_put("created", c);
  lmcode_return_put("exists", ex);
  lmcode_return_put("deleted", d);
end _lmcode_
r_real = run_lmcode(p, {command:["./bin/lmoci", "--lmcode", "$DSLFILE"]});
assert(r_real.ok && r_real.result.prov == "oci" && r_real.result.created && r_real.result.exists && r_real.result.deleted, "real smoke failed");
'

echo "==> [7b/9] Dry-run proof: lmscript --dry-run makes zero mutating OCI requests (HTTP spy)"
python3 scripts/test-dry-spy.py "$LMSCRIPT_BIN" "$BIN" "$ROOT/schema/lmcloud.dsl.json"

echo "==> [7c/9] Checking the generic OCI operation host through lmscript"
cmp <("$BIN" oci --lmcode-schema --json) "$ROOT/schema/oci-operations.dsl.json"
diff -u <("$LMSCRIPT_BIN" --lmcode-signatures "$ROOT/schema/oci-operations.dsl.json") <("$BIN" oci --lmcode-signatures)
"$LMSCRIPT_BIN" -e '
s = load_schema(schema="schema/oci-operations.dsl.json");
p = _lmcode_ s;
  let result = oci.call("compute", "ListInstances", "{\"CompartmentId\":\"offline\"}", "{}");
  lmcode_return_put("result", result);
end _lmcode_
r = run_lmcode(p, {command:["./bin/lmoci", "oci", "--dry-run", "--lmcode", "$DSLFILE"]});
assert(r.ok && json_parse(r.result.result).dry_run == true, "generic OCI dry-run smoke failed");
'

echo "==> [8/9] Running go vet ./... and go test -race -count=3 ./..."
"$GO_BIN" vet ./...
"$GO_BIN" test -race -count=3 ./...

if [[ -x "$SIM_SH" && -x "$LMCLOUD_DIR/tests/run-conformance.sh" ]]; then
  echo "==> [9/9] Running lmcloud object-storage + queue conformance against ocisim"
  SIM_NAME="${LMOCI_SIM_NAME:-lmoci-test-$$}"
  cleanup_sim() {
    "$SIM_SH" stop oci --name "$SIM_NAME" >/dev/null 2>&1 || true
  }
  trap cleanup_sim EXIT
  ENDPOINT=$("$SIM_SH" start oci --name "$SIM_NAME" --free-port)
  LMSCRIPT_BIN="$LMSCRIPT_BIN" "$LMCLOUD_DIR/tests/run-conformance.sh" "$BIN" "$ENDPOINT" all
  cleanup_sim
  trap - EXIT
else
  echo "==> [9/9] Skipping ocisim conformance (sim.sh or lmcloud repo not found)"
fi

# Optional: enforced conformance against an auth-capable ocisim JVM build.
#   OCISIM_AUTH_JAR=.../quarkus-run.jar OCISIM_AUTH_CONFIG=auth.json [OCISIM_JAVA=java]
#   LMOCI_SIM_KEY_ID / LMOCI_SIM_PRIVATE_KEY_PATH            (allowed principal)
#   LMCLOUD_ENFORCE_DENIED_OCI_KEY_ID / ..._PRIVATE_KEY_PATH  (policy-denied principal)
if [[ -n "${OCISIM_AUTH_JAR:-}" && -n "${OCISIM_AUTH_CONFIG:-}" ]]; then
  echo "==> [10/10] Running conformance against auth-enforced ocisim (expects 0 skips)"
  PORT=$(python3 -c 'import socket;s=socket.socket();s.bind(("127.0.0.1",0));print(s.getsockname()[1]);s.close()')
  ENF_LOG=$(mktemp)
  "${OCISIM_JAVA:-java}" -jar "$OCISIM_AUTH_JAR" serve --port "$PORT" --auth enforce --auth-config "$OCISIM_AUTH_CONFIG" >"$ENF_LOG" 2>&1 &
  ENF_PID=$!
  trap 'kill $ENF_PID 2>/dev/null || true; wait $ENF_PID 2>/dev/null || true; rm -f "$ENF_LOG"' EXIT
  for _ in $(seq 1 120); do curl -s -o /dev/null "http://127.0.0.1:$PORT/n/" && break; sleep 0.5; done
  OUT=$(LMSCRIPT_BIN="$LMSCRIPT_BIN" "$LMCLOUD_DIR/tests/run-conformance.sh" "$BIN" "http://127.0.0.1:$PORT" all)
  echo "$OUT"
  grep -q "skip 0, fail 0" <<<"$OUT" || { echo "enforced conformance did not run every scenario" >&2; exit 1; }
  kill $ENF_PID 2>/dev/null || true; wait $ENF_PID 2>/dev/null || true; rm -f "$ENF_LOG"; trap - EXIT
fi

echo "ALL GO HOST CHECKS PASSED"
