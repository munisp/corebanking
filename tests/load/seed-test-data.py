#!/usr/bin/env python3
"""
54Bank Load Test Data Seeding Script
Pre-populates the target environment with realistic test data before
running k6 load tests.

Creates:
  - Test customers with Nigerian identity data
  - Accounts (savings, current, fixed deposit)
  - Sample transactions for realistic balance histories
  - Auth users for token-based load tests

Usage:
  python3 seed-test-data.py --base-url http://localhost:3000 \
                            --customers 1000 --accounts-per-customer 3 \
                            --transactions-per-account 50
"""

import argparse
import concurrent.futures
import json
import random
import string
import sys
import time
from datetime import datetime, timedelta

import requests

# Nigerian bank codes
BANK_CODES = [
    "044", "033", "057", "011", "032", "035", "058", "030", "076", "221",
    "232", "215", "301", "302", "303", "304", "305", "307", "309", "311",
]

SURNAMES = [
    "Adeyemi", "Okafor", "Ibrahim", "Nwosu", "Abubakar", "Ogunleye",
    "Eze", "Mohammed", "Adeleke", "Chukwu", "Bello", "Ojo", "Yusuf",
    "Onyeka", "Suleiman", "Akpan", "Balogun", "Emmanuel", "Obi", "Danjuma",
]

FIRST_NAMES = [
    "Chinedu", "Amina", "Olumide", "Fatima", "Emmanuel", "Ngozi",
    "Abdul", "Blessing", "Tunde", "Chioma", "Musa", "Grace", "Kunle",
    "Hadiza", "Ifeanyi", "Zainab", "Segun", "Amaka", "Yakubu", "Joy",
]

ACCOUNT_TYPES = ["savings", "current", "fixed_deposit"]


def random_phone():
    prefixes = ["0803", "0805", "0806", "0703", "0706", "0813", "0816", "0810", "0814", "0903"]
    return random.choice(prefixes) + "".join(random.choices(string.digits, k=7))


def random_bvn():
    return "".join(random.choices(string.digits, k=11))


def random_account_number():
    return "".join(random.choices(string.digits, k=10))


def random_email(first, last):
    domain = random.choice(["gmail.com", "yahoo.com", "54bank.ng", "outlook.com"])
    return f"{first.lower()}.{last.lower()}.{''.join(random.choices(string.ascii_lowercase, k=4))}@{domain}"


def generate_customer():
    first = random.choice(FIRST_NAMES)
    last = random.choice(SURNAMES)
    return {
        "first_name": first,
        "last_name": last,
        "email": random_email(first, last),
        "phone": random_phone(),
        "bvn": random_bvn(),
        "date_of_birth": (datetime.now() - timedelta(days=random.randint(18 * 365, 65 * 365))).strftime("%Y-%m-%d"),
        "address": f"{random.randint(1, 500)} {random.choice(['Broad St', 'Marina', 'Allen Ave', 'Adetokunbo Ademola', 'Ahmadu Bello Way'])}, Lagos",
    }


def generate_account(customer_id, account_type=None):
    return {
        "customer_id": customer_id,
        "account_number": random_account_number(),
        "account_type": account_type or random.choice(ACCOUNT_TYPES),
        "currency": "NGN",
        "opening_balance_kobo": random.randint(100000, 50000000),  # NGN 1,000 - 500,000
        "branch_code": f"BR{random.randint(1, 99):02d}",
        "status": "active",
    }


def generate_transaction(account_number, txn_type=None):
    txn_types = ["credit", "debit", "transfer", "deposit", "withdrawal"]
    ttype = txn_type or random.choice(txn_types)
    amount_kobo = random.randint(10000, 50000000)
    return {
        "account_number": account_number,
        "type": ttype,
        "amount_kobo": amount_kobo,
        "currency": "NGN",
        "narration": f"Load test {ttype} — {random.choice(['Salary', 'Transfer', 'Payment', 'Deposit', 'Withdrawal'])}",
        "reference": f"SEED-{datetime.now().strftime('%Y%m%d')}-{''.join(random.choices(string.ascii_uppercase + string.digits, k=8))}",
        "counterparty_account": random_account_number(),
        "counterparty_bank_code": random.choice(BANK_CODES),
        "created_at": (datetime.now() - timedelta(days=random.randint(0, 90))).isoformat(),
    }


class Seeder:
    def __init__(self, base_url, tenant_id="54bank-default", auth_token=""):
        self.base_url = base_url.rstrip("/")
        self.tenant_id = tenant_id
        self.session = requests.Session()
        self.session.headers.update({
            "Content-Type": "application/json",
            "Accept": "application/json",
            "X-Tenant-Id": tenant_id,
        })
        if auth_token:
            self.session.headers["Authorization"] = f"Bearer {auth_token}"

    def _post(self, path, payload):
        url = f"{self.base_url}{path}"
        try:
            resp = self.session.post(url, json=payload, timeout=15)
            return resp.status_code, resp.json() if resp.status_code < 500 else {}
        except requests.exceptions.ConnectionError:
            print(f"  ERROR: Connection refused to {url}")
            return 0, {}
        except Exception as e:
            print(f"  ERROR: {e}")
            return 0, {}

    def seed_customers(self, count):
        print(f"Seeding {count} customers ...")
        created = 0
        for i in range(count):
            customer = generate_customer()
            status, body = self._post("/customer", customer)
            if status in (200, 201, 202):
                created += 1
            else:
                print(f"  WARN: customer {i} returned {status}")
            if (i + 1) % 100 == 0:
                print(f"  ... {i + 1}/{count}")
        print(f"  Created: {created}/{count}")
        return created

    def seed_accounts(self, customers_count, accounts_per_customer):
        total = customers_count * accounts_per_customer
        print(f"Seeding {total} accounts ({accounts_per_customer} per customer) ...")
        created = 0
        for c in range(customers_count):
            customer_id = f"CUST-{c:06d}"
            for a in range(accounts_per_customer):
                account = generate_account(customer_id)
                status, body = self._post("/account", account)
                if status in (200, 201, 202):
                    created += 1
                if (created) % 200 == 0:
                    print(f"  ... {created}/{total}")
        print(f"  Created: {created}/{total}")
        return created

    def seed_transactions(self, accounts_count, txns_per_account):
        total = accounts_count * txns_per_account
        print(f"Seeding {total} transactions ({txns_per_account} per account) ...")
        created = 0
        for a in range(accounts_count):
            account_number = random_account_number()
            for t in range(txns_per_account):
                txn = generate_transaction(account_number)
                status, body = self._post("/transfer", txn)
                if status in (200, 201, 202):
                    created += 1
                if (created) % 500 == 0:
                    print(f"  ... {created}/{total}")
        print(f"  Created: {created}/{total}")
        return created

    def seed_auth_users(self, count):
        print(f"Seeding {count} auth users ...")
        created = 0
        for i in range(count):
            first = random.choice(FIRST_NAMES)
            last = random.choice(SURNAMES)
            payload = {
                "email": random_email(first, last),
                "password": f"TestPass{random.randint(1000, 9999)}!",
                "first_name": first,
                "last_name": last,
                "phone": random_phone(),
                "role": random.choice(["customer", "agent", "teller"]),
            }
            status, body = self._post("/auth/setup-password", payload)
            if status in (200, 201, 202):
                created += 1
            if (created) % 100 == 0:
                print(f"  ... {created}/{count}")
        print(f"  Created: {created}/{count}")
        return created


def main():
    parser = argparse.ArgumentParser(description="54Bank Load Test Data Seeder")
    parser.add_argument("--base-url", default="http://localhost:3000", help="API base URL")
    parser.add_argument("--tenant-id", default="54bank-default", help="Tenant ID")
    parser.add_argument("--auth-token", default="", help="Bearer token")
    parser.add_argument("--customers", type=int, default=500, help="Number of customers")
    parser.add_argument("--accounts-per-customer", type=int, default=2, help="Accounts per customer")
    parser.add_argument("--transactions-per-account", type=int, default=20, help="Transactions per account")
    parser.add_argument("--auth-users", type=int, default=200, help="Auth users for token tests")
    parser.add_argument("--skip-customers", action="store_true", help="Skip customer seeding")
    parser.add_argument("--skip-accounts", action="store_true", help="Skip account seeding")
    parser.add_argument("--skip-transactions", action="store_true", help="Skip transaction seeding")
    parser.add_argument("--skip-auth", action="store_true", help="Skip auth user seeding")
    args = parser.parse_args()

    print("=" * 60)
    print("54Bank Load Test Data Seeder")
    print(f"Target: {args.base_url}")
    print(f"Tenant: {args.tenant_id}")
    print("=" * 60)

    start = time.time()
    seeder = Seeder(args.base_url, args.tenant_id, args.auth_token)

    total_created = 0

    if not args.skip_customers:
        total_created += seeder.seed_customers(args.customers)

    if not args.skip_accounts:
        total_created += seeder.seed_accounts(args.customers, args.accounts_per_customer)

    if not args.skip_transactions:
        total_accounts = args.customers * args.accounts_per_customer
        total_created += seeder.seed_transactions(total_accounts, args.transactions_per_account)

    if not args.skip_auth:
        total_created += seeder.seed_auth_users(args.auth_users)

    elapsed = time.time() - start
    print("=" * 60)
    print(f"Seeding complete: {total_created} records in {elapsed:.1f}s")
    print(f"Rate: {total_created / elapsed:.1f} records/sec")
    print("=" * 60)


if __name__ == "__main__":
    main()
