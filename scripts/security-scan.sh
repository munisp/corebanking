#!/usr/bin/env bash
# 54Bank Core Banking — Whole-Repo Security Scan Script
# Runs govulncheck, cargo-audit, pip-audit, and npm audit across the monorepo.
# Fails on CRITICAL findings.

set -euo pipefail

REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
EXIT_CODE=0
LOG_DIR="${REPO_ROOT}/security-scan-logs"
mkdir -p "${LOG_DIR}"

echo "=== 54Bank Security Scan ==="
echo "Started at: $(date -u +%Y-%m-%dT%H:%M:%SZ)"
echo ""

# ─── Go: govulncheck ───
echo "[1/4] Go vulnerability scan (govulncheck)..."
GOVULN_LOG="${LOG_DIR}/govulncheck.log"
> "${GOVULN_LOG}"
GO_VULN_COUNT=0
for gomod in $(find "${REPO_ROOT}/services" -maxdepth 2 -name "go.mod" | head -50); do
  svc_dir="$(dirname "$gomod")"
  svc_name="$(basename "$svc_dir")"
  echo "  Scanning ${svc_name}..."
  if (cd "$svc_dir" && PATH="/tmp/go/bin:/tmp/gopath/bin:$PATH" GOTOOLCHAIN=auto GOFLAGS=-mod=mod GOPROXY=https://goproxy.cn,direct GOPATH=/tmp/gopath GOCACHE=/tmp/gocache govulncheck ./... 2>&1) >> "${GOVULN_LOG}" 2>&1; then
    :
  else
    GO_VULN_COUNT=$((GO_VULN_COUNT + 1))
  fi
done
echo "  Go services scanned: $(find "${REPO_ROOT}/services" -maxdepth 2 -name "go.mod" | wc -l)"

# ─── Rust: cargo-audit ───
echo "[2/4] Rust vulnerability scan (cargo-audit)..."
CARGO_LOG="${LOG_DIR}/cargo-audit.log"
> "${CARGO_LOG}"
RUST_VULN_COUNT=0
for cargotoml in $(find "${REPO_ROOT}/services" -maxdepth 2 -name "Cargo.toml" | head -50); do
  svc_dir="$(dirname "$cargotoml")"
  svc_name="$(basename "$svc_dir")"
  echo "  Scanning ${svc_name}..."
  if (cd "$svc_dir" && PATH="/tmp/rust/cargo/bin:$PATH" cargo audit 2>&1) >> "${CARGO_LOG}" 2>&1; then
    :
  else
    RUST_VULN_COUNT=$((RUST_VULN_COUNT + 1))
  fi
done
echo "  Rust services scanned: $(find "${REPO_ROOT}/services" -maxdepth 2 -name "Cargo.toml" | wc -l)"

# ─── Python: pip-audit ───
echo "[3/4] Python vulnerability scan (pip-audit)..."
PYTHON_LOG="${LOG_DIR}/pip-audit.log"
> "${PYTHON_LOG}"
PY_VULN_COUNT=0
for req in $(find "${REPO_ROOT}/services" -maxdepth 2 -name "requirements.txt" | head -50); do
  svc_dir="$(dirname "$req")"
  svc_name="$(basename "$svc_dir")"
  echo "  Scanning ${svc_name}..."
  if pip-audit -r "$req" --desc --format=json 2>&1 >> "${PYTHON_LOG}"; then
    :
  else
    PY_VULN_COUNT=$((PY_VULN_COUNT + 1))
  fi
done
echo "  Python services scanned: $(find "${REPO_ROOT}/services" -maxdepth 2 -name "requirements.txt" | wc -l)"

# ─── Node.js: npm audit ───
echo "[4/4] Node.js vulnerability scan (npm audit)..."
NODE_LOG="${LOG_DIR}/npm-audit.log"
> "${NODE_LOG}"
NODE_VULN_COUNT=0
for pkg in $(find "${REPO_ROOT}/services" "${REPO_ROOT}/uis" -maxdepth 2 -name "package.json" | head -50); do
  svc_dir="$(dirname "$pkg")"
  svc_name="$(basename "$svc_dir")"
  echo "  Scanning ${svc_name}..."
  if (cd "$svc_dir" && npm audit --audit-level=high 2>&1) >> "${NODE_LOG}" 2>&1; then
    :
  else
    NODE_VULN_COUNT=$((NODE_VULN_COUNT + 1))
  fi
done
echo "  Node services scanned: $(find "${REPO_ROOT}/services" "${REPO_ROOT}/uis" -maxdepth 2 -name "package.json" | wc -l)"

echo ""
echo "=== Scan Summary ==="
echo "Go findings:      ${GO_VULN_COUNT} services with vulnerabilities"
echo "Rust findings:    ${RUST_VULN_COUNT} services with vulnerabilities"
echo "Python findings:  ${PY_VULN_COUNT} services with vulnerabilities"
echo "Node findings:    ${NODE_VULN_COUNT} services with vulnerabilities"
echo "Logs:             ${LOG_DIR}"
echo "Finished at:      $(date -u +%Y-%m-%dT%H:%M:%SZ)"

if [ "$GO_VULN_COUNT" -gt 0 ] || [ "$RUST_VULN_COUNT" -gt 0 ] || [ "$PY_VULN_COUNT" -gt 0 ] || [ "$NODE_VULN_COUNT" -gt 0 ]; then
  echo ""
  echo "WARNING: Vulnerabilities found. Review logs in ${LOG_DIR}"
  EXIT_CODE=1
fi

exit ${EXIT_CODE}
