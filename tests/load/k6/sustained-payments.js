/**
 * 54Bank Load Test: Sustained Payments (NIP Transfer Path)
 * Simulates continuous NIP (Nigeria Inter-Bank Settlement System) transfers
 * at production-like rates over an extended period.
 *
 * Profile:
 *   - 1,000 concurrent users making transfers
 *   - 50 transfers/sec sustained for 30 minutes
 *   - Mix of credit and debit transfers
 *   - Status polling for async settlements
 */

import http from 'k6/http';
import { check, sleep, group } from 'k6';
import { Rate, Trend, Counter } from 'k6/metrics';
import { BASE_URL, defaultHeaders, ENDPOINTS, checkThresholds } from './shared/config.js';
import { generateTransferPayload, randomTransferRef } from './shared/data.js';

const transferSuccessRate = new Rate('transfer_success_rate');
const transferLatency = new Trend('transfer_latency');
const statusPollLatency = new Trend('status_poll_latency');
const transfersInitiated = new Counter('transfers_initiated');
const transfersSettled = new Counter('transfers_settled');

export const options = {
  scenarios: {
    sustained_nip: {
      executor: 'constant-vus',
      vus: 1000,
      duration: '30m',
    },
  },
  thresholds: checkThresholds('money'),
};

export default function () {
  group('NIP Transfer Initiation', () => {
    const payload = generateTransferPayload();
    const start = Date.now();

    const res = http.post(
      ENDPOINTS.transfer,
      JSON.stringify(payload),
      {
        headers: defaultHeaders(),
        tags: { name: 'nip_transfer_init' },
        timeout: '15s',
      }
    );

    const success = check(res, {
      'transfer init status is 200/201/202': (r) =>
        r.status === 200 || r.status === 201 || r.status === 202,
      'transfer init response time < 1s': (r) => r.timings.duration < 1000,
    });

    transferSuccessRate.add(success);
    transferLatency.add(res.timings.duration);
    transfersInitiated.add(1);

    if (success && res.status === 202) {
      // Async transfer — poll for status
      const ref = payload.reference;
      sleep(Math.random() * 2 + 1);

      group('NIP Status Poll', () => {
        const pollRes = http.get(
          ENDPOINTS.nipStatus(ref),
          {
            headers: defaultHeaders(),
            tags: { name: 'nip_status_poll' },
            timeout: '5s',
          }
        );

        const settled = check(pollRes, {
          'status poll returns 200': (r) => r.status === 200,
          'status poll response time < 300ms': (r) => r.timings.duration < 300,
        });

        statusPollLatency.add(pollRes.timings.duration);
        if (settled) {
          transfersSettled.add(1);
        }
      });
    }

    if (!success) {
      console.error(`Transfer failed: ${res.status} — ${res.body}`);
    }

    // Think time between transfers (realistic user behavior)
    sleep(Math.random() * 10 + 5);
  });

  group('Transfer Credit Path', () => {
    const payload = generateTransferPayload();
    const res = http.post(
      ENDPOINTS.paymentTransferCredit,
      JSON.stringify(payload),
      {
        headers: defaultHeaders(),
        tags: { name: 'transfer_credit' },
        timeout: '10s',
      }
    );

    check(res, {
      'credit transfer status is 200/202': (r) => r.status === 200 || r.status === 202,
      'credit transfer response time < 800ms': (r) => r.timings.duration < 800,
    });

    sleep(Math.random() * 8 + 3);
  });

  group('Transfer Debit Path', () => {
    const payload = generateTransferPayload();
    const res = http.post(
      ENDPOINTS.paymentTransferDebit,
      JSON.stringify(payload),
      {
        headers: defaultHeaders(),
        tags: { name: 'transfer_debit' },
        timeout: '10s',
      }
    );

    check(res, {
      'debit transfer status is 200/202': (r) => r.status === 200 || r.status === 202,
      'debit transfer response time < 800ms': (r) => r.timings.duration < 800,
    });

    sleep(Math.random() * 8 + 3);
  });
}

export function handleSummary(data) {
  return {
    'tests/load/reports/sustained-payments-summary.json': JSON.stringify(data, null, 2),
  };
}
