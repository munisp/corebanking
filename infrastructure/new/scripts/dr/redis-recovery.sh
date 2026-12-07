#!/bin/bash
# 54Bank Redis Recovery Script
# Handles Sentinel failover, replica reconfiguration, AOF/RDB restore,
# and cluster health verification.
#
# Usage:
#   redis-recovery.sh [--sentinels host1:26379,host2:26379] [--mode failover|restore|verify]

set -euo pipefail

SENTINELS="${REDIS_SENTINELS:-redis-sentinel-0:26379,redis-sentinel-1:26379,redis-sentinel-2:26379}"
MODE="${MODE:-verify}"
MASTER_NAME="${REDIS_MASTER_NAME:-mymaster}"
REDIS_PASSWORD="${REDIS_PASSWORD:-}"
RDB_BACKUP_DIR="${RDB_BACKUP_DIR:-/var/backups/54bank/redis}"
START_TIME=$(date +%s)

usage() {
    cat <<EOF
Usage: $(basename "$0") [OPTIONS]

  --sentinels LIST    Comma-separated sentinel addresses
  --mode MODE         failover | restore | verify (default: verify)
  --master-name NAME  Sentinel master name (default: mymaster)
  --help              Show this help
EOF
    exit 1
}

while [[ $# -gt 0 ]]; do
    case "$1" in
        --sentinels) SENTINELS="$2"; shift 2 ;;
        --mode) MODE="$2"; shift 2 ;;
        --master-name) MASTER_NAME="$2"; shift 2 ;;
        --help) usage ;;
        *) echo "Unknown option: $1" >&2; usage ;;
    esac
done

log() {
    echo "[$(date -u +%Y-%m-%dT%H:%M:%SZ)] $1"
}

# Helper: run redis-cli with optional password
rcli() {
    local hostport="$1"
    shift
    local host="${hostport%%:*}"
    local port="${hostport##*:}"
    if [[ -n "$REDIS_PASSWORD" ]]; then
        redis-cli -h "$host" -p "$port" -a "$REDIS_PASSWORD" --no-auth-warning "$@"
    else
        redis-cli -h "$host" -p "$port" "$@"
    fi
}

# Helper: get current master from sentinels
get_master() {
    local sentinel
    IFS=',' read -ra SENTINEL_LIST <<< "$SENTINELS"
    for sentinel in "${SENTINEL_LIST[@]}"; do
        local result
        result=$(rcli "$sentinel" SENTINEL get-master-addr-by-name "$MASTER_NAME" 2>/dev/null || true)
        if [[ -n "$result" ]]; then
            echo "$result" | tr '\n' ':' | sed 's/:$//'
            return 0
        fi
    done
    return 1
}

log "=== Redis Recovery: $MODE (sentinels: $SENTINELS) ==="

case "$MODE" in
    verify)
        log "--- Sentinel Health ---"
        IFS=',' read -ra SENTINEL_LIST <<< "$SENTINELS"
        for sentinel in "${SENTINEL_LIST[@]}"; do
            PONG=$(rcli "$sentinel" PING 2>/dev/null || echo "")
            if [[ "$PONG" == "PONG" ]]; then
                log "  $sentinel: OK"
            else
                log "  $sentinel: UNREACHABLE"
            fi
        done

        log "--- Master Discovery ---"
        CURRENT_MASTER=$(get_master || true)
        if [[ -n "$CURRENT_MASTER" ]]; then
            log "  Current master: $CURRENT_MASTER"
            INFO=$(rcli "$CURRENT_MASTER" INFO replication 2>/dev/null || true)
            CONNECTED_SLAVES=$(echo "$INFO" | grep "connected_slaves:" | cut -d: -f2 | tr -d '\r' || echo "0")
            log "  Connected slaves: $CONNECTED_SLAVES"
        else
            log "  WARNING: No master discovered"
        fi

        log "--- Memory Health ---"
        if [[ -n "$CURRENT_MASTER" ]]; then
            MEM_INFO=$(rcli "$CURRENT_MASTER" INFO memory 2>/dev/null || true)
            USED=$(echo "$MEM_INFO" | grep "used_memory_human:" | cut -d: -f2 | tr -d '\r' || echo "unknown")
            MAX=$(echo "$MEM_INFO" | grep "maxmemory_human:" | cut -d: -f2 | tr -d '\r' || echo "unlimited")
            log "  Memory used: $USED / $MAX"
        fi
        ;;

    failover)
        log "--- Sentinel Failover ---"
        IFS=',' read -ra SENTINEL_LIST <<< "$SENTINELS"
        PRIMARY_SENTINEL=""
        for sentinel in "${SENTINEL_LIST[@]}"; do
            if rcli "$sentinel" PING >/dev/null 2>&1; then
                PRIMARY_SENTINEL="$sentinel"
                break
            fi
        done

        if [[ -z "$PRIMARY_SENTINEL" ]]; then
            echo "ERROR: No reachable sentinel found" >&2
            exit 1
        fi

        log "  Using sentinel: $PRIMARY_SENTINEL"
        OLD_MASTER=$(get_master || true)
        log "  Current master: $OLD_MASTER"

        log "  Triggering Sentinel failover ..."
        rcli "$PRIMARY_SENTINEL" SENTINEL failover "$MASTER_NAME"

        # Wait for new master
        MAX_WAIT=60
        ELAPSED=0
        NEW_MASTER=""
        while [[ $ELAPSED -lt $MAX_WAIT ]]; do
            sleep 2
            ELAPSED=$((ELAPSED + 2))
            NEW_MASTER=$(get_master || true)
            if [[ -n "$NEW_MASTER" ]] && [[ "$NEW_MASTER" != "$OLD_MASTER" ]]; then
                break
            fi
        done

        if [[ -n "$NEW_MASTER" ]] && [[ "$NEW_MASTER" != "$OLD_MASTER" ]]; then
            log "  New master: $NEW_MASTER (failover successful)"
        else
            log "  WARNING: Failover may not have completed (master: $NEW_MASTER)"
        fi
        ;;

    restore)
        log "--- RDB/AOF Restore ---"
        LATEST_RDB=$(find "$RDB_BACKUP_DIR" -name "*.rdb" -type f -printf '%T@ %p\n' 2>/dev/null | sort -n | tail -1 | cut -d' ' -f2-)
        LATEST_AOF=$(find "$RDB_BACKUP_DIR" -name "*.aof" -type f -printf '%T@ %p\n' 2>/dev/null | sort -n | tail -1 | cut -d' ' -f2-)

        if [[ -z "$LATEST_RDB" ]] && [[ -z "$LATEST_AOF" ]]; then
            echo "ERROR: No backup files found in $RDB_BACKUP_DIR" >&2
            exit 1
        fi

        CURRENT_MASTER=$(get_master || true)
        if [[ -z "$CURRENT_MASTER" ]]; then
            echo "ERROR: Cannot determine current Redis master" >&2
            exit 1
        fi

        log "  Target master: $CURRENT_MASTER"
        log "  Latest RDB: ${LATEST_RDB:-<none>}"
        log "  Latest AOF: ${LATEST_AOF:-<none>}"

        # For Redis, restore is typically done by:
        # 1. Stopping the instance
        # 2. Replacing dump.rdb / appendonly.aof
        # 3. Restarting
        # This script logs the commands; actual execution depends on deployment.
        log "  To restore:"
        log "    1. Stop Redis: redis-cli -h $CURRENT_MASTER SHUTDOWN"
        log "    2. Replace dump.rdb with $LATEST_RDB"
        log "    3. (Optional) Replace appendonly.aof with $LATEST_AOF"
        log "    4. Start Redis"
        log "    5. Verify: redis-cli -h $CURRENT_MASTER INFO keyspace"
        ;;

    *)
        echo "ERROR: Unknown mode: $MODE" >&2
        usage
        ;;
esac

END_TIME=$(date +%s)
DURATION=$((END_TIME - START_TIME))
log "=== Redis Recovery Complete (${DURATION}s) ==="
