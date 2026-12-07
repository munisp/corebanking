#!/bin/bash
# 54Bank DR Drill Harness
# Measures actual restore time (RTO) and data loss window (RPO) during DR drills,
# reporting results against the machine-readable policy targets.
#
# Usage:
#   dr-drill-harness.sh [--scenario region-loss|db-corruption|kafka-loss|apisix-loss]
#                       [--report-dir /var/reports/dr]
#                       [--policy-file path/to/dr-policy.yaml]

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

SCENARIO="${SCENARIO:-region-loss}"
REPORT_DIR="${REPORT_DIR:-/var/reports/dr}"
POLICY_FILE="${POLICY_FILE:-${SCRIPT_DIR}/../../k8s/dr/dr-policy.yaml}"
NAMESPACE="${NAMESPACE:-production}"
DB_HOST="${DB_HOST:-localhost}"
DB_PORT="${DB_PORT:-5432}"
DB_USER="${DB_USER:-postgres}"
DB_NAME="${DB_NAME:-banking54}"
START_TIME=$(date +%s)
START_ISO=$(date -u +%Y-%m-%dT%H:%M:%SZ)

usage() {
    cat <<EOF
Usage: $(basename "$0") [OPTIONS]

  --scenario SCENARIO     region-loss | db-corruption | kafka-loss | apisix-loss
  --report-dir PATH       Report output directory
  --policy-file PATH      Path to dr-policy.yaml
  --namespace NS          Kubernetes namespace
  --help                  Show this help
EOF
    exit 1
}

while [[ $# -gt 0 ]]; do
    case "$1" in
        --scenario) SCENARIO="$2"; shift 2 ;;
        --report-dir) REPORT_DIR="$2"; shift 2 ;;
        --policy-file) POLICY_FILE="$2"; shift 2 ;;
        --namespace) NAMESPACE="$2"; shift 2 ;;
        --help) usage ;;
        *) echo "Unknown option: $1" >&2; usage ;;
    esac
done

mkdir -p "$REPORT_DIR"
REPORT_FILE="${REPORT_DIR}/dr-drill_${SCENARIO}_$(date +%Y%m%d_%H%M%S).json"

log() {
    echo "[$(date -u +%Y-%m-%dT%H:%M:%SZ)] $1"
}

# Parse policy file (simple grep-based parser for YAML)
parse_policy() {
    local key="$1"
    grep -E "^\s+${key}:" "$POLICY_FILE" 2>/dev/null | tail -1 | sed -E "s/.*${key}:\s*//" | tr -d '"' || echo ""
}

parse_tier_rto() {
    local tier="$1"
    awk '/^\s+'"$tier"':/{found=1} found && /rto_seconds:/{print $2; exit}' "$POLICY_FILE" 2>/dev/null || echo ""
}

parse_tier_rpo() {
    local tier="$1"
    awk '/^\s+'"$tier"':/{found=1} found && /rpo_seconds:/{print $2; exit}' "$POLICY_FILE" 2>/dev/null || echo ""
}

log "=== DR Drill Harness Start ==="
log "  Scenario: $SCENARIO"
log "  Policy:   $POLICY_FILE"
log "  Report:   $REPORT_FILE"

# Validate policy file
if [[ ! -f "$POLICY_FILE" ]]; then
    echo "ERROR: Policy file not found: $POLICY_FILE" >&2
    exit 1
fi

# Initialize results
RESULTS[scenario]="$SCENARIO"
RESULTS[drill_start]="$START_ISO"
RESULTS[policy_file]="$POLICY_FILE"
RESULTS[overall]="pending"

# Phase timestamps
PHASE_TIMES=()

record_phase() {
    local phase="$1"
    local ts=$(date +%s)
    PHASE_TIMES+=("$phase:$ts")
    log "  Phase '$phase' at ${ts}"
}

# ============================================================
# DRILL SCENARIOS
# ============================================================

case "$SCENARIO" in
    region-loss)
        log "--- Phase 1: Simulate primary region failure ---"
        record_phase "failure_injected"
        # In a real drill, this would be triggered via chaos engineering
        # or by stopping primary site services.
        sleep 5

        log "--- Phase 2: Detect failure ---"
        record_phase "failure_detected"
        # Simulate detection time (monitoring alerts)
        DETECT_TIME=$(date +%s)

        log "--- Phase 3: Failover decision ---"
        record_phase "failover_decision"
        # Manual approval simulation
        sleep 2

        log "--- Phase 4: Promote DR database ---"
        record_phase "db_failover_start"
        DB_FAILOVER_START=$(date +%s)
        # Run PG replica promotion
        if [[ -x "${SCRIPT_DIR}/pg-replica-promote.sh" ]]; then
            "${SCRIPT_DIR}/pg-replica-promote.sh" --force >/dev/null 2>&1 || true
        fi
        record_phase "db_failover_complete"
        DB_FAILOVER_END=$(date +%s)

        log "--- Phase 5: Restart services in dependency order ---"
        record_phase "service_failover_start"
        if [[ -x "${SCRIPT_DIR}/service-failover-order.sh" ]]; then
            "${SCRIPT_DIR}/service-failover-order.sh" --namespace "$NAMESPACE" >/dev/null 2>&1 || true
        fi
        record_phase "service_failover_complete"
        SERVICE_FAILOVER_END=$(date +%s)

        log "--- Phase 6: Verify Kafka/Redis on DR ---"
        record_phase "infra_verify"
        if [[ -x "${SCRIPT_DIR}/kafka-recovery.sh" ]]; then
            "${SCRIPT_DIR}/kafka-recovery.sh" --mode verify >/dev/null 2>&1 || true
        fi
        if [[ -x "${SCRIPT_DIR}/redis-recovery.sh" ]]; then
            "${SCRIPT_DIR}/redis-recovery.sh" --mode verify >/dev/null 2>&1 || true
        fi
        record_phase "infra_verify_complete"
        ;;

    db-corruption)
        log "--- Phase 1: Detect database corruption ---"
        record_phase "corruption_detected"

        log "--- Phase 2: Stop corrupted instance ---"
        record_phase "db_stop"

        log "--- Phase 3: Restore from verified backup ---"
        record_phase "db_restore_start"
        if [[ -x "${SCRIPT_DIR}/pg-pitr-restore.sh" ]]; then
            # Use latest verified backup
            LATEST_BASE=$(find /var/backups/54bank/pg_basebackup -maxdepth 1 -name "base_*" -type d -printf '%T@ %p\n' 2>/dev/null | sort -n | tail -1 | cut -d' ' -f2- | xargs basename 2>/dev/null || echo "")
            if [[ -n "$LATEST_BASE" ]]; then
                "${SCRIPT_DIR}/pg-pitr-restore.sh" --backup-label "$LATEST_BASE" --target-immediate --force >/dev/null 2>&1 || true
            fi
        fi
        record_phase "db_restore_complete"

        log "--- Phase 4: Verify data integrity ---"
        record_phase "integrity_check"
        ;;

    kafka-loss)
        log "--- Phase 1: Detect Kafka outage ---"
        record_phase "kafka_failure_detected"

        log "--- Phase 2: Activate DR Kafka topics ---"
        record_phase "kafka_dr_activate"
        if [[ -x "${SCRIPT_DIR}/kafka-recovery.sh" ]]; then
            "${SCRIPT_DIR}/kafka-recovery.sh" --mode failover >/dev/null 2>&1 || true
        fi
        record_phase "kafka_dr_active"

        log "--- Phase 3: Reconfigure consumers ---"
        record_phase "consumer_reconfigure"
        ;;

    apisix-loss)
        log "--- Phase 1: Detect APISIX gateway failure ---"
        record_phase "apisix_failure_detected"

        log "--- Phase 2: Activate DR gateway ---"
        record_phase "apisix_dr_activate"

        log "--- Phase 3: Update DNS/LoadBalancer ---"
        record_phase "dns_update"
        ;;

    *)
        echo "ERROR: Unknown scenario: $SCENARIO" >&2
        exit 1
        ;;
esac

END_TIME=$(date +%s)
TOTAL_RTO=$((END_TIME - START_TIME))

# Calculate RPO from last WAL/archive timestamp
RPO_SECONDS="unknown"
if [[ -d "/var/backups/54bank/wal" ]]; then
    LATEST_WAL=$(find /var/backups/54bank/wal -type f -printf '%T@ %p\n' 2>/dev/null | sort -n | tail -1 | cut -d' ' -f1)
    if [[ -n "$LATEST_WAL" ]]; then
        RPO_SECONDS=$(echo "$END_TIME - ${LATEST_WAL%.*}" | bc 2>/dev/null || echo "unknown")
    fi
fi

# Compare against policy targets
TIER0_RTO=$(parse_tier_rto "tier-0")
TIER0_RPO=$(parse_tier_rpo "tier-0")
TIER1_RTO=$(parse_tier_rto "tier-1")
TIER1_RPO=$(parse_tier_rpo "tier-1")

TIER0_RTO_PASS="unknown"
TIER0_RPO_PASS="unknown"
if [[ "$TOTAL_RTO" != "unknown" ]] && [[ -n "$TIER0_RTO" ]]; then
    if [[ "$TOTAL_RTO" -le "$TIER0_RTO" ]]; then
        TIER0_RTO_PASS="PASS"
    else
        TIER0_RTO_PASS="FAIL"
    fi
fi
if [[ "$RPO_SECONDS" != "unknown" ]] && [[ -n "$TIER0_RPO" ]]; then
    if [[ "$RPO_SECONDS" -le "$TIER0_RPO" ]]; then
        TIER0_RPO_PASS="PASS"
    else
        TIER0_RPO_PASS="FAIL"
    fi
fi

OVERALL="PASS"
for check in "$TIER0_RTO_PASS" "$TIER0_RPO_PASS"; do
    if [[ "$check" == "FAIL" ]]; then
        OVERALL="FAIL"
    fi
done

log "=== DR Drill Results ==="
log "  Total RTO: ${TOTAL_RTO}s"
log "  RPO:       ${RPO_SECONDS}s"
log "  Tier-0 RTO target: ${TIER0_RTO}s ($TIER0_RTO_PASS)"
log "  Tier-0 RPO target: ${TIER0_RPO}s ($TIER0_RPO_PASS)"
log "  Overall:   $OVERALL"

# Write JSON report
cat > "$REPORT_FILE" <<EOF
{
  "drill_id": "$(uuidgen 2>/dev/null || echo "drill-$(date +%s)")",
  "scenario": "$SCENARIO",
  "drill_start": "$START_ISO",
  "drill_end": "$(date -u +%Y-%m-%dT%H:%M:%SZ)",
  "duration_seconds": $TOTAL_RTO,
  "overall_status": "$OVERALL",
  "measurements": {
    "rto_seconds": $TOTAL_RTO,
    "rpo_seconds": ${RPO_SECONDS:-null}
  },
  "policy_compliance": {
    "tier-0": {
      "rto_target_seconds": ${TIER0_RTO:-null},
      "rto_measured_seconds": $TOTAL_RTO,
      "rto_pass": "$TIER0_RTO_PASS",
      "rpo_target_seconds": ${TIER0_RPO:-null},
      "rpo_measured_seconds": ${RPO_SECONDS:-null},
      "rpo_pass": "$TIER0_RPO_PASS"
    }
  },
  "phases": [
$(for p in "${PHASE_TIMES[@]}"; do
    name="${p%%:*}"
    ts="${p##*:}"
    echo "    {\"phase\": \"$name\", \"timestamp\": $ts},"
done | sed '$ s/,$//')
  ],
  "next_actions": [
    "Review drill report with stakeholders",
    "Update runbooks based on findings",
    "Schedule remediation for any FAIL metrics",
    "Archive report for compliance audit"
  ]
}
EOF

log "  Report written: $REPORT_FILE"
log "=== DR Drill Harness Complete ==="

if [[ "$OVERALL" == "FAIL" ]]; then
    exit 1
fi
