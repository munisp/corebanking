#!/bin/bash
# 54Bank Service Failover Ordering Script
# Orchestrates rolling restart / failover of microservices respecting
# tiered dependencies: infrastructure first, then ledger/TigerBeetle,
# then core services, then edge/gateway services.
#
# Usage:
#   service-failover-order.sh [--namespace production] [--dry-run] [--skip-checks]

set -euo pipefail

NAMESPACE="${NAMESPACE:-production}"
DRY_RUN=false
SKIP_CHECKS=false
START_TIME=$(date +%s)

usage() {
    cat <<EOF
Usage: $(basename "$0") [OPTIONS]

  --namespace NS    Kubernetes namespace (default: production)
  --dry-run         Print commands without executing
  --skip-checks     Skip pre-flight dependency checks
  --help            Show this help
EOF
    exit 1
}

while [[ $# -gt 0 ]]; do
    case "$1" in
        --namespace) NAMESPACE="$2"; shift 2 ;;
        --dry-run) DRY_RUN=true; shift ;;
        --skip-checks) SKIP_CHECKS=true; shift ;;
        --help) usage ;;
        *) echo "Unknown option: $1" >&2; usage ;;
    esac
done

# Tier definitions — ordered by dependency
# Each tier is a space-separated list of deployment name prefixes.
declare -a TIER_NAMES=(
    "Tier-0: Infrastructure"
    "Tier-1: Ledger & Data Stores"
    "Tier-2: Core Banking Services"
    "Tier-3: Channel & Gateway Services"
)

declare -a TIER_DEPLOYMENTS=(
    "postgres redis kafka temporal opensearch"
    "tigerbeetle ledger-gl-go reconciliation-service"
    "account-service core-accounts core-payments core-deposits core-lending core-cards fee-management-go interest-rate-engine-go"
    "gateway apisix openappsec channels-mobile-web channels-agents"
)

KUBECTL="kubectl"
if [[ "$DRY_RUN" == true ]]; then
    KUBECTL="echo [DRY-RUN] kubectl"
fi

log() {
    echo "[$(date -u +%Y-%m-%dT%H:%M:%SZ)] $1"
}

# Pre-flight checks
if [[ "$SKIP_CHECKS" != true ]]; then
    log "=== Pre-flight checks ==="

    if ! command -v kubectl >/dev/null 2>&1; then
        echo "ERROR: kubectl not found" >&2
        exit 1
    fi

    if ! kubectl cluster-info >/dev/null 2>&1; then
        echo "ERROR: Cannot connect to Kubernetes cluster" >&2
        exit 1
    fi

    if ! kubectl get namespace "$NAMESPACE" >/dev/null 2>&1; then
        echo "ERROR: Namespace $NAMESPACE not found" >&2
        exit 1
    fi

    log "Cluster and namespace verified"
fi

log "=== Service Failover Start (namespace: $NAMESPACE) ==="

# Process each tier
for i in "${!TIER_NAMES[@]}"; do
    TIER_NAME="${TIER_NAMES[$i]}"
    TIER_DEPS="${TIER_DEPLOYMENTS[$i]}"

    log "--- $TIER_NAME ---"

    for prefix in $TIER_DEPS; do
        # Find deployments matching prefix
        mapfile -t MATCHES < <(kubectl get deployments -n "$NAMESPACE" -o name 2>/dev/null | grep "deployment.apps/${prefix}" || true)

        if [[ ${#MATCHES[@]} -eq 0 ]]; then
            log "  $prefix: no matching deployments found (skipped)"
            continue
        fi

        for dep in "${MATCHES[@]}"; do
            DEP_NAME="${dep#deployment.apps/}"
            log "  Rolling restart: $DEP_NAME"

            if [[ "$DRY_RUN" == true ]]; then
                $KUBECTL rollout restart deployment "$DEP_NAME" -n "$NAMESPACE"
                $KUBECTL rollout status deployment "$DEP_NAME" -n "$NAMESPACE" --timeout=300s
            else
                kubectl rollout restart deployment "$DEP_NAME" -n "$NAMESPACE"
                if ! kubectl rollout status deployment "$DEP_NAME" -n "$NAMESPACE" --timeout=300s >/dev/null 2>&1; then
                    log "  WARNING: Rollout for $DEP_NAME did not complete within 300s"
                    read -rp "  Continue? [y/N]: " confirm
                    [[ "$confirm" =~ ^[Yy]$ ]] || exit 1
                fi
            fi

            # Small delay between deployments to avoid thundering herd
            sleep 5
        done
    done

    # Inter-tier health check
    if [[ "$DRY_RUN" != true ]] && [[ $i -lt $((${#TIER_NAMES[@]} - 1)) ]]; then
        log "  Waiting 15s for $TIER_NAME stabilization ..."
        sleep 15
    fi
done

END_TIME=$(date +%s)
DURATION=$((END_TIME - START_TIME))

# Final verification
log "=== Final Verification ==="
if [[ "$DRY_RUN" != true ]]; then
    NOT_READY=$(kubectl get pods -n "$NAMESPACE" --field-selector=status.phase!=Running,status.phase!=Succeeded -o name 2>/dev/null | wc -l)
    RESTARTS=$(kubectl get pods -n "$NAMESPACE" -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.status.containerStatuses[0].restartCount}{"\n"}{end}' 2>/dev/null | awk '$2>0 {print}' | wc -l)
    log "  Pods not ready: $NOT_READY"
    log "  Pods with restarts: $RESTARTS"
else
    log "  [DRY-RUN] Skipping final verification"
fi

log "=== Failover Complete ==="
log "  Duration: ${DURATION}s"
log "  Namespace: $NAMESPACE"
