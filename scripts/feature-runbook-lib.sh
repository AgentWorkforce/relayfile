#!/usr/bin/env bash

vf_start() {
  local name="${1:?procedure name required}"
  local tmp_parent="${TMPDIR:-/tmp}"
  VF_FIXTURE_PARENT="$(cd -- "$tmp_parent" && pwd -P)" || return 1
  VF_CASE_ROOT="$(mktemp -d "${VF_FIXTURE_PARENT%/}/relayfile-feature-${name}.XXXXXX")" || return 1
  VF_CREATED_ROOT="$VF_CASE_ROOT"
  export VF_CASE_ROOT
  : >"$VF_CASE_ROOT/.relayfile-feature-fixture"
  export XDG_CONFIG_HOME="$VF_CASE_ROOT/xdg"
  export HOME="$VF_CASE_ROOT/home" AGENT_RELAY_HOME="$VF_CASE_ROOT/agent-relay"
  mkdir -p "$HOME" "$AGENT_RELAY_HOME" "$XDG_CONFIG_HOME" "$VF_CASE_ROOT/state" "$VF_CASE_ROOT/data"
}

vf_cleanup() {
  local root="${VF_CASE_ROOT:-}"
  if [[ -z "$root" || ! -f "$root/.relayfile-feature-fixture" ]]; then
    printf '%s\n' 'FAIL cleanup refused: fixture marker is absent' >&2
    return 1
  fi
  if [[ "$root" != "${VF_CREATED_ROOT:-}" || -L "$root" || "$(cd -- "$root" && pwd -P)" != "$root" || "$(dirname -- "$root")" != "${VF_FIXTURE_PARENT:-}" ]]; then
    printf 'FAIL cleanup refused unexpected root: %s\n' "$root" >&2
    return 1
  fi
  case "$(basename "$root")" in
    relayfile-feature-*.??????) ;;
    *) printf 'FAIL cleanup refused unexpected root: %s\n' "$root" >&2; return 1 ;;
  esac
  rm -rf -- "$root"
  unset VF_CASE_ROOT
}

vf_result() {
  local status="${1:?status required}"
  local procedure="${2:?procedure required}"
  local detail="${3:-}"
  case "$status" in PASS|FAIL|SKIP|MANUAL) ;; *) return 2 ;; esac
  node -e '
    const [status, procedure, detail] = process.argv.slice(1);
    process.stdout.write(`${JSON.stringify({ status, procedure, detail })}\n`);
  ' "$status" "$procedure" "$detail"
}

vf_wait_http() {
  local url="${1:?url required}"
  local attempts="${2:-50}"
  local i
  for ((i = 1; i <= attempts; i++)); do
    if curl --fail --silent --show-error --max-time 1 "$url" >/dev/null; then return 0; fi
    sleep 0.1
  done
  return 1
}

vf_free_port() {
  node -e 'const net=require("node:net");const s=net.createServer();s.listen(0,"127.0.0.1",()=>{console.log(s.address().port);s.close()})'
}
