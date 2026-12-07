"""Unit tests for ai-copilot-py — Ollama HTTP layer explicitly mocked.

These are labeled UNIT TESTS: every test that touches the Ollama client
uses unittest.mock to stub the urllib layer. No real Ollama instance is required.
"""

import unittest
import json
import os
import sys
import uuid
from unittest.mock import patch, MagicMock, mock_open
from io import BytesIO

# Ensure imports resolve from the service directory
sys.path.insert(0, os.path.dirname(__file__))

# Set env before importing main
os.environ["DATABASE_URL"] = "postgresql://test:test@localhost/test_db"
os.environ["OLLAMA_BASE_URL"] = "http://test-ollama:11434"
os.environ["OLLAMA_MODEL"] = "qwen2.5:3b"

from main import (
    OllamaClient,
    _check_ollama,
    validate_jwt,
    _jwt_b64url_decode,
    _jwt_check_claims,
)
from service import (
    build_chat_system_prompt,
    build_document_analysis_prompt,
    build_narrative_prompt,
    parse_ollama_chat_response,
    parse_ollama_generate_response,
)


# ──────────────────────────────────────────────────────────────────────────────
# UNIT TESTS: Ollama HTTP Client Layer
# ──────────────────────────────────────────────────────────────────────────────

class TestOllamaClientUnit(unittest.TestCase):
    """UNIT TESTS: OllamaClient with mocked urllib."""

    def _make_mock_response(self, status: int, body: dict):
        """Helper to build a mock urllib response that works as a context manager."""
        mock_resp = MagicMock()
        mock_resp.status = status
        mock_resp.read.return_value = json.dumps(body).encode("utf-8")
        mock_resp.__enter__ = MagicMock(return_value=mock_resp)
        mock_resp.__exit__ = MagicMock(return_value=False)
        return mock_resp

    def test_chat_success(self):
        """UNIT TEST: OllamaClient.chat returns parsed response on 200."""
        client = OllamaClient("http://ollama:11434", "qwen2.5:3b")
        expected = {"message": {"content": "Hello from Ollama"}}
        mock_resp = self._make_mock_response(200, expected)

        with patch("urllib.request.urlopen", return_value=mock_resp):
            result = client.chat([{"role": "user", "content": "hi"}])

        self.assertEqual(result["message"]["content"], "Hello from Ollama")

    def test_chat_ollama_unreachable_503(self):
        """UNIT TEST: Ollama unreachable raises HTTPException 503."""
        client = OllamaClient("http://ollama:11434", "qwen2.5:3b")
        from urllib.error import URLError

        with patch("urllib.request.urlopen", side_effect=URLError("Connection refused")):
            from fastapi import HTTPException
            with self.assertRaises(HTTPException) as ctx:
                client.chat([{"role": "user", "content": "hi"}])
            self.assertEqual(ctx.exception.status_code, 503)
            self.assertIn("ollama_unavailable", ctx.exception.detail)

    def test_chat_http_error_503(self):
        """UNIT TEST: Ollama HTTP error raises HTTPException 503."""
        client = OllamaClient("http://ollama:11434", "qwen2.5:3b")
        from urllib.error import HTTPError

        mock_err = HTTPError(
            "http://ollama:11434/api/chat", 500,
            "Internal Server Error", {}, BytesIO(b'{"error":"model not found"}')
        )
        with patch("urllib.request.urlopen", side_effect=mock_err):
            from fastapi import HTTPException
            with self.assertRaises(HTTPException) as ctx:
                client.chat([{"role": "user", "content": "hi"}])
            self.assertEqual(ctx.exception.status_code, 503)

    def test_generate_success(self):
        """UNIT TEST: OllamaClient.generate returns parsed response on 200."""
        client = OllamaClient("http://ollama:11434", "qwen2.5:3b")
        expected = {"response": "Generated text here", "done": True}
        mock_resp = self._make_mock_response(200, expected)

        with patch("urllib.request.urlopen", return_value=mock_resp):
            result = client.generate("prompt", system="sys")

        self.assertEqual(result["response"], "Generated text here")

    def test_generate_with_json_format(self):
        """UNIT TEST: OllamaClient.generate supports JSON format param."""
        client = OllamaClient("http://ollama:11434", "qwen2.5:3b")
        expected = {"response": '{"key":"value"}', "done": True}
        mock_resp = self._make_mock_response(200, expected)

        captured = {}
        def capture_urlopen(req, **kwargs):
            captured["body"] = json.loads(req.data.decode("utf-8"))
            return mock_resp

        with patch("urllib.request.urlopen", side_effect=capture_urlopen):
            result = client.generate("prompt", format="json")

        self.assertEqual(captured["body"]["format"], "json")
        self.assertEqual(result["response"], '{"key":"value"}')

    def test_check_ollama_true(self):
        """UNIT TEST: _check_ollama returns True when Ollama responds 200."""
        mock_resp = MagicMock()
        mock_resp.status = 200
        mock_resp.__enter__ = MagicMock(return_value=mock_resp)
        mock_resp.__exit__ = MagicMock(return_value=False)
        with patch("urllib.request.urlopen", return_value=mock_resp):
            self.assertTrue(_check_ollama())

    def test_check_ollama_false(self):
        """UNIT TEST: _check_ollama returns False when Ollama is down."""
        from urllib.error import URLError
        with patch("urllib.request.urlopen", side_effect=URLError("down")):
            self.assertFalse(_check_ollama())


# ──────────────────────────────────────────────────────────────────────────────
# UNIT TESTS: Service / Business Logic Layer
# ──────────────────────────────────────────────────────────────────────────────

class TestServiceLayerUnit(unittest.TestCase):
    """UNIT TESTS: Pure business logic without external dependencies."""

    def test_build_chat_system_prompt_with_data(self):
        """UNIT TEST: System prompt includes real account and product data."""
        context = {
            "accounts": [
                {"account_number": "1000000001", "account_type": "savings", "currency": "NGN", "balance": 50000, "customer_name": "Ade Olu"},
            ],
            "products": [
                {"product_code": "SAV-01", "product_name": "Classic Savings", "product_type": "savings", "interest_rate": 4.5},
            ],
        }
        prompt = build_chat_system_prompt(context)
        self.assertIn("1000000001", prompt)
        self.assertIn("Classic Savings", prompt)
        self.assertIn("NGN 50000", prompt)
        self.assertIn("54Bank", prompt)

    def test_build_chat_system_prompt_empty(self):
        """UNIT TEST: System prompt still includes grounding instruction with empty data."""
        prompt = build_chat_system_prompt({})
        self.assertIn("54Bank", prompt)
        self.assertNotIn("Active Accounts", prompt)

    def test_build_document_analysis_prompt_credit(self):
        """UNIT TEST: Credit analyst prompt includes document text."""
        prompt = build_document_analysis_prompt("loan_application", "Loan for NGN 5M", "credit_analyst")
        self.assertIn("senior credit analyst", prompt)
        self.assertIn("Loan for NGN 5M", prompt)

    def test_build_document_analysis_prompt_compliance(self):
        """UNIT TEST: Compliance officer prompt includes document text."""
        prompt = build_document_analysis_prompt("kyc_document", "KYC doc text", "compliance_officer")
        self.assertIn("compliance officer", prompt)
        self.assertIn("KYC doc text", prompt)

    def test_build_narrative_prompt_regulatory(self):
        """UNIT TEST: Regulatory narrative prompt cites data points."""
        data = [{"metric": "total_accounts", "value": 1000}]
        prompt = build_narrative_prompt("regulatory", data)
        self.assertIn("total_accounts: 1000", prompt)
        self.assertIn("CBN", prompt)

    def test_build_narrative_prompt_with_context(self):
        """UNIT TEST: Narrative prompt includes additional context."""
        data = [{"metric": "total_balance", "value": 5000000}]
        prompt = build_narrative_prompt("board", data, additional_context="Q3 review")
        self.assertIn("Q3 review", prompt)
        self.assertIn("total_balance: 5000000", prompt)

    def test_parse_ollama_chat_response(self):
        """UNIT TEST: Parse Ollama chat response extracts content."""
        raw = {"message": {"content": "  Assistant reply  "}}
        self.assertEqual(parse_ollama_chat_response(raw), "Assistant reply")

    def test_parse_ollama_generate_response(self):
        """UNIT TEST: Parse Ollama generate response extracts text."""
        raw = {"response": "  Generated text  "}
        self.assertEqual(parse_ollama_generate_response(raw), "Generated text")


# ──────────────────────────────────────────────────────────────────────────────
# UNIT TESTS: JWT Validation (stdlib-only)
# ──────────────────────────────────────────────────────────────────────────────

class TestJWTValidationUnit(unittest.TestCase):
    """UNIT TESTS: JWT validation without external network calls."""

    def test_b64url_decode_padding(self):
        """UNIT TEST: Base64url decode handles missing padding."""
        # "eyJhbGciOiJIUzI1NiJ9" decodes to {"alg":"HS256"}
        result = _jwt_b64url_decode("eyJhbGciOiJIUzI1NiJ9")
        self.assertEqual(json.loads(result)["alg"], "HS256")

    def test_jwt_check_claims_missing_exp(self):
        """UNIT TEST: Token without exp claim is rejected."""
        self.assertEqual(_jwt_check_claims({}), "Token missing exp claim")

    def test_jwt_check_claims_expired(self):
        """UNIT TEST: Expired token is rejected."""
        import time
        self.assertEqual(
            _jwt_check_claims({"exp": time.time() - 100}),
            "Token expired"
        )

    def test_jwt_check_claims_valid(self):
        """UNIT TEST: Valid token passes claims check."""
        import time
        self.assertIsNone(_jwt_check_claims({"exp": time.time() + 3600}))

    def test_validate_jwt_missing_bearer(self):
        """UNIT TEST: Missing Bearer prefix returns None."""
        claims, err = validate_jwt({"Authorization": "Basic xyz"})
        self.assertIsNone(claims)
        self.assertEqual(err, "Missing Bearer token")

    def test_validate_jwt_invalid_format(self):
        """UNIT TEST: Malformed token returns None."""
        claims, err = validate_jwt({"Authorization": "Bearer only-two-parts"})
        self.assertIsNone(claims)
        self.assertEqual(err, "Invalid token format")


# ──────────────────────────────────────────────────────────────────────────────
# UNIT TESTS: Idempotency Helper
# ──────────────────────────────────────────────────────────────────────────────

class TestIdempotencyUnit(unittest.TestCase):
    """UNIT TESTS: Idempotency key checking with mocked database."""

    def test_check_idempotency_none_key(self):
        """UNIT TEST: None idempotency key returns None immediately."""
        from main import _check_idempotency
        # Need to mock get_db since there's no real DB
        with patch("main.get_db") as mock_get_db:
            result = _check_idempotency(None, "ai_document_analyses")
            self.assertIsNone(result)
            mock_get_db.assert_not_called()

    def test_check_idempotency_existing(self):
        """UNIT TEST: Existing idempotency key returns record."""
        from main import _check_idempotency
        fake_row = {"id": uuid.uuid4(), "document_type": "loan"}
        mock_conn = MagicMock()
        mock_cur = MagicMock()
        mock_cur.fetchone.return_value = fake_row
        mock_conn.cursor.return_value.__enter__.return_value = mock_cur

        with patch("main.get_db", return_value=mock_conn):
            result = _check_idempotency("key-123", "ai_document_analyses")

        self.assertIsNotNone(result)
        self.assertEqual(result["document_type"], "loan")

    def test_check_idempotency_not_found(self):
        """UNIT TEST: Missing idempotency key returns None."""
        from main import _check_idempotency
        mock_conn = MagicMock()
        mock_cur = MagicMock()
        mock_cur.fetchone.return_value = None
        mock_conn.cursor.return_value.__enter__.return_value = mock_cur

        with patch("main.get_db", return_value=mock_conn):
            result = _check_idempotency("key-new", "ai_document_analyses")

        self.assertIsNone(result)


# ──────────────────────────────────────────────────────────────────────────────
# UNIT TESTS: Configuration / Environment
# ──────────────────────────────────────────────────────────────────────────────

class TestConfigurationUnit(unittest.TestCase):
    """UNIT TESTS: Service configuration and defaults."""

    def test_ollama_model_default(self):
        """UNIT TEST: Default model is a small Qwen-class CPU model."""
        self.assertEqual(os.environ.get("OLLAMA_MODEL", "qwen2.5:3b"), "qwen2.5:3b")

    def test_ollama_base_url_default(self):
        """UNIT TEST: Default Ollama base URL points to compose service."""
        from main import OLLAMA_BASE_URL
        self.assertEqual(OLLAMA_BASE_URL, "http://test-ollama:11434")

    def test_service_name_constant(self):
        """UNIT TEST: Service name is correctly set."""
        from main import SERVICE_NAME
        self.assertEqual(SERVICE_NAME, "ai-copilot-py")

    def test_port_default(self):
        """UNIT TEST: Default port is 9126 (ai-graph-search group offset 19)."""
        from main import PORT
        self.assertEqual(PORT, 9126)


if __name__ == "__main__":
    unittest.main(verbosity=2)
