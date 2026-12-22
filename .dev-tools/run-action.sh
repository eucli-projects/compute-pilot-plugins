#!/usr/bin/env bash
# Linux/macOS 统一动作调度器：读取仓库根 eucli-run.json，按动作名执行底层原子或组合动作。
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"
cd "$REPO_ROOT"

if [[ $# -eq 0 || "${1:-}" == "--help" || "${1:-}" == "-h" ]]; then
  echo "用法: $0 [--list | <action>...]"
  exit 0
fi

if [[ "$1" == "--list" ]]; then
  node -e '
    const m = JSON.parse(require("node:fs").readFileSync("eucli-run.json", "utf8"));
    for (const k of Object.keys(m.actions || {})) console.log(k);
  '
  exit 0
fi

run_action() {
  local name="$1"
  case "$name" in
    verify-static)
      for sub in atom-static-lint atom-secret-scan atom-test-secret-scan atom-test-governance; do
        run_action "$sub"
      done
      ;;
    verify-unit)
      run_action atom-test-go-race
      run_action atom-test-devtools
      ;;
    verify-fast)
      run_action verify-static
      run_action verify-unit
      ;;
    verify-all-local)
      run_action verify-static
      run_action verify-unit
      run_action atom-ui-decoupling
      ;;
    *)
      local cmd
      cmd="$(node -e '
        const m = JSON.parse(require("node:fs").readFileSync("eucli-run.json", "utf8"));
        const a = (m.actions || {})[process.argv[1]];
        if (!a) { console.error("eucli-run.json 未登记动作: " + process.argv[1]); process.exit(1); }
        console.log(typeof a === "string" ? a : a.command);
      ' "$name")"
      echo "[eucli-run] $name"
      bash -c "$cmd"
      ;;
  esac
}

for act in "$@"; do
  run_action "$act"
done
