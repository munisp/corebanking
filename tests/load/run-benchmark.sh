#!/bin/bash
# 54Bank Load Test Benchmark Runner
# Runs all k6 suites against a configurable base URL and emits a markdown
# benchmark report with p50/p95/p99 latency, throughput, and error rate
# per endpoint. Includes pass/fail thresholds.
#
# Usage:
#   run-benchmark.sh [--base-url http://localhost:3000] [--auth-token TOKEN]
#                    [--output-dir tests/load/reports] [--suite suite-name|all]

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
K6_DIR="${SCRIPT_DIR}/k6"
REPORTS_DIR="${SCRIPT_DIR}/reports"

BASE_URL="${BASE_URL:-http://localhost:3000}"
AUTH_TOKEN="${AUTH_TOKEN:-}"
SUITE="${SUITE:-all}"
OUTPUT_DIR="${OUTPUT_DIR:-$REPORTS_DIR}"
K6_BINARY="${K6_BINARY:-k6}"
TIMESTAMP=$(date +%Y%m%d_%H%M%S)
RUN_ID="benchmark-${TIMESTAMP}"

# Available suites
SUITES=(
  "salary-day-peak:Salary-Day Peak (Bulk Credits)"
  "month-end-batch:Month-End Batch (Interest + Statements)"
  "sustained-payments:Sustained Payments (NIP Transfer Path)"
  "auth-token-storm:Auth / Token Storm"
)

usage() {
    cat <<EOF
Usage: $(basename "$0") [OPTIONS]

  --base-url URL       Target base URL (default: http://localhost:3000)
  --auth-token TOKEN   Bearer token for authenticated endpoints
  --suite NAME         Run single suite: salary-day-peak | month-end-batch |
                       sustained-payments | auth-token-storm | all (default)
  --output-dir PATH    Report output directory
  --k6-binary PATH     Path to k6 binary (default: k6)
  --help               Show this help

Examples:
  $(basename "$0") --base-url https://api.54bank.ng --auth-token \$TOKEN
  $(basename "$0") --suite sustained-payments --output-dir /tmp/reports
EOF
    exit 1
}

while [[ $# -gt 0 ]]; do
    case "$1" in
        --base-url) BASE_URL="$2"; shift 2 ;;
        --auth-token) AUTH_TOKEN="$2"; shift 2 ;;
        --suite) SUITE="$2"; shift 2 ;;
        --output-dir) OUTPUT_DIR="$2"; shift 2 ;;
        --k6-binary) K6_BINARY="$2"; shift 2 ;;
        --help) usage ;;
        *) echo "Unknown option: $1" >&2; usage ;;
    esac
done

mkdir -p "$OUTPUT_DIR"

log() {
    echo "[$(date +%H:%M:%S)] $1"
}

# Check k6 availability
if ! command -v "$K6_BINARY" >/dev/null 2>&1; then
    echo "WARNING: k6 not found at $K6_BINARY — attempting to use local binary"
    if [[ -x "/tmp/k6" ]]; then
        K6_BINARY="/tmp/k6"
    else
        echo "ERROR: k6 is required. Install from https://k6.io/docs/get-started/installation/" >&2
        exit 1
    fi
fi

log "=== 54Bank Load Test Benchmark ==="
log "  Run ID:   $RUN_ID"
log "  Base URL: $BASE_URL"
log "  Suite:    $SUITE"
log "  Output:   $OUTPUT_DIR"
log "  k6:       $K6_BINARY"

# Run suites
RESULTS=()
for suite_def in "${SUITES[@]}"; do
    suite_name="${suite_def%%:*}"
    suite_label="${suite_def#*:}"

    if [[ "$SUITE" != "all" ]] && [[ "$SUITE" != "$suite_name" ]]; then
        continue
    fi

    suite_file="${K6_DIR}/${suite_name}.js"
    if [[ ! -f "$suite_file" ]]; then
        log "WARNING: Suite file not found: $suite_file"
        continue
    fi

    log "--- Running: $suite_label ---"
    suite_output="${OUTPUT_DIR}/${suite_name}-${TIMESTAMP}.json"
    summary_output="${OUTPUT_DIR}/${suite_name}-summary-${TIMESTAMP}.json"

    export BASE_URL="$BASE_URL"
    export AUTH_TOKEN="$AUTH_TOKEN"

    if $K6_BINARY run \
        --out json="${suite_output}" \
        --summary-export="${summary_output}" \
        "$suite_file" 2>&1 | tee "${OUTPUT_DIR}/${suite_name}-${TIMESTAMP}.log"; then
        RESULTS+=("$suite_name:PASS")
        log "  $suite_label: PASS"
    else
        RESULTS+=("$suite_name:FAIL")
        log "  $suite_label: FAIL (see log)"
    fi
done

# Generate markdown report
REPORT_FILE="${OUTPUT_DIR}/benchmark-report-${TIMESTAMP}.md"
log "--- Generating report: $REPORT_FILE ---"

cat > "$REPORT_FILE" <<EOF
# 54Bank Load Test Benchmark Report

**Run ID:** ${RUN_ID}  
**Date:** $(date -u +%Y-%m-%dT%H:%M:%SZ)  
**Base URL:** ${BASE_URL}  

## Summary

| Suite | Status | Details |
|-------|--------|---------|
EOF

for result in "${RESULTS[@]}"; do
    name="${result%%:*}"
    status="${result#*:}"
    emoji="✅"
    [[ "$status" == "FAIL" ]] && emoji="❌"
    echo "| ${name} | ${emoji} ${status} | [summary](${name}-summary-${TIMESTAMP}.json) |" >> "$REPORT_FILE"
done

cat >> "$REPORT_FILE" <<EOF

## Suite Details

EOF

for suite_def in "${SUITES[@]}"; do
    suite_name="${suite_def%%:*}"
    suite_label="${suite_def#*:}"
    summary_file="${OUTPUT_DIR}/${suite_name}-summary-${TIMESTAMP}.json"

    if [[ ! -f "$summary_file" ]]; then
        continue
    fi

    # Extract metrics using jq if available, otherwise Python
    if command -v jq >/dev/null 2>&1; then
        p50=$(jq -r '.metrics["http_req_duration"].values["med"] // "N/A"' "$summary_file" 2>/dev/null)
        p95=$(jq -r '.metrics["http_req_duration"].values["p(95)"] // "N/A"' "$summary_file" 2>/dev/null)
        p99=$(jq -r '.metrics["http_req_duration"].values["p(99)"] // "N/A"' "$summary_file" 2>/dev/null)
        rate=$(jq -r '.metrics["http_reqs"].values.rate // "N/A"' "$summary_file" 2>/dev/null)
        failed=$(jq -r '.metrics["http_req_failed"].values.rate // "N/A"' "$summary_file" 2>/dev/null)
        vus_max=$(jq -r '.metrics.vus_max.values.max // "N/A"' "$summary_file" 2>/dev/null)
        iterations=$(jq -r '.metrics.iterations.values.count // "N/A"' "$summary_file" 2>/dev/null)
    else
        # Fallback to Python
        p50=$(python3 -c "import json; d=json.load(open('$summary_file')); print(d.get('metrics',{}).get('http_req_duration',{}).get('values',{}).get('med','N/A'))")
        p95=$(python3 -c "import json; d=json.load(open('$summary_file')); print(d.get('metrics',{}).get('http_req_duration',{}).get('values',{}).get('p(95)','N/A'))")
        p99=$(python3 -c "import json; d=json.load(open('$summary_file')); print(d.get('metrics',{}).get('http_req_duration',{}).get('values',{}).get('p(99)','N/A'))")
        rate=$(python3 -c "import json; d=json.load(open('$summary_file')); print(d.get('metrics',{}).get('http_reqs',{}).get('values',{}).get('rate','N/A'))")
        failed=$(python3 -c "import json; d=json.load(open('$summary_file')); print(d.get('metrics',{}).get('http_req_failed',{}).get('values',{}).get('rate','N/A'))")
        vus_max=$(python3 -c "import json; d=json.load(open('$summary_file')); print(d.get('metrics',{}).get('vus_max',{}).get('values',{}).get('max','N/A'))")
        iterations=$(python3 -c "import json; d=json.load(open('$summary_file')); print(d.get('metrics',{}).get('iterations',{}).get('values',{}).get('count','N/A'))")
    fi

    cat >> "$REPORT_FILE" <<EOF
### ${suite_label}

| Metric | Value | Threshold | Status |
|--------|-------|-----------|--------|
| p50 Latency | ${p50}ms | < 200ms | $(python3 -c "print('PASS' if isinstance(${p50}, (int, float)) and ${p50} < 200 else 'FAIL' if isinstance(${p50}, (int, float)) else 'N/A')") |
| p95 Latency | ${p95}ms | < 1000ms | $(python3 -c "print('PASS' if isinstance(${p95}, (int, float)) and ${p95} < 1000 else 'FAIL' if isinstance(${p95}, (int, float)) else 'N/A')") |
| p99 Latency | ${p99}ms | < 2000ms | $(python3 -c "print('PASS' if isinstance(${p99}, (int, float)) and ${p99} < 2000 else 'FAIL' if isinstance(${p99}, (int, float)) else 'N/A')") |
| Throughput | ${rate} req/s | > 50 req/s | $(python3 -c "print('PASS' if isinstance(${rate}, (int, float)) and ${rate} > 50 else 'FAIL' if isinstance(${rate}, (int, float)) else 'N/A')") |
| Error Rate | ${failed} | < 0.5% | $(python3 -c "print('PASS' if isinstance(${failed}, (int, float)) and ${failed} < 0.005 else 'FAIL' if isinstance(${failed}, (int, float)) else 'N/A')") |
| Max VUs | ${vus_max} | — | — |
| Iterations | ${iterations} | — | — |

EOF
done

cat >> "$REPORT_FILE" <<EOF
## Artifacts

- Raw JSON outputs: \`${OUTPUT_DIR}\`
- Suite logs: \`${OUTPUT_DIR}/*-${TIMESTAMP}.log\`

## Next Steps

1. Review any FAIL metrics and identify bottlenecks.
2. Compare with previous benchmark runs for regression analysis.
3. Update thresholds in \`tests/load/k6/shared/config.js\` if baseline shifts.
4. File performance tickets for endpoints exceeding p99 targets.
EOF

log "=== Benchmark Complete ==="
log "  Report: $REPORT_FILE"

# Print summary
echo ""
cat "$REPORT_FILE"

# Exit with non-zero if any suite failed
for result in "${RESULTS[@]}"; do
    if [[ "${result#*:}" == "FAIL" ]]; then
        exit 1
    fi
done
