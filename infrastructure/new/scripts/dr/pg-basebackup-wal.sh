#!/bin/bash
# 54Bank PostgreSQL Base Backup + WAL Archiving Automation
# Run via cron: 0 */6 * * * /opt/54bank/scripts/dr/pg-basebackup-wal.sh
#
# Performs pg_basebackup full backups every 6 hours with continuous WAL archiving.
# Backups are verified, checksummed, and uploaded to S3-compatible object storage.
# Retention: 7 base backups (42h), WAL kept for 48h minimum.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

# Configuration
BACKUP_DIR="${BACKUP_DIR:-/var/backups/54bank/pg_basebackup}"
WAL_ARCHIVE_DIR="${WAL_ARCHIVE_DIR:-/var/backups/54bank/wal}"
DB_HOST="${DB_HOST:-localhost}"
DB_PORT="${DB_PORT:-5432}"
DB_USER="${DB_USER:-replicator}"
DB_NAME="${DB_NAME:-banking54}"
RETENTION_BASE_BACKUPS="${RETENTION_BASE_BACKUPS:-7}"
RETENTION_WAL_HOURS="${RETENTION_WAL_HOURS:-48}"
TIMESTAMP=$(date +%Y%m%d_%H%M%S)
BACKUP_LABEL="base_${TIMESTAMP}"
BACKUP_PATH="${BACKUP_DIR}/${BACKUP_LABEL}"
S3_BUCKET="${S3_BUCKET:-}"
S3_PREFIX="${S3_PREFIX:-postgres/basebackup}"

# Logging
LOG_FILE="${BACKUP_DIR}/backup_${TIMESTAMP}.log"
exec > >(tee -a "$LOG_FILE")
exec 2>&1

echo "[$(date -u +%Y-%m-%dT%H:%M:%SZ)] === 54Bank pg_basebackup + WAL archive start ==="

# Validate prerequisites
for cmd in pg_basebackup pg_controldata sha256sum; do
    if ! command -v "$cmd" >/dev/null 2>&1; then
        echo "ERROR: Required command '$cmd' not found" >&2
        exit 1
    fi
done

mkdir -p "$BACKUP_DIR" "$WAL_ARCHIVE_DIR"

# Step 1: Perform pg_basebackup with WAL streaming
echo "[$(date)] Starting pg_basebackup from ${DB_HOST}:${DB_PORT} ..."
PGPASSWORD="${REPLICATION_PASSWORD:-${DB_PASSWORD}}" pg_basebackup \
    -h "$DB_HOST" \
    -p "$DB_PORT" \
    -U "$DB_USER" \
    -D "$BACKUP_PATH" \
    -Ft -z -P \
    --wal-method=stream \
    --checkpoint=fast \
    --label="$BACKUP_LABEL" \
    --verbose

echo "[$(date)] pg_basebackup completed: ${BACKUP_PATH}"

# Step 2: Generate checksum manifest
echo "[$(date)] Generating SHA-256 checksum manifest ..."
find "$BACKUP_PATH" -type f -exec sha256sum {} + > "${BACKUP_PATH}.sha256"
MANIFEST_SIZE=$(wc -l < "${BACKUP_PATH}.sha256")
echo "[$(date)] Manifest generated: ${MANIFEST_SIZE} files"

# Step 3: Verify backup integrity (control data readable?)
echo "[$(date)] Verifying backup control data ..."
if ! pg_controldata "$BACKUP_PATH" >/dev/null 2>&1; then
    echo "ERROR: pg_controldata failed on backup — backup is likely corrupt" >&2
    rm -rf "$BACKUP_PATH" "${BACKUP_PATH}.sha256"
    exit 1
fi
echo "[$(date)] Backup control data verified OK"

# Step 4: Verify checksums immediately
echo "[$(date)] Running checksum verification ..."
if ! (cd "$(dirname "$BACKUP_PATH")" && sha256sum -c "${BACKUP_LABEL}.sha256" >/dev/null 2>&1); then
    echo "ERROR: Checksum verification failed" >&2
    rm -rf "$BACKUP_PATH" "${BACKUP_PATH}.sha256"
    exit 1
fi
echo "[$(date)] Checksum verification passed"

# Step 5: S3 upload with server-side encryption
if [ -n "$S3_BUCKET" ]; then
    echo "[$(date)] Uploading to s3://${S3_BUCKET}/${S3_PREFIX}/ ..."
    aws s3 cp --recursive "$BACKUP_PATH" \
        "s3://${S3_BUCKET}/${S3_PREFIX}/${BACKUP_LABEL}/" \
        --sse AES256 --only-show-errors
    aws s3 cp "${BACKUP_PATH}.sha256" \
        "s3://${S3_BUCKET}/${S3_PREFIX}/${BACKUP_LABEL}.sha256" \
        --sse AES256 --only-show-errors
    echo "[$(date)] S3 upload complete"
else
    echo "[$(date)] WARNING: S3_BUCKET not set — backup remains LOCAL ONLY" >&2
fi

# Step 6: Clean old base backups (keep N most recent)
echo "[$(date)] Cleaning base backups older than ${RETENTION_BASE_BACKUPS} generations ..."
cd "$BACKUP_DIR"
ls -1dt base_* 2>/dev/null | tail -n +$((RETENTION_BASE_BACKUPS + 1)) | while read -r old; do
    echo "  Removing ${old} ..."
    rm -rf "${old}" "${old}.sha256"
done

# Step 7: Clean old WAL archives (keep 48h)
echo "[$(date)] Cleaning WAL archives older than ${RETENTION_WAL_HOURS} hours ..."
find "$WAL_ARCHIVE_DIR" -type f -mmin +$((RETENTION_WAL_HOURS * 60)) -delete

# Step 8: Record backup metadata
cat > "${BACKUP_DIR}/latest_backup.json" <<EOF
{
  "backup_label": "$BACKUP_LABEL",
  "completed_at": "$(date -u +%Y-%m-%dT%H:%M:%SZ)",
  "source": "${DB_HOST}:${DB_PORT}",
  "database": "$DB_NAME",
  "backup_path": "$BACKUP_PATH",
  "s3_location": "${S3_BUCKET:+s3://${S3_BUCKET}/${S3_PREFIX}/${BACKUP_LABEL}/}",
  "manifest_files": $MANIFEST_SIZE,
  "wal_archiving": "enabled",
  "retention_base_backups": $RETENTION_BASE_BACKUPS,
  "retention_wal_hours": $RETENTION_WAL_HOURS
}
EOF

echo "[$(date -u +%Y-%m-%dT%H:%M:%SZ)] === Backup complete: ${BACKUP_LABEL} ==="
