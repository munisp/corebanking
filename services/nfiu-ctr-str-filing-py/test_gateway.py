"""Conformance tests for NFIU gateway adapter — sandbox + live modes."""
import unittest
import os
import asyncio
import xml.etree.ElementTree as ET

os.environ.setdefault("GOAML_BANK_CODE", "054")
os.environ.setdefault("GOAML_REPORTER_NAME", "54link-test")

from gateway import (
    SandboxNFIUGateway,
    LiveNFIUGateway,
    get_gateway,
    reset_gateway,
    _current_mode,
)


class TestSandboxGateway(unittest.TestCase):
    """Sandbox/conformance mode tests."""

    def setUp(self):
        self.gw = SandboxNFIUGateway()

    def test_health_returns_reachable(self):
        """Sandbox gateway health reports reachable."""
        result = asyncio.run(self.gw.health())
        self.assertTrue(result["reachable"])
        self.assertEqual(result["mode"], "sandbox")

    def test_submit_valid_ctr_accepted(self):
        """Valid CTR XML is accepted by sandbox gateway."""
        xml = """<?xml version="1.0" encoding="UTF-8"?>
<goAML>
  <report>
    <rentity_id>054</rentity_id>
    <submission_code>E</submission_code>
    <report_indicator>A</report_indicator>
    <submission_date>2026-01-15T10:00:00</submission_date>
    <currency_code_local>NGN</currency_code_local>
    <report_code>CTR</report_code>
    <fiu_ref_no>TEST/CTR/001</fiu_ref_no>
    <reporting_institution>
      <institution_name>54link-test</institution_name>
      <institution_code>054</institution_code>
    </reporting_institution>
    <involved_parties>
      <party>
        <party_type>T</party_type>
        <person>
          <first_name>John</first_name>
          <last_name>Doe</last_name>
        </person>
      </party>
    </involved_parties>
    <transaction>
      <transaction_number>TXN001</transaction_number>
      <date_transaction>2026-01-15T10:00:00</date_transaction>
      <transaction_type>CASH_DEPOSIT</transaction_type>
      <currency_amount>
        <transaction_amount>5000000.00</transaction_amount>
        <currency_code>NGN</currency_code>
      </currency_amount>
    </transaction>
  </report>
</goAML>"""
        result = asyncio.run(self.gw.submit_ctr(xml, "TEST/CTR/001"))
        self.assertTrue(result.success)
        self.assertEqual(result.status, "accepted")
        self.assertTrue(result.gateway_ref.startswith("SANDBOX-CTR-"))
        self.assertIsNotNone(result.ack_xml)

    def test_submit_valid_str_accepted(self):
        """Valid STR XML is accepted by sandbox gateway."""
        xml = """<?xml version="1.0" encoding="UTF-8"?>
<goAML>
  <report>
    <rentity_id>054</rentity_id>
    <submission_code>E</submission_code>
    <report_indicator>A</report_indicator>
    <submission_date>2026-01-15T10:00:00</submission_date>
    <currency_code_local>NGN</currency_code_local>
    <report_code>STR</report_code>
    <fiu_ref_no>TEST/STR/001</fiu_ref_no>
    <reporting_institution>
      <institution_name>54link-test</institution_name>
      <institution_code>054</institution_code>
    </reporting_institution>
    <suspicious_activity>
      <activity_type>STRUCTURING</activity_type>
      <description>Suspicious structuring pattern</description>
      <risk_level>HIGH</risk_level>
      <risk_score>85</risk_score>
    </suspicious_activity>
    <involved_parties>
      <party>
        <party_type>S</party_type>
        <person>
          <first_name>Alice</first_name>
          <last_name>Bob</last_name>
        </person>
      </party>
    </involved_parties>
    <transaction>
      <transaction_type>AGGREGATE</transaction_type>
      <transaction_count>15</transaction_count>
      <currency_amount>
        <transaction_amount>15000000.00</transaction_amount>
        <currency_code>NGN</currency_code>
      </currency_amount>
    </transaction>
  </report>
</goAML>"""
        result = asyncio.run(self.gw.submit_str(xml, "TEST/STR/001"))
        self.assertTrue(result.success)
        self.assertEqual(result.status, "accepted")
        self.assertTrue(result.gateway_ref.startswith("SANDBOX-STR-"))

    def test_submit_invalid_xml_rejected(self):
        """Malformed XML is rejected."""
        xml = "not-valid-xml"
        result = asyncio.run(self.gw.submit_ctr(xml, "TEST/CTR/002"))
        self.assertFalse(result.success)
        self.assertEqual(result.status, "rejected")
        self.assertIn("XML parse error", str(result.detail))

    def test_submit_missing_required_element_rejected(self):
        """XML missing required <fiu_ref_no> is rejected."""
        xml = """<?xml version="1.0" encoding="UTF-8"?>
<goAML>
  <report>
    <rentity_id>054</rentity_id>
    <submission_code>E</submission_code>
    <report_indicator>A</report_indicator>
    <submission_date>2026-01-15T10:00:00</submission_date>
    <currency_code_local>NGN</currency_code_local>
    <report_code>CTR</report_code>
  </report>
</goAML>"""
        result = asyncio.run(self.gw.submit_ctr(xml, "TEST/CTR/003"))
        self.assertFalse(result.success)
        self.assertEqual(result.status, "rejected")
        self.assertIn("Missing required <fiu_ref_no>", str(result.detail))

    def test_submit_report_code_mismatch_rejected(self):
        """CTR XML with report_code='STR' is rejected."""
        xml = """<?xml version="1.0" encoding="UTF-8"?>
<goAML>
  <report>
    <rentity_id>054</rentity_id>
    <submission_code>E</submission_code>
    <report_indicator>A</report_indicator>
    <submission_date>2026-01-15T10:00:00</submission_date>
    <currency_code_local>NGN</currency_code_local>
    <report_code>STR</report_code>
    <fiu_ref_no>TEST/CTR/004</fiu_ref_no>
  </report>
</goAML>"""
        result = asyncio.run(self.gw.submit_ctr(xml, "TEST/CTR/004"))
        self.assertFalse(result.success)
        self.assertIn("report_code mismatch", str(result.detail))

    def test_query_ack_after_submission(self):
        """Querying ack for a submitted report returns correct status."""
        xml = """<?xml version="1.0" encoding="UTF-8"?>
<goAML>
  <report>
    <rentity_id>054</rentity_id>
    <submission_code>E</submission_code>
    <report_indicator>A</report_indicator>
    <submission_date>2026-01-15T10:00:00</submission_date>
    <currency_code_local>NGN</currency_code_local>
    <report_code>CTR</report_code>
    <fiu_ref_no>TEST/CTR/005</fiu_ref_no>
    <transaction>
      <transaction_number>TXN005</transaction_number>
      <currency_amount>
        <transaction_amount>5000000.00</transaction_amount>
        <currency_code>NGN</currency_code>
      </currency_amount>
    </transaction>
  </report>
</goAML>"""
        result = asyncio.run(self.gw.submit_ctr(xml, "TEST/CTR/005"))
        ack = asyncio.run(self.gw.query_ack(result.gateway_ref))
        self.assertEqual(ack.status, "accepted")
        self.assertEqual(ack.fiu_ref, "TEST/CTR/005")
        self.assertEqual(ack.gateway_ref, result.gateway_ref)

    def test_query_ack_not_found(self):
        """Querying non-existent gateway ref returns not_found."""
        ack = asyncio.run(self.gw.query_ack("NONEXISTENT"))
        self.assertEqual(ack.status, "not_found")

    def test_resubmission_same_fiu_ref(self):
        """Resubmission with same fiu_ref gets different gateway_ref."""
        xml = """<?xml version="1.0" encoding="UTF-8"?>
<goAML>
  <report>
    <rentity_id>054</rentity_id>
    <submission_code>E</submission_code>
    <report_indicator>A</report_indicator>
    <submission_date>2026-01-15T10:00:00</submission_date>
    <currency_code_local>NGN</currency_code_local>
    <report_code>CTR</report_code>
    <fiu_ref_no>TEST/CTR/006</fiu_ref_no>
    <transaction>
      <transaction_number>TXN006</transaction_number>
      <currency_amount>
        <transaction_amount>5000000.00</transaction_amount>
        <currency_code>NGN</currency_code>
      </currency_amount>
    </transaction>
  </report>
</goAML>"""
        r1 = asyncio.run(self.gw.submit_ctr(xml, "TEST/CTR/006"))
        r2 = asyncio.run(self.gw.submit_ctr(xml, "TEST/CTR/006"))
        self.assertNotEqual(r1.gateway_ref, r2.gateway_ref)
        self.assertTrue(r1.success)
        self.assertTrue(r2.success)


class TestFactory(unittest.TestCase):
    """Gateway factory tests."""

    def tearDown(self):
        reset_gateway()

    def test_default_mode_is_sandbox(self):
        """Default mode is sandbox when NFIU_GATEWAY_MODE is not set."""
        self.assertEqual(_current_mode(), "sandbox")
        gw = get_gateway()
        self.assertIsInstance(gw, SandboxNFIUGateway)

    def test_invalid_mode_raises(self):
        """Invalid mode raises RuntimeError."""
        os.environ["NFIU_GATEWAY_MODE"] = "invalid"
        reset_gateway()
        with self.assertRaises(RuntimeError) as ctx:
            get_gateway()
        self.assertIn("Unrecognised", str(ctx.exception))
        # restore
        os.environ["NFIU_GATEWAY_MODE"] = "sandbox"
        reset_gateway()


class TestLiveGatewayInit(unittest.TestCase):
    """Live gateway initialisation tests."""

    def test_live_requires_url(self):
        """Live mode without GOAML_API_URL raises RuntimeError."""
        env = os.environ.copy()
        os.environ["NFIU_GATEWAY_MODE"] = "live"
        os.environ.pop("GOAML_API_URL", None)
        os.environ.pop("GOAML_API_KEY", None)
        reset_gateway()
        with self.assertRaises(RuntimeError) as ctx:
            get_gateway()
        self.assertIn("GOAML_API_URL", str(ctx.exception))
        # restore
        os.environ.clear()
        os.environ.update(env)
        reset_gateway()

    def test_live_requires_key(self):
        """Live mode without GOAML_API_KEY raises RuntimeError."""
        env = os.environ.copy()
        os.environ["NFIU_GATEWAY_MODE"] = "live"
        os.environ["GOAML_API_URL"] = "https://nfiu.gov.ng"
        os.environ.pop("GOAML_API_KEY", None)
        reset_gateway()
        with self.assertRaises(RuntimeError) as ctx:
            get_gateway()
        self.assertIn("GOAML_API_KEY", str(ctx.exception))
        # restore
        os.environ.clear()
        os.environ.update(env)
        reset_gateway()


if __name__ == "__main__":
    unittest.main()
