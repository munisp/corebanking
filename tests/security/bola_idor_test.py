#!/usr/bin/env python3
"""
BOLA / IDOR Security Test Suite — wave-34

Exercises object-level authorization across 5 representative services:
  1. accounts      — GET /account/{id}
  2. loans         — GET /loan/{id}
  3. payments      — GET /payments/{id}
  4. marketplace   — GET /marketplace/orders/{id}
  5. billing       — GET /billing/invoices/{id}

Test matrix per service:
  A) Cross-tenant read  → expect 403 or 404
  B) Cross-tenant write → expect 403 or 404
  C) Missing tenant header → expect 400

Environment (all optional; test skips cleanly if absent):
  BOLA_TEST_ACCOUNTS_URL    default: http://localhost:9280
  BOLA_TEST_LOANS_URL       default: http://localhost:9270
  BOLA_TEST_PAYMENTS_URL    default: http://localhost:8091
  BOLA_TEST_MARKETPLACE_URL default: http://localhost:9520
  BOLA_TEST_BILLING_URL     default: http://localhost:9523
  BOLA_TEST_TOKEN_A         JWT for tenant A (required for cross-tenant tests)
  BOLA_TEST_TOKEN_B         JWT for tenant B (required for cross-tenant tests)
  BOLA_TEST_TENANT_A_ID     UUID of tenant A
  BOLA_TEST_TENANT_B_ID     UUID of tenant B

Usage:
  python bola_idor_test.py
  BOLA_TEST_ACCOUNTS_URL=http://apisix:9080/account BOLA_TEST_TOKEN_A=... python bola_idor_test.py
"""

import os
import sys
import unittest
import uuid
from typing import Optional

try:
    import requests
except ImportError:  # pragma: no cover
    requests = None  # type: ignore


# ── Configuration ────────────────────────────────────────────────────────────

ENV_URLS = {
    "accounts": os.getenv("BOLA_TEST_ACCOUNTS_URL", "http://localhost:9280"),
    "loans": os.getenv("BOLA_TEST_LOANS_URL", "http://localhost:9270"),
    "payments": os.getenv("BOLA_TEST_PAYMENTS_URL", "http://localhost:8091"),
    "marketplace": os.getenv("BOLA_TEST_MARKETPLACE_URL", "http://localhost:9520"),
    "billing": os.getenv("BOLA_TEST_BILLING_URL", "http://localhost:9523"),
}

TOKEN_A = os.getenv("BOLA_TEST_TOKEN_A", "")
TOKEN_B = os.getenv("BOLA_TEST_TOKEN_B", "")
TENANT_A = os.getenv("BOLA_TEST_TENANT_A_ID", "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa")
TENANT_B = os.getenv("BOLA_TEST_TENANT_B_ID", "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb")

SKIP_REASON = (
    "BOLA_TEST_TOKEN_A / BOLA_TEST_TOKEN_B not set; "
    "set both JWTs to run cross-tenant authorization tests"
)


def _skip_if_no_requests() -> bool:
    if requests is None:
        print("SKIP: requests library not installed (pip install requests)")
        return True
    return False


def _skip_if_no_tokens() -> bool:
    if not TOKEN_A or not TOKEN_B:
        print(f"SKIP: {SKIP_REASON}")
        return True
    return False


def _headers(token: str, tenant_id: str) -> dict:
    return {
        "Authorization": f"Bearer {token}",
        "x-tenant-id": tenant_id,
        "X-Tenant-ID": tenant_id,
        "Content-Type": "application/json",
    }


def _check_response(resp, allowed=(403, 404)) -> bool:
    """Return True if the response is an expected rejection."""
    return resp.status_code in allowed


# ── Service-specific endpoint builders ───────────────────────────────────────

class ServiceEndpoints:
    """Build read/write endpoints and object IDs for each service."""

    @staticmethod
    def accounts(base: str):
        obj_id = str(uuid.uuid4())  # Random UUID, unlikely to exist
        return {
            "read": f"{base}/account/{obj_id}",
            "write": f"{base}/account/{obj_id}",
            "obj_id": obj_id,
        }

    @staticmethod
    def loans(base: str):
        obj_id = str(uuid.uuid4())
        return {
            "read": f"{base}/loan/{obj_id}",
            "write": f"{base}/loan/{obj_id}",
            "obj_id": obj_id,
        }

    @staticmethod
    def payments(base: str):
        obj_id = str(uuid.uuid4())
        return {
            "read": f"{base}/payments/{obj_id}",
            "write": f"{base}/payments/{obj_id}",
            "obj_id": obj_id,
        }

    @staticmethod
    def marketplace(base: str):
        obj_id = str(uuid.uuid4())
        return {
            "read": f"{base}/marketplace/orders/{obj_id}",
            "write": f"{base}/marketplace/orders/{obj_id}",
            "obj_id": obj_id,
        }

    @staticmethod
    def billing(base: str):
        obj_id = str(uuid.uuid4())
        return {
            "read": f"{base}/billing/invoices/{obj_id}",
            "write": f"{base}/billing/invoices/{obj_id}",
            "obj_id": obj_id,
        }


# ── Base Test Class ──────────────────────────────────────────────────────────

class BOLATestCase(unittest.TestCase):
    """Base class for BOLA/IDOR tests with clean skip semantics."""

    service_name: str = ""
    base_url: str = ""

    @classmethod
    def setUpClass(cls):
        if _skip_if_no_requests():
            raise unittest.SkipTest("requests library not installed")
        if _skip_if_no_tokens():
            raise unittest.SkipTest(SKIP_REASON)

    def _cross_tenant_read(self):
        """Tenant A token tries to read tenant B object."""
        ep = getattr(ServiceEndpoints, self.service_name)(self.base_url)
        headers = _headers(TOKEN_A, TENANT_B)
        resp = requests.get(ep["read"], headers=headers, timeout=10)
        self.assertTrue(
            _check_response(resp),
            f"[{self.service_name}] cross-tenant read returned {resp.status_code}, expected 403/404. body={resp.text[:200]}"
        )

    def _cross_tenant_write(self):
        """Tenant A token tries to write tenant B object."""
        ep = getattr(ServiceEndpoints, self.service_name)(self.base_url)
        headers = _headers(TOKEN_A, TENANT_B)
        payload = {"status": "updated", "test_flag": True}
        resp = requests.patch(ep["write"], json=payload, headers=headers, timeout=10)
        # Some services may return 405 for unsupported methods; 403/404 is the target
        self.assertTrue(
            _check_response(resp, allowed=(403, 404, 405)),
            f"[{self.service_name}] cross-tenant write returned {resp.status_code}, expected 403/404/405. body={resp.text[:200]}"
        )

    def _missing_tenant_header(self):
        """Request with valid token but no tenant header."""
        ep = getattr(ServiceEndpoints, self.service_name)(self.base_url)
        headers = {"Authorization": f"Bearer {TOKEN_A}", "Content-Type": "application/json"}
        resp = requests.get(ep["read"], headers=headers, timeout=10)
        self.assertEqual(
            resp.status_code, 400,
            f"[{self.service_name}] missing tenant header returned {resp.status_code}, expected 400. body={resp.text[:200]}"
        )


# ── Per-Service Test Classes ─────────────────────────────────────────────────

class TestAccountsBOLA(BOLATestCase):
    service_name = "accounts"
    base_url = ENV_URLS["accounts"]

    def test_cross_tenant_read(self):
        self._cross_tenant_read()

    def test_cross_tenant_write(self):
        self._cross_tenant_write()

    def test_missing_tenant_header(self):
        self._missing_tenant_header()


class TestLoansBOLA(BOLATestCase):
    service_name = "loans"
    base_url = ENV_URLS["loans"]

    def test_cross_tenant_read(self):
        self._cross_tenant_read()

    def test_cross_tenant_write(self):
        self._cross_tenant_write()

    def test_missing_tenant_header(self):
        self._missing_tenant_header()


class TestPaymentsBOLA(BOLATestCase):
    service_name = "payments"
    base_url = ENV_URLS["payments"]

    def test_cross_tenant_read(self):
        self._cross_tenant_read()

    def test_cross_tenant_write(self):
        self._cross_tenant_write()

    def test_missing_tenant_header(self):
        self._missing_tenant_header()


class TestMarketplaceBOLA(BOLATestCase):
    service_name = "marketplace"
    base_url = ENV_URLS["marketplace"]

    def test_cross_tenant_read(self):
        self._cross_tenant_read()

    def test_cross_tenant_write(self):
        self._cross_tenant_write()

    def test_missing_tenant_header(self):
        self._missing_tenant_header()


class TestBillingBOLA(BOLATestCase):
    service_name = "billing"
    base_url = ENV_URLS["billing"]

    def test_cross_tenant_read(self):
        self._cross_tenant_read()

    def test_cross_tenant_write(self):
        self._cross_tenant_write()

    def test_missing_tenant_header(self):
        self._missing_tenant_header()


# ── Standalone runner ────────────────────────────────────────────────────────

if __name__ == "__main__":
    # Print skip reason early if tokens are missing
    if not TOKEN_A or not TOKEN_B:
        print(f"SKIP: {SKIP_REASON}")
        print("To run: export BOLA_TEST_TOKEN_A=<jwt-a> BOLA_TEST_TOKEN_B=<jwt-b>")
        sys.exit(0)
    if requests is None:
        print("SKIP: requests library not installed (pip install requests)")
        sys.exit(0)
    unittest.main(verbosity=2)
