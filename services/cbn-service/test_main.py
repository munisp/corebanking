"""Tests for cbn-service"""
import os
import sys
import unittest

os.environ.setdefault("DB_HOST", "localhost")
os.environ.setdefault("DB_PORT", "5432")
os.environ.setdefault("DB_USER", "test")
os.environ.setdefault("DB_PASSWORD", "test")
os.environ.setdefault("DB_NAME", "test")
os.environ.setdefault("JWT_SECRET", "test-secret")

sys.path.insert(0, os.path.dirname(__file__))

from main import validate_jwt, CBNReport


class TestJWTValidation(unittest.TestCase):
    def test_missing_token(self):
        claims, err = validate_jwt({})
        self.assertIsNone(claims)
        self.assertEqual(err, "Missing Bearer token")

    def test_malformed_token(self):
        claims, err = validate_jwt({"Authorization": "Bearer bad"})
        self.assertIsNone(claims)
        self.assertIn("Invalid", err)


class TestCBNReportModel(unittest.TestCase):
    def test_report_creation(self):
        report = CBNReport(
            report_type="MPR",
            report_date="2026-01-15",
            line_items=[{"field": "total_assets", "value": 1000000}],
            is_draft=True,
        )
        self.assertEqual(report.report_type, "MPR")
        self.assertTrue(report.is_draft)


if __name__ == "__main__":
    unittest.main()
