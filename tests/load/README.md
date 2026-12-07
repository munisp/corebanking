# 54Bank Load & Performance Testing

This directory contains k6-based load test suites and a benchmark harness for
the 54Bank core banking platform.

## Quick Start

### Prerequisites

- [k6](https://k6.io/docs/get-started/installation/) (v0.50+)
- Node.js 20+ (for k6 script validation)
- Python 3.11+ (for report generation)

### Run a Single Suite

```bash
# Salary-day peak (bulk credits)
k6 run tests/load/k6/salary-day-peak.js

# With custom base URL and auth token
BASE_URL=https://api.54bank.ng AUTH_TOKEN=eyJhbG... k6 run tests/load/k6/sustained-payments.js
```

### Run Full Benchmark

```bash
cd tests/load
./run-benchmark.sh --base-url http://localhost:3000 --suite all
```

### Run with Docker Compose

```bash
docker compose -f docker-compose.perf.yml up --build
```

This starts the load test environment with:
- InfluxDB for metrics storage
- Grafana for real-time dashboards
- k6 runner executing the full benchmark suite

## Suites

| Suite | File | Scenario | Peak VUs | Duration |
|-------|------|----------|----------|----------|
| Salary-Day Peak | `k6/salary-day-peak.js` | Bulk payroll credits | 5,000 | 17 min |
| Month-End Batch | `k6/month-end-batch.js` | Interest + statements | 300 | 25 min |
| Sustained Payments | `k6/sustained-payments.js` | NIP transfers | 1,000 | 30 min |
| Auth Token Storm | `k6/auth-token-storm.js` | Login/OTP/refresh surge | 10,000 | 15 min |

## Configuration

Edit `k6/shared/config.js` to adjust:
- `BASE_URL` — target API gateway
- `AUTH_TOKEN` — bearer token for authenticated endpoints
- `THRESHOLDS` — pass/fail latency and error-rate gates per category

## Data Seeding

Realistic Nigerian banking data is generated on-the-fly by `k6/shared/data.js`:
- NUBAN-style account numbers
- Nigerian phone numbers and names
- NIP transfer references
- Salary and transfer amounts in kobo

No external data files are required.

## Reports

Benchmark reports are emitted as Markdown with:
- p50 / p95 / p99 latency per endpoint
- Throughput (req/s)
- Error rate
- Pass/fail against thresholds

Reports are written to `tests/load/reports/`.

## CI Integration

```yaml
# Example GitHub Actions step
- name: Load Test
  run: |
    cd tests/load
    ./run-benchmark.sh --base-url ${{ vars.TEST_URL }} --auth-token ${{ secrets.TEST_TOKEN }}
  timeout-minutes: 120
```

## Thresholds

| Category | p50 | p95 | p99 | Error Rate | Throughput |
|----------|-----|-----|-----|------------|------------|
| Money paths | <100ms | <500ms | <1000ms | <0.1% | >100 req/s |
| Auth | <50ms | <300ms | <800ms | <0.5% | >500 req/s |
| Account read | <80ms | <400ms | <900ms | <0.2% | — |
| Batch | <500ms | <3000ms | <10000ms | <1.0% | — |
| Default | <200ms | <1000ms | <2000ms | <0.5% | — |
