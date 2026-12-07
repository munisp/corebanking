#!/bin/bash
# 54Bank PostgreSQL Point-in-Time Recovery (PITR) Procedure
# Restores a database to a specific timestamp using pg_basebackup + WAL archives.
#
# Usage:
#   pg-pitr-restore.sh --target-time "2024-12-01T14:30:00Z" \
#                      --backup-label base_20241201_000000 \
#                      --data-dir /var/lib/postgresql/16/main
#
#   pg-pitr-restore.sh --target-xid 1234567 \
#                      --backup-label base_20241201_000000

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

# Defaults
BACKUP_DIR="${BACKUP_DIR:-/var/backups/54bank/pg_basebackup}"
WAL_ARCHIVE_DIR="${WAL_ARCHIVE_DIR:-/var/backups/54bank/wal}"
DATA_DIR="${DATA_DIR:-/var/lib/postgresql/16/main}"
DB_HOST="${DB_HOST:-localhost}"
DB_PORT="${DB_PORT:-5432}"
DB_USER="${DB_USER:-postgres}"
DB_NAME="${DB_NAME:-banking54}"
PG_VERSION="${PG_VERSION:-16}"

TARGET_TIME=""
TARGET_XID=""
TARGET_LSN=""
BACKUP_LABEL=""
FORCE=false

usage() {
    cat <<EOF
Usage: $(basename "$0") [OPTIONS]

Required:
  --backup-label LABEL    Base backup label to restore from (e.g. base_20241201_000000)

Recovery target (one of):
  --target-time ISO8601   Recover to specific timestamp (e.g. 2024-12-01T14:30:00Z)
  --target-xid XID        Recover to specific transaction ID
  --target-lsn LSN        Recover to specific Log Sequence Number
  --target-immediate      Recover as far as possible (default if none specified)

Optional:
  --data-dir PATH         PostgreSQL data directory (default: $DATA_DIR)
  --backup-dir PATH       Base backup directory (default: $BACKUP_DIR)
  --wal-dir PATH          WAL archive directory (default: $WAL_ARCHIVE_DIR)
  --force                 Skip confirmation prompts
  --help                  Show this help

Examples:
  $(basename "$0") --backup-label base_20241201_000000 --target-time "2024-12-01T14:30:00Z"
  $(basename "$0") --backup-label base_20241201_000000 --target-immediate --force
EOF
    exit 1
}

while [[ $# -gt 0 ]]; do
    case "$1" in
        --backup-label) BACKUP_LABEL="$2"; shift 2 ;;
        --target-time) TARGET_TIME="$2"; shift 2 ;;
        --target-xid) TARGET_XID="$2"; shift 2 ;;
        --target-lsn) TARGET_LSN="$2"; shift 2 ;;
        --target-immediate) TARGET_TIME=""; TARGET_XID=""; TARGET_LSN=""; shift ;;
        --data-dir) DATA_DIR="$2"; shift 2 ;;
        --backup-dir) BACKUP_DIR="$2"; shift 2 ;;
        --wal-dir) WAL_ARCHIVE_DIR="$2"; shift 2 ;;
        --force) FORCE=true; shift ;;
        --help) usage ;;
        *) echo "Unknown option: $1" >&2; usage ;;
    esac
done

if [[ -z "$BACKUP_LABEL" ]]; then
    echo "ERROR: --backup-label is required" >&2
    usage
fi

BACKUP_PATH="${BACKUP_DIR}/${BACKUP_LABEL}"
if [[ ! -d "$BACKUP_PATH" ]]; then
    echo "ERROR: Backup not found: $BACKUP_PATH" >&2
    # Try S3 fallback
    if [[ -n "${S3_BUCKET:-}" ]]; then
        echo "Attempting S3 download ..."
        mkdir -p "$BACKUP_PATH"
        aws s3 cp --recursive "s3://${S3_BUCKET}/${S3_PREFIX:-postgres/basebackup}/${BACKUP_LABEL}/" "$BACKUP_PATH/" --only-show-errors
    fi
    if [[ ! -d "$BACKUP_PATH" ]]; then
        exit 1
    fi
fi

# Verify checksum manifest
if [[ -f "${BACKUP_PATH}.sha256" ]]; then
    echo "Verifying backup checksums ..."
    if ! (cd "$BACKUP_DIR" && sha256sum -c "${BACKUP_LABEL}.sha256" >/dev/null 2>&1); then
        echo "ERROR: Checksum verification failed for backup $BACKUP_LABEL" >&2
        exit 1
    fi
    echo "Checksum verification passed"
else
    echo "WARNING: No checksum manifest found — skipping verification"
fi

# Recovery target validation
TARGET_SPEC=""
if [[ -n "$TARGET_TIME" ]]; then
    TARGET_SPEC="recovery_target_time = '$TARGET_TIME'"
    echo "Recovery target: timestamp = $TARGET_TIME"
elif [[ -n "$TARGET_XID" ]]; then
    TARGET_SPEC="recovery_target_xid = '$TARGET_XID'"
    echo "Recovery target: XID = $TARGET_XID"
elif [[ -n "$TARGET_LSN" ]]; then
    TARGET_SPEC="recovery_target_lsn = '$TARGET_LSN'"
    echo "Recovery target: LSN = $TARGET_LSN"
else
    echo "Recovery target: immediate (all available WAL)"
fi

# Confirmation
if [[ "$FORCE" != true ]]; then
    echo ""
    echo "WARNING: This will DESTROY the current data in $DATA_DIR"
    echo "PostgreSQL will be STOPPED and data replaced."
    read -rp "Type 'PITR-RESTORE' to confirm: " confirm
    if [[ "$confirm" != "PITR-RESTORE" ]]; then
        echo "Aborted."
        exit 1
    fi
fi

START_TIME=$(date +%s)
echo ""
echo "[$(date -u +%Y-%m-%dT%H:%M:%SZ)] === PITR Restore Start ==="

# Step 1: Stop PostgreSQL
echo "[$(date)] Stopping PostgreSQL ..."
if systemctl is-active --quiet postgresql@${PG_VERSION}-main 2>/dev/null || \
   systemctl is-active --quiet postgresql 2>/dev/null; then
    systemctl stop postgresql@${PG_VERSION}-main 2>/dev/null || systemctl stop postgresql
    sleep 2
fi

# Step 2: Backup current data (just in case)
if [[ -d "$DATA_DIR" ]] && [[ "$(ls -A "$DATA_DIR" 2>/dev/null)" ]]; then
    CURRENT_BACKUP="${DATA_DIR}.pre-pitr-$(date +%Y%m%d_%H%M%S)"
    echo "[$(date)] Preserving current data to ${CURRENT_BACKUP} ..."
    mv "$DATA_DIR" "$CURRENT_BACKUP"
fi

# Step 3: Extract base backup
echo "[$(date)] Extracting base backup ${BACKUP_LABEL} ..."
mkdir -p "$DATA_DIR"
if [[ -f "${BACKUP_PATH}/base.tar.gz" ]]; then
    tar -xzf "${BACKUP_PATH}/base.tar.gz" -C "$DATA_DIR"
elif [[ -f "${BACKUP_PATH}/base.tar" ]]; then
    tar -xf "${BACKUP_PATH}/base.tar" -C "$DATA_DIR"
else
    # Flat directory structure (non-tar format)
    cp -a "${BACKUP_PATH}/"* "$DATA_DIR/" 2>/dev/null || true
fi

# Step 4: Extract pg_wal if separate
echo "[$(date)] Extracting WAL backup ..."
if [[ -f "${BACKUP_PATH}/pg_wal.tar.gz" ]]; then
    mkdir -p "${DATA_DIR}/pg_wal"
    tar -xzf "${BACKUP_PATH}/pg_wal.tar.gz" -C "${DATA_DIR}/pg_wal"
elif [[ -f "${BACKUP_PATH}/pg_wal.tar" ]]; then
    mkdir -p "${DATA_DIR}/pg_wal"
    tar -xf "${BACKUP_PATH}/pg_wal.tar" -C "${DATA_DIR}/pg_wal"
fi

# Step 5: Configure recovery
echo "[$(date)] Configuring recovery ..."
cat > "${DATA_DIR}/postgresql.auto.conf" <<EOF
# PITR recovery configuration — generated by pg-pitr-restore.sh
restore_command = 'cp ${WAL_ARCHIVE_DIR}/%f %p 2>/dev/null || exit 0'
recovery_target_action = 'promote'
recovery_target_timeline = 'latest'
${TARGET_SPEC}
EOF

# Create recovery signal (PostgreSQL 12+) or recovery.conf (pre-12)
if [[ "$PG_VERSION" -ge 12 ]]; then
    touch "${DATA_DIR}/recovery.signal"
    rm -f "${DATA_DIR}/standby.signal"
else
    # Pre-12: move postgresql.auto.conf content to recovery.conf
    mv "${DATA_DIR}/postgresql.auto.conf" "${DATA_DIR}/recovery.conf"
fi

# Step 6: Set ownership
chown -R postgres:postgres "$DATA_DIR"
chmod 700 "$DATA_DIR"

# Step 7: Start PostgreSQL in recovery mode
echo "[$(date)] Starting PostgreSQL for recovery ..."
systemctl start postgresql@${PG_VERSION}-main 2>/dev/null || systemctl start postgresql

# Step 8: Monitor recovery progress
echo "[$(date)] Monitoring recovery progress ..."
MAX_WAIT=3600  # 1 hour max
ELAPSED=0
RECOVERED=false
while [[ $ELAPSED -lt $MAX_WAIT ]]; do
    sleep 5
    ELAPSED=$((ELAPSED + 5))

    # Check if recovery.signal/standby.signal has been removed (promotion complete)
    if [[ ! -f "${DATA_DIR}/recovery.signal" ]] && [[ ! -f "${DATA_DIR}/standby.signal" ]]; then
        RECOVERED=true
        break
    fi

    # Check log for recovery progress
    if systemctl is-active --quiet postgresql@${PG_VERSION}-main 2>/dev/null || \
       systemctl is-active --quiet postgresql 2>/dev/null; then
        : # still running
    else
        echo "ERROR: PostgreSQL stopped unexpectedly during recovery" >&2
        exit 1
    fi

    # Print progress every 30s
    if [[ $((ELAPSED % 30)) -eq 0 ]]; then
        echo "  ... recovery in progress (${ELAPSED}s elapsed)"
    fi
done

if [[ "$RECOVERED" != true ]]; then
    echo "ERROR: Recovery timed out after ${MAX_WAIT}s" >&2
    exit 1
fi

END_TIME=$(date +%s)
DURATION=$((END_TIME - START_TIME))

# Step 9: Post-recovery verification
echo "[$(date)] Running post-recovery verification ..."
PGPASSWORD="${DB_PASSWORD}" psql -h "$DB_HOST" -p "$DB_PORT" -U "$DB_USER" -d "$DB_NAME" <<'SQL'
SELECT
    pg_is_in_recovery() AS in_recovery,
    pg_last_xact_replay_timestamp() AS last_replay_time,
    current_timestamp AS db_time;
SQL

# Step 10: Update replica connections if this becomes new primary
if [[ -f "${DATA_DIR}/postgresql.auto.conf" ]]; then
    # Remove recovery-specific settings, keep as clean primary
    sed -i '/^restore_command/d;/^recovery_target/d;/^recovery_target_action/d' "${DATA_DIR}/postgresql.auto.conf"
fi

echo ""
echo "[$(date -u +%Y-%m-%dT%H:%M:%SZ)] === PITR Restore Complete ==="
echo "  Duration: ${DURATION}s"
echo "  Backup:   $BACKUP_LABEL"
echo "  Target:   ${TARGET_TIME:-${TARGET_XID:-${TARGET_LSN:-immediate}}}"
echo "  Data dir: $DATA_DIR"
echo ""
echo "Next steps:"
echo "  1. Verify application connectivity: psql -h $DB_HOST -p $DB_PORT -U $DB_USER -d $DB_NAME"
echo "  2. Reconfigure replicas to point to this host"
echo "  3. Update connection strings in application configs"
echo "  4. Restart dependent services in correct order"
