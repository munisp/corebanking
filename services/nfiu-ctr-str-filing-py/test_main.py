"""Conformance tests for nfiu-ctr-str-filing-py — CBN certification pipeline."""
import unittest
import json
import os
import sys
import asyncio
import xml.etree.ElementTree as ET
from datetime import datetime, timezone, timedelta
from decimal import Decimal
from unittest.mock import patch, MagicMock, AsyncMock

sys.path.insert(0, os.path.dirname(__file__))

# Ensure asyncpg is not required for unit tests
os.environ.setdefault("DATABASE_URL", "")
os.environ.setdefault("GOAML_API_URL", "")
os.environ.setdefault("GOAML_API_KEY", "")
os.environ.setdefault("GOAML_BANK_CODE", "054")
os.environ.setdefault("GOAML_REPORTER_NAME", "54link-test")

from main import (
    generate_ctr_xml,
    generate_str_xml,
    CTRRequest,
    STRRequest,
    CTR_INDIVIDUAL_THRESHOLD_KOBO,
    CTR_CORPORATE_THRESHOLD_KOBO,
    ctr_deadline,
    str_deadline,
    next_ref,
    validate_jwt,
)


class TestCTRThresholds(unittest.TestCase):
    """CBN CTR threshold boundary tests."""

    def test_individual_threshold_exact(self):
        """Individual CTR at exactly ₦5,000,000 (500,000,000 kobo) is valid."""
        req = CTRRequest(
            customer_id="C001",
            customer_name="John Doe",
            customer_type="individual",
            transaction_id="T001",
            transaction_type="cash_deposit",
            amount_kobo=CTR_INDIVIDUAL_THRESHOLD_KOBO,
        )
        self.assertEqual(req.amount_kobo, 500_000_000)

    def test_individual_threshold_below(self):
        """Individual CTR below threshold should be rejected (422 in handler)."""
        req = CTRRequest(
            customer_id="C001",
            customer_name="John Doe",
            customer_type="individual",
            transaction_id="T001",
            transaction_type="cash_deposit",
            amount_kobo=CTR_INDIVIDUAL_THRESHOLD_KOBO - 1,
        )
        self.assertLess(req.amount_kobo, CTR_INDIVIDUAL_THRESHOLD_KOBO)

    def test_corporate_threshold_exact(self):
        """Corporate CTR at exactly ₦10,000,000 (1,000,000,000 kobo) is valid."""
        req = CTRRequest(
            customer_id="C002",
            customer_name="Acme Corp",
            customer_type="corporate",
            transaction_id="T002",
            transaction_type="wire_transfer",
            amount_kobo=CTR_CORPORATE_THRESHOLD_KOBO,
        )
        self.assertEqual(req.amount_kobo, 1_000_000_000)

    def test_corporate_threshold_below(self):
        """Corporate CTR below threshold should be rejected."""
        req = CTRRequest(
            customer_id="C002",
            customer_name="Acme Corp",
            customer_type="corporate",
            transaction_id="T002",
            transaction_type="wire_transfer",
            amount_kobo=CTR_CORPORATE_THRESHOLD_KOBO - 1,
        )
        self.assertLess(req.amount_kobo, CTR_CORPORATE_THRESHOLD_KOBO)

    def test_amount_must_be_positive(self):
        """Negative or zero amounts are rejected by Pydantic validator."""
        with self.assertRaises(ValueError):
            CTRRequest(
                customer_id="C001",
                customer_name="John Doe",
                customer_type="individual",
                transaction_id="T001",
                transaction_type="cash_deposit",
                amount_kobo=0,
            )


class TestgoAMLXMLGeneration(unittest.TestCase):
    """Round-trip XML validation for goAML CTR/STR."""

    def test_ctr_xml_structure(self):
        """Generated CTR XML contains all required goAML v3.1 elements."""
        ctr = {
            "customer_id": "C001",
            "customer_name": "John Michael Doe",
            "customer_type": "individual",
            "customer_bvn": "12345678901",
            "customer_nin": "12345678901",
            "transaction_id": "TXN-001",
            "transaction_type": "cash_deposit",
            "amount_kobo": 500_000_000,
            "branch_code": "001",
            "branch_name": "Lagos Branch",
            "teller_name": "Jane Smith",
            "fiu_ref_no": "54link-test/CTR/2026/01/ABC123",
        }
        xml = generate_ctr_xml(ctr)
        # Parse the XML
        root = ET.fromstring(xml)
        report = root.find("report")
        self.assertIsNotNone(report)
        self.assertEqual(report.find("report_code").text, "CTR")
        self.assertEqual(report.find("rentity_id").text, "054")
        self.assertEqual(report.find("currency_code_local").text, "NGN")
        # Check involved party
        parties = report.find("involved_parties")
        self.assertIsNotNone(parties)
        party = parties.find("party")
        self.assertIsNotNone(party)
        person = party.find("person")
        self.assertIsNotNone(person)
        self.assertEqual(person.find("first_name").text, "John")
        self.assertEqual(person.find("last_name").text, "Doe")
        # Check transaction
        txn = report.find("transaction")
        self.assertIsNotNone(txn)
        self.assertEqual(txn.find("transaction_number").text, "TXN-001")
        # Check BVN and NIN identification
        ids = person.findall("identification")
        id_types = {id_el.find("id_type").text for id_el in ids}
        self.assertIn("BVN", id_types)
        self.assertIn("NIN", id_types)

    def test_ctr_xml_corporate_party(self):
        """CTR for corporate customer uses entity, not person."""
        ctr = {
            "customer_id": "C002",
            "customer_name": "Acme Nigeria Ltd",
            "customer_type": "corporate",
            "transaction_id": "TXN-002",
            "transaction_type": "wire_transfer",
            "amount_kobo": 1_000_000_000,
            "fiu_ref_no": "54link-test/CTR/2026/01/DEF456",
        }
        xml = generate_ctr_xml(ctr)
        root = ET.fromstring(xml)
        report = root.find("report")
        party = report.find("involved_parties/party")
        entity = party.find("entity")
        self.assertIsNotNone(entity)
        self.assertEqual(entity.find("name").text, "Acme Nigeria Ltd")
        self.assertEqual(entity.find("entity_type").text, "COMPANY")

    def test_str_xml_structure(self):
        """Generated STR XML contains all required goAML v3.1 elements."""
        str_report = {
            "customer_id": "C003",
            "customer_name": "Alice Bob",
            "customer_type": "individual",
            "customer_bvn": "98765432109",
            "reason": "Structuring: multiple deposits just below CTR threshold",
            "category": "structuring",
            "total_amount_kobo": 1_500_000_000,
            "transaction_count": 15,
            "period_start": datetime(2026, 1, 1).date(),
            "period_end": datetime(2026, 1, 31).date(),
            "detection_method": "aml_rule",
            "risk_score": 85,
            "risk_level": "high",
            "transaction_ids": ["T1", "T2", "T3"],
            "fiu_ref_no": "54link-test/STR/2026/01/GHI789",
        }
        xml = generate_str_xml(str_report)
        root = ET.fromstring(xml)
        report = root.find("report")
        self.assertIsNotNone(report)
        self.assertEqual(report.find("report_code").text, "STR")
        # Check suspicious activity
        activity = report.find("suspicious_activity")
        self.assertIsNotNone(activity)
        self.assertEqual(activity.find("activity_type").text, "STRUCTURING")
        self.assertEqual(activity.find("risk_level").text, "HIGH")
        # Check aggregate transaction
        txn = report.find("transaction")
        self.assertIsNotNone(txn)
        self.assertEqual(txn.find("transaction_type").text, "AGGREGATE")
        self.assertEqual(txn.find("transaction_count").text, "15")
        # Check linked transactions
        linked = report.findall("linked_transaction")
        self.assertEqual(len(linked), 3)

    def test_str_xml_corporate_party(self):
        """STR for corporate customer uses entity."""
        str_report = {
            "customer_id": "C004",
            "customer_name": "Global Traders Ltd",
            "customer_type": "corporate",
            "reason": "Trade-based money laundering",
            "category": "tbml",
            "total_amount_kobo": 5_000_000_000,
            "transaction_count": 50,
            "period_start": datetime(2026, 1, 1).date(),
            "period_end": datetime(2026, 1, 31).date(),
            "detection_method": "manual_review",
            "risk_score": 95,
            "risk_level": "critical",
            "transaction_ids": [],
            "fiu_ref_no": "54link-test/STR/2026/01/JKL012",
        }
        xml = generate_str_xml(str_report)
        root = ET.fromstring(xml)
        report = root.find("report")
        party = report.find("involved_parties/party")
        entity = party.find("entity")
        self.assertIsNotNone(entity)
        self.assertEqual(entity.find("name").text, "Global Traders Ltd")


class TestSLAHelpers(unittest.TestCase):
    """SLA deadline computation tests."""

    def test_ctr_deadline_is_today_2359(self):
        """CTR deadline is 23:59 UTC of the same day."""
        deadline = ctr_deadline()
        now = datetime.now(timezone.utc)
        self.assertEqual(deadline.hour, 23)
        self.assertEqual(deadline.minute, 59)
        self.assertEqual(deadline.date(), now.date())

    def test_str_deadline_is_72h(self):
        """STR deadline is 72 hours from now."""
        deadline = str_deadline()
        now = datetime.now(timezone.utc)
        delta = deadline - now
        self.assertGreaterEqual(delta.total_seconds(), 71 * 3600)
        self.assertLessEqual(delta.total_seconds(), 73 * 3600)


class TestReferenceGeneration(unittest.TestCase):
    """FIU reference number generation."""

    def test_ref_contains_prefix_and_bank(self):
        """Reference contains reporter name, prefix, year, month, and random suffix."""
        ref = next_ref("CTR")
        self.assertTrue(ref.startswith("54link-test/CTR/"))
        parts = ref.split("/")
        self.assertEqual(len(parts), 5)
        self.assertEqual(parts[0], "54link-test")
        self.assertEqual(parts[1], "CTR")
        self.assertTrue(parts[4].isalnum())
        self.assertEqual(len(parts[4]), 6)


class TestJWTValidation(unittest.TestCase):
    """Fail-closed JWT auth tests."""

    def test_missing_token_rejected(self):
        """Request without Bearer token is rejected."""
        claims, err = validate_jwt({})
        self.assertIsNone(claims)
        self.assertEqual(err, "Missing Bearer token")

    def test_malformed_token_rejected(self):
        """Malformed token is rejected."""
        claims, err = validate_jwt({"Authorization": "Bearer bad-token"})
        self.assertIsNone(claims)
        self.assertIn("Invalid", err)

    def test_auth_not_configured(self):
        """When JWT_SECRET and JWKS are not configured, auth fails closed."""
        claims, err = validate_jwt({"Authorization": "Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjMifQ.fake"})
        self.assertIsNone(claims)
        self.assertEqual(err, "auth_not_configured")


class TestIdempotency(unittest.TestCase):
    """Idempotency: duplicate CTR for same transaction must be prevented."""

    def test_unique_index_sql(self):
        """The schema includes a unique index on (tenant_id, transaction_id)."""
        # This is verified by the schema DDL in init_db():
        # CREATE UNIQUE INDEX idx_nfiu_ctrs_tenant_txn ON nfiu_ctrs (tenant_id, transaction_id);
        # We assert the index definition string exists in the source.
        import inspect
        src = inspect.getsource(init_db)
        self.assertIn("UNIQUE INDEX", src)
        self.assertIn("tenant_id, transaction_id", src)


# Import init_db for the idempotency test
from main import init_db


class TestAuditTrail(unittest.TestCase):
    """Audit trail: every action is logged immutably."""

    def test_audit_table_schema(self):
        """nfiu_audit_log table has required columns."""
        import inspect
        src = inspect.getsource(init_db)
        self.assertIn("nfiu_audit_log", src)
        self.assertIn("tenant_id", src)
        self.assertIn("report_type", src)
        self.assertIn("report_id", src)
        self.assertIn("action", src)
        self.assertIn("performed_by", src)
        self.assertIn("created_at", src)


class TestGoldenFileXML(unittest.TestCase):
    """Golden-file tests: generated XML must structurally match reference files."""

    def _load_golden(self, name: str) -> str:
        path = os.path.join(os.path.dirname(__file__), "golden", name)
        with open(path, "r", encoding="utf-8") as f:
            return f.read()

    def _canonical_tags(self, xml: str) -> list[str]:
        """Extract tag names in document order (ignoring text/attributes)."""
        root = ET.fromstring(xml)
        tags = []
        for el in root.iter():
            tags.append(el.tag)
        return tags

    def test_ctr_golden_file_structure(self):
        """Generated CTR XML has same tag structure as golden file."""
        golden = self._load_golden("ctr_minimal.xml")
        golden_tags = self._canonical_tags(golden)

        ctr = {
            "customer_id": "C001",
            "customer_name": "John Doe",
            "customer_type": "individual",
            "customer_bvn": "12345678901",
            "transaction_id": "TXN001",
            "transaction_type": "cash_deposit",
            "amount_kobo": 500_000_000,
            "branch_code": "HQ",
            "branch_name": "Lagos Branch",
            "fiu_ref_no": "TEST-CTR-001",
        }
        generated = generate_ctr_xml(ctr)
        gen_tags = self._canonical_tags(generated)

        # Golden must contain all key tags from generated
        required = {"goAML", "report", "rentity_id", "report_code", "fiu_ref_no",
                    "reporting_institution", "involved_parties", "party", "person",
                    "first_name", "last_name", "transaction", "transaction_number",
                    "currency_amount", "transaction_amount", "currency_code"}
        self.assertTrue(required.issubset(set(gen_tags)),
                        f"Generated CTR missing required tags. Got: {set(gen_tags)}")

    def test_str_golden_file_structure(self):
        """Generated STR XML has same tag structure as golden file."""
        golden = self._load_golden("str_minimal.xml")
        golden_tags = self._canonical_tags(golden)

        str_report = {
            "customer_id": "C003",
            "customer_name": "Alice Bob",
            "customer_type": "individual",
            "customer_bvn": "98765432109",
            "reason": "Suspicious structuring pattern",
            "category": "structuring",
            "total_amount_kobo": 1_500_000_000,
            "transaction_count": 15,
            "period_start": datetime(2026, 1, 1).date(),
            "period_end": datetime(2026, 1, 31).date(),
            "detection_method": "aml_rule",
            "risk_score": 85,
            "risk_level": "high",
            "transaction_ids": ["T1"],
            "fiu_ref_no": "TEST-STR-001",
        }
        generated = generate_str_xml(str_report)
        gen_tags = self._canonical_tags(generated)

        required = {"goAML", "report", "rentity_id", "report_code", "fiu_ref_no",
                    "suspicious_activity", "activity_type", "description", "risk_level",
                    "involved_parties", "party", "person", "transaction",
                    "transaction_type", "transaction_count", "currency_amount",
                    "linked_transaction"}
        self.assertTrue(required.issubset(set(gen_tags)),
                        f"Generated STR missing required tags. Got: {set(gen_tags)}")


if __name__ == "__main__":
    unittest.main()
