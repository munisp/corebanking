/**
 * 54Bank Load Test: Salary-Day Peak (Bulk Credits)
 * Simulates the end-of-month salary credit rush where thousands of
 * payroll transactions hit the system simultaneously.
 *
 * Profile:
 *   - 5,000 concurrent teller/payroll ops
 *   - Bulk credit batches of 50-200 employees
 *   - Throughput target: >1,000 credits/sec
 */

import http from 'k6/http';
import { check, sleep, group } from 'k6';
import { Rate, Trend, Counter } from 'k6/metrics';
import { BASE_URL, defaultHeaders, ENDPOINTS, checkThresholds } from './shared/config.js';
import { generateBulkCreditPayload, generateDepositPayload } from './shared/data.js';

// Custom metrics
const creditSuccessRate = new Rate('credit_success_rate');
const creditLatency = new Trend('credit_latency');
const batchSizeCounter = new Counter('batch_total_records');

export const options = {
  scenarios: {
    bulk_credits: {
      executor: 'ramping-vus',
      startVUs: 100,
      stages: [
        { duration: '2m', target: 500 },   // Ramp up to 500 VUs
        { duration: '5m', target: 2000 },  // Peak: 2000 VUs
        { duration: '3m', target: 5000 },  // Salary-day storm
        { duration: '5m', target: 2000 },  // Sustained high
        { duration: '2m', target: 0 },     // Ramp down
      ],
      gracefulRampDown: '30s',
    },
  },
  thresholds: checkThresholds('money'),
};

export default function () {
  group('Salary-Day Bulk Credits', () => {
    // Simulate a payroll officer posting a batch of credits
    const batchSize = Math.floor(Math.random() * 150) + 50; // 50-200 records
    const payload = generateBulkCreditPayload(batchSize);

    const res = http.post(
      ENDPOINTS.paymentTransferCredit,
      JSON.stringify(payload),
      {
        headers: defaultHeaders(),
        tags: { name: 'bulk_credit_batch' },
        timeout: '30s',
      }
    );

    const success = check(res, {
      'bulk credit status is 200/202': (r) => r.status === 200 || r.status === 202,
      'bulk credit response time < 2s': (r) => r.timings.duration < 2000,
    });

    creditSuccessRate.add(success);
    creditLatency.add(res.timings.duration);
    batchSizeCounter.add(batchSize);

    if (!success) {
      console.error(`Bulk credit failed: ${res.status} — ${res.body}`);
    }

    // Inter-batch think time (payroll officer pause)
    sleep(Math.random() * 3 + 1);
  });

  group('Individual Deposit Fallback', () => {
    // Some credits may be posted individually as fallback
    const deposit = generateDepositPayload();
    const res = http.post(
      ENDPOINTS.deposit,
      JSON.stringify(deposit),
      {
        headers: defaultHeaders(),
        tags: { name: 'individual_deposit' },
        timeout: '10s',
      }
    );

    check(res, {
      'deposit status is 200/201': (r) => r.status === 200 || r.status === 201,
      'deposit response time < 1s': (r) => r.timings.duration < 1000,
    });

    sleep(Math.random() * 2 + 0.5);
  });
}

export function handleSummary(data) {
  return {
    'tests/load/reports/salary-day-peak-summary.json': JSON.stringify(data, null, 2),
  };
}
