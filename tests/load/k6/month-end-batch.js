/**
 * 54Bank Load Test: Month-End Batch Processing
 * Simulates end-of-month operations: interest accrual, fee calculation,
 * statement generation, and regulatory reporting batch jobs.
 *
 * Profile:
 *   - Lower concurrency (batch workers)
 *   - Heavy read/write mix on account/ledger tables
 *   - Longer-running requests (statements, interest calculations)
 */

import http from 'k6/http';
import { check, sleep, group } from 'k6';
import { Rate, Trend, Counter } from 'k6/metrics';
import { BASE_URL, defaultHeaders, ENDPOINTS, checkThresholds } from './shared/config.js';
import { generateInterestPayload, generateStatementPayload, randomAccountNumber } from './shared/data.js';

const interestSuccessRate = new Rate('interest_success_rate');
const statementSuccessRate = new Rate('statement_success_rate');
const batchLatency = new Trend('batch_latency');
const accountsProcessed = new Counter('accounts_processed');

export const options = {
  scenarios: {
    month_end_batch: {
      executor: 'ramping-vus',
      startVUs: 10,
      stages: [
        { duration: '3m', target: 50 },    // Warm-up
        { duration: '10m', target: 200 },  // Batch peak
        { duration: '5m', target: 300 },   // Statement generation storm
        { duration: '5m', target: 100 },   // Cool-down
        { duration: '2m', target: 0 },
      ],
      gracefulRampDown: '60s',
    },
  },
  thresholds: checkThresholds('batch'),
};

export default function () {
  group('Interest Accrual Batch', () => {
    const payload = generateInterestPayload();
    const res = http.post(
      ENDPOINTS.interestAccrue,
      JSON.stringify(payload),
      {
        headers: defaultHeaders(),
        tags: { name: 'interest_accrue' },
        timeout: '60s',
      }
    );

    const success = check(res, {
      'interest accrual status is 200/202': (r) => r.status === 200 || r.status === 202,
      'interest accrual response time < 10s': (r) => r.timings.duration < 10000,
    });

    interestSuccessRate.add(success);
    batchLatency.add(res.timings.duration);
    accountsProcessed.add(payload.account_ids.length);

    sleep(Math.random() * 5 + 2);
  });

  group('Statement Generation', () => {
    const payload = generateStatementPayload();
    const res = http.post(
      ENDPOINTS.statementGenerate,
      JSON.stringify(payload),
      {
        headers: defaultHeaders(),
        tags: { name: 'statement_generate' },
        timeout: '30s',
      }
    );

    const success = check(res, {
      'statement gen status is 200/202': (r) => r.status === 200 || r.status === 202,
      'statement gen response time < 15s': (r) => r.timings.duration < 15000,
    });

    statementSuccessRate.add(success);
    batchLatency.add(res.timings.duration);

    sleep(Math.random() * 3 + 1);
  });

  group('Account Balance Reads', () => {
    const accountId = randomAccountNumber();
    const res = http.get(
      ENDPOINTS.accountGet(accountId),
      {
        headers: defaultHeaders(),
        tags: { name: 'account_balance_read' },
        timeout: '10s',
      }
    );

    check(res, {
      'balance read status is 200/404': (r) => r.status === 200 || r.status === 404,
      'balance read response time < 500ms': (r) => r.timings.duration < 500,
    });

    sleep(Math.random() * 2 + 0.5);
  });
}

export function handleSummary(data) {
  return {
    'tests/load/reports/month-end-batch-summary.json': JSON.stringify(data, null, 2),
  };
}
