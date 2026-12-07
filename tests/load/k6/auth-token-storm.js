/**
 * 54Bank Load Test: Auth / Token Storm
 * Simulates a burst of authentication requests: login, OTP verification,
 * token refresh, and concurrent token validation — mimicking a mobile app
 * launch surge or DDoS-like login storm.
 *
 * Profile:
 *   - 10,000 concurrent clients
 *   - 500 auth ops/sec peak
 *   - Mix: 60% login, 20% refresh, 15% OTP verify, 5% failed attempts
 */

import http from 'k6/http';
import { check, sleep, group } from 'k6';
import { Rate, Trend, Counter } from 'k6/metrics';
import { BASE_URL, defaultHeaders, ENDPOINTS, checkThresholds } from './shared/config.js';
import { generateAuthPayload, randomPhone } from './shared/data.js';

const authSuccessRate = new Rate('auth_success_rate');
const loginLatency = new Trend('login_latency');
const refreshLatency = new Trend('refresh_latency');
const otpLatency = new Trend('otp_latency');
const loginAttempts = new Counter('login_attempts');
const tokenRefreshes = new Counter('token_refreshes');

export const options = {
  scenarios: {
    auth_storm: {
      executor: 'ramping-vus',
      startVUs: 500,
      stages: [
        { duration: '1m', target: 2000 },   // Morning rush
        { duration: '3m', target: 5000 },   // App launch surge
        { duration: '5m', target: 10000 },  // Token storm peak
        { duration: '3m', target: 5000 },   // Sustained
        { duration: '2m', target: 1000 },   // Cool-down
        { duration: '1m', target: 0 },
      ],
      gracefulRampDown: '30s',
    },
  },
  thresholds: checkThresholds('auth'),
};

export default function () {
  const dice = Math.random();

  if (dice < 0.60) {
    group('Login Storm', () => {
      const payload = generateAuthPayload();
      const res = http.post(
        ENDPOINTS.authLogin,
        JSON.stringify(payload),
        {
          headers: defaultHeaders(),
          tags: { name: 'auth_login' },
          timeout: '5s',
        }
      );

      const success = check(res, {
        'login status is 200/401/403': (r) =>
          r.status === 200 || r.status === 401 || r.status === 403,
        'login response time < 300ms': (r) => r.timings.duration < 300,
      });

      authSuccessRate.add(success);
      loginLatency.add(res.timings.duration);
      loginAttempts.add(1);

      if (res.status === 200) {
        // Simulate OTP verification after successful login
        sleep(Math.random() * 1 + 0.5);

        group('OTP Verify', () => {
          const otpPayload = {
            phone: payload.email.replace('@54bank.ng', ''), // rough approximation
            otp_code: Math.floor(Math.random() * 900000 + 100000).toString(),
            device_id: payload.device_id,
          };

          const otpRes = http.post(
            ENDPOINTS.authVerifyOtp,
            JSON.stringify(otpPayload),
            {
              headers: defaultHeaders(),
              tags: { name: 'auth_verify_otp' },
              timeout: '5s',
            }
          );

          check(otpRes, {
            'OTP verify status is 200/401': (r) => r.status === 200 || r.status === 401,
            'OTP verify response time < 200ms': (r) => r.timings.duration < 200,
          });

          otpLatency.add(otpRes.timings.duration);
        });
      }

      sleep(Math.random() * 3 + 1);
    });
  } else if (dice < 0.80) {
    group('Token Refresh Storm', () => {
      const payload = {
        refresh_token: `eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.${btoa(JSON.stringify({
          sub: `user-${Math.floor(Math.random() * 100000)}`,
          exp: Math.floor(Date.now() / 1000) + 3600,
          iat: Math.floor(Date.now() / 1000),
        }))}.SIGNATURE`,
        device_id: `device-${Math.floor(Math.random() * 100000)}`,
      };

      const res = http.post(
        ENDPOINTS.authRefresh,
        JSON.stringify(payload),
        {
          headers: defaultHeaders(),
          tags: { name: 'token_refresh' },
          timeout: '5s',
        }
      );

      const success = check(res, {
        'refresh status is 200/401': (r) => r.status === 200 || r.status === 401,
        'refresh response time < 200ms': (r) => r.timings.duration < 200,
      });

      authSuccessRate.add(success);
      refreshLatency.add(res.timings.duration);
      tokenRefreshes.add(1);

      sleep(Math.random() * 2 + 0.5);
    });
  } else if (dice < 0.95) {
    group('Failed Login Attempts', () => {
      // Simulate brute-force / incorrect password attempts
      const payload = {
        email: `invalid${Math.floor(Math.random() * 100000)}@54bank.ng`,
        password: 'WrongPassword123!',
        device_id: `device-${Math.floor(Math.random() * 100000)}`,
      };

      const res = http.post(
        ENDPOINTS.authLogin,
        JSON.stringify(payload),
        {
          headers: defaultHeaders(),
          tags: { name: 'auth_login_failed' },
          timeout: '5s',
        }
      );

      check(res, {
        'failed login returns 401/403/404': (r) =>
          r.status === 401 || r.status === 403 || r.status === 404,
        'failed login response time < 300ms': (r) => r.timings.duration < 300,
      });

      loginLatency.add(res.timings.duration);
      loginAttempts.add(1);

      sleep(Math.random() * 2 + 0.5);
    });
  } else {
    group('Health Check Flood', () => {
      const res = http.get(
        ENDPOINTS.health,
        {
          headers: defaultHeaders(),
          tags: { name: 'health_check' },
          timeout: '3s',
        }
      );

      check(res, {
        'health returns 200': (r) => r.status === 200,
        'health response time < 100ms': (r) => r.timings.duration < 100,
      });

      sleep(Math.random() * 1 + 0.2);
    });
  }
}

export function handleSummary(data) {
  return {
    'tests/load/reports/auth-token-storm-summary.json': JSON.stringify(data, null, 2),
  };
}
