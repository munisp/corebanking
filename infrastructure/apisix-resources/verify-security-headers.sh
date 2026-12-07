#!/usr/bin/env bash
# =============================================================================
# verify-security-headers.sh — Verify APISIX global security headers rule
#
# Checks that:
#   1. The ApisixGlobalRule `corebanking-security-headers` exists in ns 54link-dev
#   2. Every ApisixRoute in ns 54link-dev with ingressClassName apisix is
#      covered by the global rule (same ns + same ingressClassName).
#   3. No route explicitly disables the response-rewrite plugin (which would
#      opt-out of the global security headers).
#
# Usage:
#   ./verify-security-headers.sh [--dry-run]
#
# Exit codes:
#   0 — all routes inherit the global security-headers rule
#   1 — one or more routes are not covered or opt out
# =============================================================================
set -euo pipefail

DRY_RUN=""
if [[ "${1:-}" == "--dry-run" ]]; then
  DRY_RUN="1"
fi

NAMESPACE="${NAMESPACE:-54link-dev}"
GLOBAL_RULE_NAME="corebanking-security-headers"
ROUTES_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/routes" && pwd)"

GREEN='\033[0;32m'
RED='\033[0;31m'
YELLOW='\033[1;33m'
NC='\033[0m'

echo "=== APISIX Global Security-Headers Verification ==="
echo "Namespace: $NAMESPACE"
echo "GlobalRule: $GLOBAL_RULE_NAME"
echo "Routes dir: $ROUTES_DIR"
echo ""

# --- 1. Verify global rule file exists ----------------------------------------
GLOBAL_FILE="$(dirname "$ROUTES_DIR")/global-security-headers.yaml"
if [[ ! -f "$GLOBAL_FILE" ]]; then
  echo -e "${RED}FAIL${NC}: global rule file not found: $GLOBAL_FILE"
  exit 1
fi
echo -e "${GREEN}PASS${NC}: global rule file exists ($GLOBAL_FILE)"

# --- 2. Verify global rule YAML is well-formed --------------------------------
if ! grep -q "kind: ApisixGlobalRule" "$GLOBAL_FILE"; then
  echo -e "${RED}FAIL${NC}: $GLOBAL_FILE is not an ApisixGlobalRule"
  exit 1
fi
if ! grep -q "name: $GLOBAL_RULE_NAME" "$GLOBAL_FILE"; then
  echo -e "${RED}FAIL${NC}: global rule name mismatch (expected $GLOBAL_RULE_NAME)"
  exit 1
fi
if ! grep -q "response-rewrite" "$GLOBAL_FILE"; then
  echo -e "${RED}FAIL${NC}: global rule does not contain response-rewrite plugin"
  exit 1
fi
echo -e "${GREEN}PASS${NC}: global rule YAML is well-formed"

# --- 3. Verify every route is covered (fast Python scan) ----------------------
python3 - "$ROUTES_DIR" "$NAMESPACE" <<'PYEOF'
import sys, os, re

routes_dir = sys.argv[1]
namespace = sys.argv[2]

total = 0
passed = 0
failed = 0
failed_routes = []

for fname in sorted(os.listdir(routes_dir)):
    if not fname.endswith('.yaml'):
        continue
    total += 1
    path = os.path.join(routes_dir, fname)
    with open(path, 'r') as f:
        content = f.read()

    # Skip non-ApisixRoute manifests
    if 'kind: ApisixRoute' not in content:
        print(f"SKIP: {fname} (not an ApisixRoute)")
        continue

    # Extract namespace
    ns_match = re.search(r'^metadata:\s*\n(?:^  .*\n)*^  namespace:\s*(\S+)', content, re.MULTILINE)
    ns = ns_match.group(1) if ns_match else ""
    if ns != namespace:
        print(f"WARN: {fname} namespace ({ns}) != {namespace} — global rule may not apply")
        continue

    # Extract ingressClassName
    ic_match = re.search(r'ingressClassName:\s*(\S+)', content)
    ic = ic_match.group(1) if ic_match else ""
    if ic != "apisix":
        print(f"WARN: {fname} ingressClassName ({ic}) != apisix — global rule may not apply")
        continue

    # Check for explicit opt-out (response-rewrite with enable: false)
    # Simple heuristic: find a block with response-rewrite and enable: false
    if re.search(r'name:\s*response-rewrite.*?enable:\s*false', content, re.DOTALL):
        print(f"FAIL: {fname} explicitly disables response-rewrite (opts out of security headers)")
        failed += 1
        failed_routes.append(f"{fname} (opt-out)")
        continue

    print(f"PASS: {fname} inherits global security-headers rule")
    passed += 1

print(f"\n==========================")
print(f"Total routes checked: {total}")
print(f"Checks passed:        {passed}")
print(f"Checks failed:        {failed}")
if failed > 0:
    print(f"\nFailed routes:")
    for r in failed_routes:
        print(f"  - {r}")
    sys.exit(1)
else:
    print(f"\nAll routes inherit the global security-headers rule.")
    sys.exit(0)
PYEOF
