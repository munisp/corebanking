/**
 * 54Bank Load Test Shared Configuration
 * Centralized thresholds, headers, and endpoint mappings.
 */

export const BASE_URL = __ENV.BASE_URL || 'http://localhost:3000';
export const TELLER_URL = __ENV.TELLER_URL || 'http://localhost:8090';
export const PAYMENTS_URL = __ENV.PAYMENTS_URL || 'http://localhost:8091';

// Default auth token for load tests (override via AUTH_TOKEN env var)
export const AUTH_TOKEN = __ENV.AUTH_TOKEN || '';

// Tenant ID for multi-tenant routing
export const TENANT_ID = __ENV.TENANT_ID || '54bank-default';

// Request timeout in ms
export const TIMEOUT_MS = parseInt(__ENV.TIMEOUT_MS || '30000');

// Common headers
export function defaultHeaders(extra = {}) {
  const h = {
    'Content-Type': 'application/json',
    'Accept': 'application/json',
    'X-Tenant-Id': TENANT_ID,
    'X-Request-Id': `load-${Date.now()}-${Math.random().toString(36).slice(2, 8)}`,
  };
  if (AUTH_TOKEN) {
    h['Authorization'] = `Bearer ${AUTH_TOKEN}`;
  }
  return Object.assign(h, extra);
}

// Service endpoint prefixes (aligned with APISIX routing)
export const ENDPOINTS = {
  health: `${BASE_URL}/healthz`,
  authLogin: `${BASE_URL}/auth/login`,
  authRefresh: `${BASE_URL}/auth/refresh-token`,
  authVerifyOtp: `${BASE_URL}/auth/verify-otp`,
  accountCreate: `${BASE_URL}/account`,
  accountGet: (id) => `${BASE_URL}/account/${id}`,
  accountCheck: `${BASE_URL}/account/check-account`,
  accountPinSetup: `${BASE_URL}/account/setup-pin`,
  transfer: `${BASE_URL}/transfer`,
  deposit: `${BASE_URL}/deposit`,
  withdraw: `${BASE_URL}/withdraw`,
  paymentTransferCredit: `${BASE_URL}/transfer/credit`,
  paymentTransferDebit: `${BASE_URL}/transfer/debit`,
  statementGenerate: `${BASE_URL}/account/statement`,
  interestAccrue: `${BASE_URL}/interest/accrue`,
  nipTransfer: `${BASE_URL}/nip/transfer`,
  nipStatus: (ref) => `${BASE_URL}/nip/transfer/${ref}/status`,
};

// Pass/fail thresholds per endpoint category
export const THRESHOLDS = {
  // Tier-0 money paths — strict
  money: {
    http_req_duration: ['p(50)<100', 'p(95)<500', 'p(99)<1000'],
    http_req_failed: ['rate<0.001'],
    http_reqs: ['rate>100'],
  },
  // Auth — can tolerate slightly higher latency under storm
  auth: {
    http_req_duration: ['p(50)<50', 'p(95)<300', 'p(99)<800'],
    http_req_failed: ['rate<0.005'],
    http_reqs: ['rate>500'],
  },
  // Account reads — moderate
  account_read: {
    http_req_duration: ['p(50)<80', 'p(95)<400', 'p(99)<900'],
    http_req_failed: ['rate<0.002'],
  },
  // Batch / background — more lenient
  batch: {
    http_req_duration: ['p(50)<500', 'p(95)<3000', 'p(99)<10000'],
    http_req_failed: ['rate<0.01'],
  },
  // Default
  default: {
    http_req_duration: ['p(50)<200', 'p(95)<1000', 'p(99)<2000'],
    http_req_failed: ['rate<0.005'],
  },
};

export function checkThresholds(category) {
  return THRESHOLDS[category] || THRESHOLDS.default;
}
