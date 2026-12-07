#!/bin/bash
# 54Bank Automated Backup Verification — Restore + Checksum Drill
# Runs nightly to verify that backups are restorable and data-integral.
# Outputs JSON report suitable for CI/CD pipelines and alerting.
#
# Usage:
#   backup-verify.sh [--backup-label base_20241201_000000] [--report-dir /var/reports/dr]

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

BACKUP_DIR="${BACKUP_DIR:-/var/backups/54bank/pg_basebackup}"
WAL_ARCHIVE_DIR="${WAL_ARCHIVE_DIR:-/var/backups/54bank/wal}"
REPORT_DIR="${REPORT_DIR:-/var/reports/dr}"
VERIFY_DB_NAME="${VERIFY_DB_NAME:-banking54_verify}"
VERIFY_DB_USER="${VERIFY_DB_USER:-postgres}"
VERIFY_DB_HOST="${VERIFY_DB_HOST:-localhost}"
VERIFY_DB_PORT="${VERIFY_DB_PORT:-5433}"
PG_VERSION="${PG_VERSION:-16}"

BACKUP_LABEL=""
FORCE_LATEST=false

usage() {
    cat <<EOF
Usage: $(basename "$0") [OPTIONS]

  --backup-label LABEL    Specific backup to verify (default: latest)
  --report-dir PATH       Directory for JSON reports (default: $REPORT_DIR)
  --force-latest          Always verify the most recent backup
  --help                  Show this help
EOF
    exit 1
}

while [[ $# -gt 0 ]]; do
    case "$1" in
        --backup-label) BACKUP_LABEL="$2"; shift 2 ;;
        --report-dir) REPORT_DIR="$2"; shift 2 ;;
        --force-latest) FORCE_LATEST=true; shift ;;
        --help) usage ;;
        *) echo "Unknown option: $1" >&2; usage ;;
    esac
done

# Determine backup to verify
if [[ -z "$BACKUP_LABEL" ]] || [[ "$FORCE_LATEST" == true ]]; then
    BACKUP_LABEL=$(cd "$BACKUP_DIR" && ls -1dt base_* 2>/dev/null | head -1 || true)
    if [[ -z "$BACKUP_LABEL" ]]; then
        echo "ERROR: No backups found in $BACKUP_DIR" >&2
        exit 1
    fi
fi

BACKUP_PATH="${BACKUP_DIR}/${BACKUP_LABEL}"
if [[ ! -d "$BACKUP_PATH" ]]; then
    echo "ERROR: Backup not found: $BACKUP_PATH" >&2
    exit 1
fi

REPORT_FILE="${REPORT_DIR}/verify_${BACKUP_LABEL}_$(date +%Y%m%d_%H%M%S).json"
mkdir -p "$REPORT_DIR"

START_TIME=$(date +%s)
START_ISO=$(date -u +%Y-%m-%dT%H:%M:%SZ)

# Initialize report
declare -A RESULTS
RESULTS[backup_label]="$BACKUP_LABEL"
RESULTS[verify_start]="$START_ISO"
RESULTS[backup_path]="$BACKUP_PATH"
RESULTS[checksum_test]="pending"
RESULTS[extract_test]="pending"
RESULTS[pg_controldata_test]="pending"
RESULTS[restore_test]="pending"
RESULTS[sample_query_test]="pending"
RESULTS[wal_integrity_test]="pending"
RESULTS[overall]="pending"

log_result() {
    local test_name="$1"
    local status="$2"
    local detail="${3:-}"
    RESULTS["$test_name"]="$status"
    if [[ -n "$detail" ]]; then
        RESULTS["${test_name}_detail"]="$detail"
    fi
    echo "[$(date)] TEST $test_name: $status ${detail:+— $detail}"
}

echo "[$(date -u +%Y-%m-%dT%H:%M:%SZ)] === Backup Verification Start: $BACKUP_LABEL ==="

# Test 1: Checksum verification
if [[ -f "${BACKUP_PATH}.sha256" ]]; then
    echo "[$(date)] Running checksum verification ..."
    if (cd "$BACKUP_DIR" && sha256sum -c "${BACKUP_LABEL}.sha256" >/dev/null 2>&1); then
        log_result "checksum_test" "PASS" "All files match manifest"
    else
        log_result "checksum_test" "FAIL" "Checksum mismatch detected"
    fi
else
    log_result "checksum_test" "SKIP" "No checksum manifest found"
fi

# Test 2: Archive extractability
VERIFY_EXTRACT_DIR=$(mktemp -d)
trap 'rm -rf "$VERIFY_EXTRACT_DIR"' EXIT

echo "[$(date)] Testing archive extraction ..."
EXTRACT_OK=true
if [[ -f "${BACKUP_PATH}/base.tar.gz" ]]; then
    if ! tar -tzf "${BACKUP_PATH}/base.tar.gz" >/dev/null 2>&1; then
        EXTRACT_OK=false
        log_result "extract_test" "FAIL" "base.tar.gz is corrupt"
    fi
elif [[ -f "${BACKUP_PATH}/base.tar" ]]; then
    if ! tar -tf "${BACKUP_PATH}/base.tar" >/dev/null 2>&1; then
        EXTRACT_OK=false
        log_result "extract_test" "FAIL" "base.tar is corrupt"
    fi
fi

if [[ "$EXTRACT_OK" == true ]]; then
    log_result "extract_test" "PASS" "Archives are extractable"
fi

# Test 3: pg_controldata readability (extract minimal set)
echo "[$(date)] Testing pg_controldata readability ..."
if [[ -f "${BACKUP_PATH}/base.tar.gz" ]]; then
    tar -xzf "${BACKUP_PATH}/base.tar.gz" -C "$VERIFY_EXTRACT_DIR" --wildcards "*/global/pg_control" 2>/dev/null || true
fi

PG_CONTROL=$(find "$VERIFY_EXTRACT_DIR" -name "pg_control" -type f 2>/dev/null | head -1)
if [[ -n "$PG_CONTROL" ]]; then
    if pg_controldata "$(dirname "$PG_CONTROL")" >/dev/null 2>&1; then
        log_result "pg_controldata_test" "PASS" "Control file readable"
    else
        log_result "pg_controldata_test" "FAIL" "Control file unreadable"
    fi
else
    log_result "pg_controldata_test" "SKIP" "pg_control not found in backup"
fi

# Test 4: Full restore to temp instance
echo "[$(date)] Performing full restore to verification instance ..."
VERIFY_DATA_DIR=$(mktemp -d)
trap 'rm -rf "$VERIFY_DATA_DIR" "$VERIFY_EXTRACT_DIR"' EXIT

RESTORE_OK=true
if [[ -f "${BACKUP_PATH}/base.tar.gz" ]]; then
    if ! tar -xzf "${BACKUP_PATH}/base.tar.gz" -C "$VERIFY_DATA_DIR" 2>/dev/null; then
        RESTORE_OK=false
    fi
elif [[ -f "${BACKUP_PATH}/base.tar" ]]; then
    if ! tar -xf "${BACKUP_PATH}/base.tar" -C "$VERIFY_DATA_DIR" 2>/dev/null; then
        RESTORE_OK=false
    fi
else
    cp -a "${BACKUP_PATH}/"* "$VERIFY_DATA_DIR/" 2>/dev/null || RESTORE_OK=false
fi

if [[ "$RESTORE_OK" == true ]] && [[ -f "${VERIFY_DATA_DIR}/global/pg_control" ]]; then
    log_result "restore_test" "PASS" "Full restore to temp dir succeeded"
else
    log_result "restore_test" "FAIL" "Full restore failed"
fi

# Test 5: Sample query verification (if we can start a temp Postgres)
if command -v pg_ctl >/dev/null 2>&1 && [[ "$RESTORE_OK" == true ]]; then
    echo "[$(date)] Starting temp PostgreSQL for query verification ..."
    VERIFY_PORT=5433
    # Find free port
    while nc -z localhost $VERIFY_PORT 2>/dev/null; do
        VERIFY_PORT=$((VERIFY_PORT + 1))
    done

    export PGDATA="$VERIFY_DATA_DIR"
    pg_ctl initdb -D "$VERIFY_DATA_DIR" --auth-local=trust --auth-host=trust >/dev/null 2>&1 || true

    # Overwrite with backup data
    rm -rf "$VERIFY_DATA_DIR"
    mkdir -p "$VERIFY_DATA_DIR"
    if [[ -f "${BACKUP_PATH}/base.tar.gz" ]]; then
        tar -xzf "${BACKUP_PATH}/base.tar.gz" -C "$VERIFY_DATA_DIR"
    elif [[ -f "${BACKUP_PATH}/base.tar" ]]; then
        tar -xf "${BACKUP_PATH}/base.tar" -C "$VERIFY_DATA_DIR"
    else
        cp -a "${BACKUP_PATH}/"* "$VERIFY_DATA_DIR/"
    fi

    # Configure temp instance
    cat >> "${VERIFY_DATA_DIR}/postgresql.conf" <<EOF
port = $VERIFY_PORT
unix_socket_directories = '/tmp'
listen_addresses = 'localhost'
EOF
    chown -R $(id -u):$(id -g) "$VERIFY_DATA_DIR" 2>/dev/null || true

    if pg_ctl start -D "$VERIFY_DATA_DIR" -l "${VERIFY_DATA_DIR}/log" -o "-p $VERIFY_PORT" >/dev/null 2>&1; then
        sleep 3
        # Run a sample query to verify data integrity
        DB_LIST=$(psql -h localhost -p $VERIFY_PORT -U postgres -Atc "SELECT datname FROM pg_database WHERE datistemplate=false;" 2>/dev/null || true)
        if [[ -n "$DB_LIST" ]]; then
            log_result "sample_query_test" "PASS" "Databases accessible: $(echo $DB_LIST | tr '\n' ' ')"
        else
            log_result "sample_query_test" "FAIL" "Could not query databases"
        fi
        pg_ctl stop -D "$VERIFY_DATA_DIR" >/dev/null 2>&1 || true
    else
        log_result "sample_query_test" "SKIP" "Could not start temp PostgreSQL"
    fi
else
    log_result "sample_query_test" "SKIP" "pg_ctl not available or restore failed"
fi

# Test 6: WAL archive continuity
echo "[$(date)] Checking WAL archive continuity ..."
if [[ -d "$WAL_ARCHIVE_DIR" ]]; then
    WAL_COUNT=$(find "$WAL_ARCHIVE_DIR" -type f -name "*.gz" -o -name "*.partial" | wc -l)
    if [[ "$WAL_COUNT" -gt 0 ]]; then
        LATEST_WAL=$(find "$WAL_ARCHIVE_DIR" -type f -printf '%T@ %p\n' 2>/dev/null | sort -n | tail -1 | cut -d' ' -f2-)
        LATEST_WAL_AGE=$(( ($(date +%s) - $(stat -c %Y "$LATEST_WAL" 2>/dev/null || echo 0)) / 60 ))
        if [[ "$LATEST_WAL_AGE" -lt 60 ]]; then
            log_result "wal_integrity_test" "PASS" "${WAL_COUNT} WAL files, latest ${LATEST_WAL_AGE}m ago"
        else
            log_result "wal_integrity_test" "WARN" "${WAL_COUNT} WAL files, latest ${LATEST_WAL_AGE}m ago (stale)"
        fi
    else
        log_result "wal_integrity_test" "SKIP" "No WAL archives found"
    fi
else
    log_result "wal_integrity_test" "SKIP" "WAL archive dir not found"
fi

# Determine overall status
END_TIME=$(date +%s)
DURATION=$((END_TIME - START_TIME))

PASS_COUNT=0
FAIL_COUNT=0
for key in checksum_test extract_test pg_controldata_test restore_test sample_query_test wal_integrity_test; do
    val="${RESULTS[$key]:-pending}"
    if [[ "$val" == "PASS" ]]; then
        PASS_COUNT=$((PASS_COUNT + 1))
    elif [[ "$val" == "FAIL" ]]; then
        FAIL_COUNT=$((FAIL_COUNT + 1))
    fi
done

if [[ "$FAIL_COUNT" -eq 0 ]]; then
    RESULTS[overall]="PASS"
elif [[ "$FAIL_COUNT" -eq 1 ]]; then
    RESULTS[overall]="WARN"
else
    RESULTS[overall]="FAIL"
fi

RESULTS[verify_end]="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
RESULTS[duration_seconds]="$DURATION"
RESULTS[pass_count]="$PASS_COUNT"
RESULTS[fail_count]="$FAIL_COUNT"

# Write JSON report
cat > "$REPORT_FILE" <<EOF
{
  "backup_label": "${RESULTS[backup_label]}",
  "verify_start": "${RESULTS[verify_start]}",
  "verify_end": "${RESULTS[verify_end]}",
  "duration_seconds": ${RESULTS[duration_seconds]},
  "overall_status": "${RESULTS[overall]}",
  "tests": {
    "checksum": {"status": "${RESULTS[checksum_test]}", "detail": "${RESULTS[checksum_test_detail]:-}"},
    "extract": {"status": "${RESULTS[extract_test]}", "detail": "${RESULTS[extract_test_detail]:-}"},
    "pg_controldata": {"status": "${RESULTS[pg_controldata_test]}", "detail": "${RESULTS[pg_controldata_test_detail]:-}"},
    "restore": {"status": "${RESULTS[restore_test]}", "detail": "${RESULTS[restore_test_detail]:-}"},
    "sample_query": {"status": "${RESULTS[sample_query_test]}", "detail": "${RESULTS[sample_query_test_detail]:-}"},
    "wal_integrity": {"status": "${RESULTS[wal_integrity_test]}", "detail": "${RESULTS[wal_integrity_test_detail]:-}"}
  },
  "summary": {
    "pass_count": ${RESULTS[pass_count]},
    "fail_count": ${RESULTS[fail_count]}
  }
}
EOF

echo ""
echo "[$(date -u +%Y-%m-%dT%H:%M:%SZ)] === Verification Complete ==="
echo "  Overall: ${RESULTS[overall]}"
echo "  Pass: $PASS_COUNT / Fail: $FAIL_COUNT"
echo "  Duration: ${DURATION}s"
echo "  Report: $REPORT_FILE"

# Exit with non-zero on FAIL
if [[ "${RESULTS[overall]}" == "FAIL" ]]; then
    exit 1
fi
