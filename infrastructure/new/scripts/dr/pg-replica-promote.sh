#!/bin/bash
# 54Bank PostgreSQL Replica Promotion Script
# Safely promotes a standby replica to primary during DR failover.
# Includes pre-checks, promotion, and post-promotion verification.
#
# Usage:
#   pg-replica-promote.sh [--force] [--new-primary-host HOST] [--old-primary-host HOST]

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

# Configuration
NEW_PRIMARY_HOST="${NEW_PRIMARY_HOST:-localhost}"
NEW_PRIMARY_PORT="${NEW_PRIMARY_PORT:-5432}"
NEW_PRIMARY_USER="${NEW_PRIMARY_USER:-postgres}"
OLD_PRIMARY_HOST="${OLD_PRIMARY_HOST:-}"
OLD_PRIMARY_PORT="${OLD_PRIMARY_PORT:-5432}"
PG_VERSION="${PG_VERSION:-16}"
FORCE=false

usage() {
    cat <<EOF
Usage: $(basename "$0") [OPTIONS]

  --new-primary-host HOST   Host of the standby to promote (default: localhost)
  --new-primary-port PORT   Port of the standby (default: 5432)
  --old-primary-host HOST   Host of the failed primary (optional, for safety check)
  --old-primary-port PORT   Port of the old primary (default: 5432)
  --force                   Skip old-primary connectivity check
  --help                    Show this help
EOF
    exit 1
}

while [[ $# -gt 0 ]]; do
    case "$1" in
        --new-primary-host) NEW_PRIMARY_HOST="$2"; shift 2 ;;
        --new-primary-port) NEW_PRIMARY_PORT="$2"; shift 2 ;;
        --old-primary-host) OLD_PRIMARY_HOST="$2"; shift 2 ;;
        --old-primary-port) OLD_PRIMARY_PORT="$2"; shift 2 ;;
        --force) FORCE=true; shift ;;
        --help) usage ;;
        *) echo "Unknown option: $1" >&2; usage ;;
    esac
done

START_TIME=$(date +%s)
echo "[$(date -u +%Y-%m-%dT%H:%M:%SZ)] === PG Replica Promotion Start ==="
echo "  New primary candidate: ${NEW_PRIMARY_HOST}:${NEW_PRIMARY_PORT}"
echo "  Old primary: ${OLD_PRIMARY_HOST:-<not specified>}"

# Step 1: Verify new primary is in standby mode
echo "[$(date)] Checking standby status on ${NEW_PRIMARY_HOST} ..."
STANDBY_CHECK=$(PGPASSWORD="${DB_PASSWORD}" psql -h "$NEW_PRIMARY_HOST" -p "$NEW_PRIMARY_PORT" -U "$NEW_PRIMARY_USER" -Atc "SELECT pg_is_in_recovery();" 2>/dev/null || echo "")
if [[ "$STANDBY_CHECK" != "t" ]]; then
    if [[ "$STANDBY_CHECK" == "f" ]]; then
        echo "WARNING: ${NEW_PRIMARY_HOST} is already in primary mode."
        read -rp "Continue anyway? [y/N]: " confirm
        [[ "$confirm" =~ ^[Yy]$ ]] || exit 1
    else
        echo "ERROR: Cannot connect to ${NEW_PRIMARY_HOST}:${NEW_PRIMARY_PORT} or query failed" >&2
        exit 1
    fi
fi
echo "[$(date)] Standby mode confirmed"

# Step 2: Check replication lag
echo "[$(date)] Checking replication lag ..."
LAG_BYTES=$(PGPASSWORD="${DB_PASSWORD}" psql -h "$NEW_PRIMARY_HOST" -p "$NEW_PRIMARY_PORT" -U "$NEW_PRIMARY_USER" -Atc "
SELECT COALESCE(pg_wal_lsn_diff(pg_last_wal_receive_lsn(), pg_last_wal_replay_lsn()), 0);
" 2>/dev/null || echo "unknown")

if [[ "$LAG_BYTES" != "unknown" ]] && [[ "$LAG_BYTES" -gt 1048576 ]]; then
    echo "WARNING: Replication lag is ${LAG_BYTES} bytes (>1MB)"
    read -rp "Promotion may lose data. Continue? [y/N]: " confirm
    [[ "$confirm" =~ ^[Yy]$ ]] || exit 1
elif [[ "$LAG_BYTES" != "unknown" ]]; then
    echo "[$(date)] Replication lag: ${LAG_BYTES} bytes — acceptable"
fi

# Step 3: Verify old primary is unreachable (safety check)
if [[ -n "$OLD_PRIMARY_HOST" ]] && [[ "$FORCE" != true ]]; then
    echo "[$(date)] Checking old primary ${OLD_PRIMARY_HOST} ..."
    if pg_isready -h "$OLD_PRIMARY_HOST" -p "$OLD_PRIMARY_PORT" -U "$NEW_PRIMARY_USER" >/dev/null 2>&1; then
        echo "ERROR: Old primary ${OLD_PRIMARY_HOST} is still reachable!" >&2
        echo "Use --force to override (risk of split-brain)." >&2
        exit 1
    fi
    echo "[$(date)] Old primary confirmed unreachable"
fi

# Step 4: Promote standby
echo "[$(date)] Promoting ${NEW_PRIMARY_HOST} to primary ..."
if [[ "$NEW_PRIMARY_HOST" == "localhost" ]] || [[ "$NEW_PRIMARY_HOST" == "127.0.0.1" ]]; then
    # Local promotion via pg_ctl
    if ! pg_ctl promote -D "${PGDATA:-/var/lib/postgresql/${PG_VERSION}/main}" 2>/dev/null; then
        # Fallback to SQL promotion
        PGPASSWORD="${DB_PASSWORD}" psql -h "$NEW_PRIMARY_HOST" -p "$NEW_PRIMARY_PORT" -U "$NEW_PRIMARY_USER" -c "SELECT pg_promote();" >/dev/null
    fi
else
    # Remote promotion via SQL
    PGPASSWORD="${DB_PASSWORD}" psql -h "$NEW_PRIMARY_HOST" -p "$NEW_PRIMARY_PORT" -U "$NEW_PRIMARY_USER" -c "SELECT pg_promote();" >/dev/null
fi
echo "[$(date)] Promotion command issued"

# Step 5: Wait for promotion to complete
MAX_WAIT=120
ELAPSED=0
PROMOTED=false
echo "[$(date)] Waiting for promotion to complete ..."
while [[ $ELAPSED -lt $MAX_WAIT ]]; do
    sleep 2
    ELAPSED=$((ELAPSED + 2))

    RECOVERY_STATUS=$(PGPASSWORD="${DB_PASSWORD}" psql -h "$NEW_PRIMARY_HOST" -p "$NEW_PRIMARY_PORT" -U "$NEW_PRIMARY_USER" -Atc "SELECT pg_is_in_recovery();" 2>/dev/null || echo "")
    if [[ "$RECOVERY_STATUS" == "f" ]]; then
        PROMOTED=true
        break
    fi
done

if [[ "$PROMOTED" != true ]]; then
    echo "ERROR: Promotion did not complete within ${MAX_WAIT}s" >&2
    exit 1
fi

END_TIME=$(date +%s)
DURATION=$((END_TIME - START_TIME))

# Step 6: Post-promotion verification
echo "[$(date)] Running post-promotion checks ..."

# 6a: Verify write capability
WRITE_TEST=$(PGPASSWORD="${DB_PASSWORD}" psql -h "$NEW_PRIMARY_HOST" -p "$NEW_PRIMARY_PORT" -U "$NEW_PRIMARY_USER" -Atc "
CREATE TABLE IF NOT EXISTS _dr_promotion_test (id serial PRIMARY KEY, ts timestamptz DEFAULT now());
INSERT INTO _dr_promotion_test DEFAULT VALUES RETURNING id;
" 2>/dev/null || echo "")
if [[ -n "$WRITE_TEST" ]]; then
    echo "[$(date)] Write test passed (id=$WRITE_TEST)"
else
    echo "WARNING: Write test failed — instance may still be read-only" >&2
fi

# 6b: Verify connections
CONN_COUNT=$(PGPASSWORD="${DB_PASSWORD}" psql -h "$NEW_PRIMARY_HOST" -p "$NEW_PRIMARY_PORT" -U "$NEW_PRIMARY_USER" -Atc "SELECT count(*) FROM pg_stat_activity;" 2>/dev/null || echo "0")
echo "[$(date)] Active connections: $CONN_COUNT"

# 6c: Database list
DB_LIST=$(PGPASSWORD="${DB_PASSWORD}" psql -h "$NEW_PRIMARY_HOST" -p "$NEW_PRIMARY_PORT" -U "$NEW_PRIMARY_USER" -Atc "SELECT datname FROM pg_database WHERE datistemplate=false;" 2>/dev/null || echo "")
echo "[$(date)] Databases: $(echo $DB_LIST | tr '\n' ' ')"

echo ""
echo "[$(date -u +%Y-%m-%dT%H:%M:%SZ)] === PG Promotion Complete ==="
echo "  Host:     ${NEW_PRIMARY_HOST}:${NEW_PRIMARY_PORT}"
echo "  Duration: ${DURATION}s"
echo ""
echo "Next steps:"
echo "  1. Update connection strings (DNS / ConfigMaps / env vars)"
echo "  2. Reconfigure old primary as new standby (if recoverable)"
echo "  3. Update monitoring targets"
echo "  4. Notify on-call team"
