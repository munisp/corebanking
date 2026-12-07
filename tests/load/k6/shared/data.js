/**
 * 54Bank Load Test Data Generation Helpers
 * Produces realistic Nigerian banking data for load test scenarios.
 */

import { randomIntBetween, randomString } from 'https://jslib.k6.io/k6-utils/1.4.0/index.js';

// Nigerian bank codes (subset for realism)
export const BANK_CODES = [
  '044', '033', '057', '011', '032', '035', '058', '030', '076', '221',
  '232', '215', '301', '302', '303', '304', '305', '307', '309', '311',
];

// Common Nigerian surnames
export const SURNAMES = [
  'Adeyemi', 'Okafor', 'Ibrahim', 'Nwosu', 'Abubakar', 'Ogunleye',
  'Eze', 'Mohammed', 'Adeleke', 'Chukwu', 'Bello', 'Ojo', 'Yusuf',
  'Onyeka', 'Suleiman', 'Akpan', 'Balogun', 'Emmanuel', 'Obi', 'Danjuma',
];

// Common first names
export const FIRST_NAMES = [
  'Chinedu', 'Amina', 'Olumide', 'Fatima', 'Emmanuel', 'Ngozi',
  'Abdul', 'Blessing', 'Tunde', 'Chioma', 'Musa', 'Grace', 'Kunle',
  'Hadiza', 'Ifeanyi', 'Zainab', 'Segun', 'Amaka', 'Yakubu', 'Joy',
];

// Salary-day amounts in kobo (Nigerian Naira)
export function randomSalaryKobo() {
  // NGN 50,000 to NGN 2,000,000
  return randomIntBetween(5000000, 200000000);
}

// Transfer amounts in kobo
export function randomTransferKobo() {
  // NGN 1,000 to NGN 500,000
  return randomIntBetween(100000, 50000000);
}

// Micro-transfers for sustained load
export function randomMicroTransferKobo() {
  // NGN 100 to NGN 50,000
  return randomIntBetween(10000, 5000000);
}

// Generate a valid Nigerian NUBAN-style account number (10 digits)
export function randomAccountNumber() {
  return randomIntBetween(1000000000, 9999999999).toString();
}

// Generate a random phone number
export function randomPhone() {
  const prefixes = ['0803', '0805', '0806', '0703', '0706', '0813', '0816', '0810', '0814', '0903'];
  const prefix = prefixes[randomIntBetween(0, prefixes.length - 1)];
  return prefix + randomIntBetween(1000000, 9999999).toString();
}

// Generate a transfer reference
export function randomTransferRef() {
  return `TRF-${Date.now()}-${randomString(6, 'ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789')}`;
}

// Generate a NIP session ID
export function randomNipSessionId() {
  return `NIP-${Date.now()}-${randomString(8, '0123456789')}`;
}

// Generate a realistic user payload for auth
export function generateAuthPayload() {
  return {
    email: `loadtest.${randomString(8)}@54bank.ng`,
    password: `TestPass${randomIntBetween(1000, 9999)}!`,
    device_id: `load-device-${randomString(10)}`,
  };
}

// Generate a realistic account creation payload
export function generateAccountPayload() {
  const first = FIRST_NAMES[randomIntBetween(0, FIRST_NAMES.length - 1)];
  const last = SURNAMES[randomIntBetween(0, SURNAMES.length - 1)];
  return {
    first_name: first,
    last_name: last,
    email: `${first.toLowerCase()}.${last.toLowerCase()}.${randomString(4)}@54bank.ng`,
    phone: randomPhone(),
    bvn: randomIntBetween(10000000000, 99999999999).toString(),
    account_type: ['savings', 'current', 'fixed_deposit'][randomIntBetween(0, 2)],
    currency: 'NGN',
    opening_balance_kobo: randomIntBetween(100000, 10000000),
  };
}

// Generate a bulk credit payload (salary-day)
export function generateBulkCreditPayload(count) {
  const credits = [];
  for (let i = 0; i < count; i++) {
    credits.push({
      account_number: randomAccountNumber(),
      amount_kobo: randomSalaryKobo(),
      narration: `Salary Dec 2024 - ${SURNAMES[randomIntBetween(0, SURNAMES.length - 1)]}`,
      reference: `SAL-${Date.now()}-${i}`,
    });
  }
  return { batch_id: `BATCH-${Date.now()}`, credits };
}

// Generate a single transfer payload (NIP path)
export function generateTransferPayload() {
  return {
    source_account: randomAccountNumber(),
    destination_account: randomAccountNumber(),
    destination_bank_code: BANK_CODES[randomIntBetween(0, BANK_CODES.length - 1)],
    amount_kobo: randomTransferKobo(),
    narration: 'Load test transfer',
    reference: randomTransferRef(),
    session_id: randomNipSessionId(),
  };
}

// Generate a deposit payload
export function generateDepositPayload() {
  return {
    account_number: randomAccountNumber(),
    amount_kobo: randomTransferKobo(),
    narration: 'Cash deposit',
    reference: `DEP-${Date.now()}-${randomString(4)}`,
  };
}

// Generate an interest accrual request
export function generateInterestPayload() {
  return {
    account_ids: Array.from({ length: randomIntBetween(1, 10) }, () => randomAccountNumber()),
    interest_rate_bps: randomIntBetween(50, 1500), // 0.5% to 15%
    period_from: '2024-11-01',
    period_to: '2024-11-30',
  };
}

// Generate a statement request
export function generateStatementPayload() {
  return {
    account_number: randomAccountNumber(),
    period_from: '2024-11-01',
    period_to: '2024-11-30',
    format: ['pdf', 'csv', 'json'][randomIntBetween(0, 2)],
  };
}
