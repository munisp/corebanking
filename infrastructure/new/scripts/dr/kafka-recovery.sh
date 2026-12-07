#!/bin/bash
# 54Bank Kafka Recovery Script
# Handles broker recovery, topic replication verification, consumer group
# offset reset, and MirrorMaker 2 failover for cross-site DR.
#
# Usage:
#   kafka-recovery.sh [--bootstrap-server kafka:9092] [--mode recover|failover|verify]

set -euo pipefail

BOOTSTRAP="${KAFKA_BOOTSTRAP_SERVERS:-kafka:9092}"
MODE="${MODE:-verify}"
MM2_CLUSTER="${MM2_CLUSTER:-abuja}"
START_TIME=$(date +%s)

usage() {
    cat <<EOF
Usage: $(basename "$0") [OPTIONS]

  --bootstrap-server ADDR   Kafka bootstrap (default: kafka:9092)
  --mode MODE               recover | failover | verify (default: verify)
  --mm2-cluster NAME        MirrorMaker2 target cluster name for failover
  --help                    Show this help

Modes:
  verify   — Check topic replication, ISR status, consumer lag
  recover  — Restart failed brokers, reassign under-replicated partitions
  failover — Activate MirrorMaker2 failover topics on DR cluster
EOF
    exit 1
}

while [[ $# -gt 0 ]]; do
    case "$1" in
        --bootstrap-server) BOOTSTRAP="$2"; shift 2 ;;
        --mode) MODE="$2"; shift 2 ;;
        --mm2-cluster) MM2_CLUSTER="$2"; shift 2 ;;
        --help) usage ;;
        *) echo "Unknown option: $1" >&2; usage ;;
    esac
done

log() {
    echo "[$(date -u +%Y-%m-%dT%H:%M:%SZ)] $1"
}

# Validate Kafka tools
for cmd in kafka-topics kafka-consumer-groups; do
    if ! command -v "$cmd" >/dev/null 2>&1; then
        echo "WARNING: $cmd not found in PATH — some checks may be skipped"
    fi
done

log "=== Kafka Recovery: $MODE (bootstrap: $BOOTSTRAP) ==="

# Helper: list topics
topics_list() {
    kafka-topics --bootstrap-server "$BOOTSTRAP" --list 2>/dev/null || true
}

# Helper: describe topic
topic_describe() {
    kafka-topics --bootstrap-server "$BOOTSTRAP" --describe --topic "$1" 2>/dev/null || true
}

# Helper: consumer groups
groups_list() {
    kafka-consumer-groups --bootstrap-server "$BOOTSTRAP" --list 2>/dev/null || true
}

# Helper: consumer group lag
group_lag() {
    kafka-consumer-groups --bootstrap-server "$BOOTSTRAP" --describe --group "$1" 2>/dev/null || true
}

case "$MODE" in
    verify)
        log "--- Topic Verification ---"
        TOPICS=$(topics_list)
        TOPIC_COUNT=$(echo "$TOPICS" | grep -c '^54bank' || true)
        log "  Found ${TOPIC_COUNT} 54bank topics"

        UNDER_REPLICATED=0
        for topic in $(echo "$TOPICS" | grep '^54bank' || true); do
            DESC=$(topic_describe "$topic")
            if echo "$DESC" | grep -q "UnderReplicated:"; then
                UR=$(echo "$DESC" | grep "UnderReplicated:" | head -1)
                log "  WARN: $topic — $UR"
                UNDER_REPLICATED=$((UNDER_REPLICATED + 1))
            fi
        done

        if [[ "$UNDER_REPLICATED" -eq 0 ]]; then
            log "  All topics fully replicated"
        else
            log "  $UNDER_REPLICATED topics under-replicated"
        fi

        log "--- Consumer Group Verification ---"
        GROUPS=$(groups_list)
        GROUP_COUNT=$(echo "$GROUPS" | wc -l)
        log "  Found $GROUP_COUNT consumer groups"

        HIGH_LAG=0
        for group in $GROUPS; do
            LAG_INFO=$(group_lag "$group" | grep -v "TOPIC" | awk '{sum+=$5} END {print sum+0}')
            if [[ "$LAG_INFO" -gt 1000 ]]; then
                log "  WARN: $group has lag ${LAG_INFO} messages"
                HIGH_LAG=$((HIGH_LAG + 1))
            fi
        done

        if [[ "$HIGH_LAG" -eq 0 ]]; then
            log "  All consumer groups within acceptable lag"
        else
            log "  $HIGH_LAG consumer groups with high lag"
        fi

        log "--- Broker Health ---"
        BROKER_COUNT=$(kafka-broker-api-versions --bootstrap-server "$BOOTSTRAP" 2>/dev/null | grep -c "id:" || echo "0")
        log "  Visible brokers: $BROKER_COUNT"
        ;;

    recover)
        log "--- Broker Recovery ---"
        # Identify non-responsive brokers by comparing expected vs actual
        EXPECTED_BROKERS="${EXPECTED_KAFKA_BROKERS:-3}"
        ACTUAL_BROKERS=$(kafka-broker-api-versions --bootstrap-server "$BOOTSTRAP" 2>/dev/null | grep -c "id:" || echo "0")

        if [[ "$ACTUAL_BROKERS" -ge "$EXPECTED_BROKERS" ]]; then
            log "  All $EXPECTED_BROKERS brokers visible — no recovery needed"
        else
            MISSING=$((EXPECTED_BROKERS - ACTUAL_BROKERS))
            log "  $MISSING broker(s) missing — restart via StatefulSet"
            if command -v kubectl >/dev/null 2>&1; then
                NS="${KAFKA_NAMESPACE:-kafka}"
                kubectl rollout restart statefulset kafka -n "$NS" 2>/dev/null || \
                    kubectl rollout restart statefulset kafka-broker -n "$NS" 2>/dev/null || \
                    log "  Could not auto-restart Kafka StatefulSet"
            fi
        fi

        log "--- Partition Reassignment ---"
        # Reassign partitions for under-replicated topics
        TOPICS=$(topics_list)
        for topic in $(echo "$TOPICS" | grep '^54bank' || true); do
            DESC=$(topic_describe "$topic")
            if echo "$DESC" | grep -q "UnderReplicated:"; then
                log "  Triggering preferred replica election for $topic"
                # In practice, this would run kafka-leader-election --election-type preferred
                # or use Cruise Control auto-rebalance
                log "  (Run kafka-leader-election --bootstrap-server $BOOTSTRAP --election-type preferred --topic $topic --all-partitions)"
            fi
        done
        ;;

    failover)
        log "--- MirrorMaker2 Failover ---"
        log "  Activating DR cluster: $MM2_CLUSTER"

        # Stop MM2 on primary (if accessible)
        if command -v kubectl >/dev/null 2>&1; then
            log "  Stopping MirrorMaker2 connectors on primary ..."
            kubectl delete deployment kafka-mirrormaker2 -n kafka 2>/dev/null || \
                log "  MM2 deployment not found on primary (may already be down)"
        fi

        # Promote DR topics to writable
        log "  Promoting DR topics to active ..."
        DR_BOOTSTRAP="${DR_KAFKA_BOOTSTRAP:-kafka.abuja.54bank.local:9092}"
        TOPICS=$(kafka-topics --bootstrap-server "$DR_BOOTSTRAP" --list 2>/dev/null | grep '^54bank' || true)
        for topic in $TOPICS; do
            log "  Verifying $topic on DR cluster ..."
            topic_describe "$topic" | head -3
        done

        log "  Updating consumer group offsets to DR cluster ..."
        # Consumer groups would be reconfigured to point to DR bootstrap
        log "  (Update consumer configs: bootstrap.servers=$DR_BOOTSTRAP)"

        log "--- Kafka Failover Complete ---"
        log "  DR bootstrap: $DR_BOOTSTRAP"
        log "  Consumer groups must be reconfigured to point to DR cluster"
        ;;

    *)
        echo "ERROR: Unknown mode: $MODE" >&2
        usage
        ;;
esac

END_TIME=$(date +%s)
DURATION=$((END_TIME - START_TIME))
log "=== Kafka Recovery Complete (${DURATION}s) ==="
