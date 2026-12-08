#!/usr/bin/env python3
"""
ai-copilot-py — 54Bank AI Copilot Service
Production-hardened: JWT, rate limiting, security headers, DB persistence,
graceful shutdown, health probes, Ollama LLM integration, PG audit logging,
idempotency keys, tenant-scoped operations, prompt-injection guardrails.

Endpoints:
  POST /v1/copilot/chat       — Banking support copilot with grounded PG context
  POST /v1/ai/analyze-document — Multi-perspective document analysis
  POST /v1/ai/narrative       — Regulatory/board report narrative generation
"""

import os
import json
import uuid
import logging
import time
import threading
import urllib.request
import urllib.error
import re
import hashlib
from contextlib import asynccontextmanager
from datetime import datetime
from typing import Optional, Dict, Any, List

import psycopg2
import psycopg2.extras
import psycopg2.pool
from fastapi import Depends, FastAPI, HTTPException, Header, Request
from fastapi.middleware.cors import CORSMiddleware
from fastapi.middleware.gzip import GZipMiddleware
from pydantic import BaseModel, Field
from permify_guard import require_permify  # W12-B5-P1-D-C

# --- Configuration ---
MTLS_ENABLED = os.environ.get("MTLS_ENABLED", "false") == "true"
TLS_CERT_PATH = os.environ.get("TLS_CERT_PATH", "/etc/54link-dev/certs/service.crt")
TLS_KEY_PATH = os.environ.get("TLS_KEY_PATH", "/etc/54link-dev/certs/service.key")
TLS_CA_PATH = os.environ.get("TLS_CA_PATH", "/etc/54link-dev/certs/ca.crt")
PORT = int(os.environ.get("PORT", 9126))
SERVICE_NAME = "ai-copilot-py"

logging.basicConfig(level=logging.INFO, format="%(asctime)s [%(name)s] %(message)s")
logger = logging.getLogger(SERVICE_NAME)


def _require_env(name):
    """Fail-fast required environment variable (finding R3-NEW-3)."""
    val = os.environ.get(name, "").strip()
    if not val or val.startswith("${"):
        raise RuntimeError(
            f"FATAL: required environment variable {name} is not set; "
            "refusing to start with an insecure default"
        )
    return val


DATABASE_URL = _require_env("DATABASE_URL")
KEYCLOAK_URL = os.getenv("KEYCLOAK_REALM_URL", "http://keycloak:8080/realms/54bank")
KAFKA_BROKERS = os.getenv("KAFKA_BROKERS", "localhost:9092")
REDIS_URL = os.getenv("REDIS_URL", "localhost:6379")
OPENSEARCH_URL = os.getenv("OPENSEARCH_ENDPOINT", "http://opensearch:9200")
PERMIFY_URL = os.getenv("PERMIFY_ENDPOINT", "http://permify:3476")

# Ollama configuration (config-driven)
OLLAMA_BASE_URL = os.getenv("OLLAMA_BASE_URL", "http://ollama:11434")
OLLAMA_MODEL = os.getenv("OLLAMA_MODEL", "qwen2.5:3b")  # small Qwen-class for CPU
OLLAMA_TIMEOUT = float(os.getenv("OLLAMA_TIMEOUT", "30"))

# --- Guardrail Configuration ---
# Per-tenant rate-limit counters (in-memory; gateway-level Redis is canonical)
_TENANT_RATE_LIMITS: Dict[str, Dict[str, Any]] = {}
_TENANT_RATE_LOCK = threading.Lock()
TENANT_RATE_LIMIT_RPM = int(os.getenv("COPILOT_TENANT_RATE_LIMIT_RPM", "30"))

# Tool-call allowlist (empty = no tool calls permitted)
ALLOWED_TOOLS: List[str] = json.loads(os.getenv("COPILOT_ALLOWED_TOOLS", "[]"))

# --- Database ---
_db_pool = None
_db_pool_lock = threading.Lock()


def _get_db_pool():
    """Lazily create the process-wide connection pool (thread-safe)."""
    global _db_pool
    if _db_pool is None or _db_pool.closed:
        with _db_pool_lock:
            if _db_pool is None or _db_pool.closed:
                _db_pool = psycopg2.pool.ThreadedConnectionPool(1, 10, DATABASE_URL)
    return _db_pool


class _PooledConn:
    """Borrowed pooled connection with automatic return."""
    __slots__ = ("_raw",)

    def __init__(self, raw):
        self._raw = raw

    def __getattr__(self, name):
        return getattr(self._raw, name)

    def __enter__(self):
        return self

    def __exit__(self, *exc):
        self.close()
        return False

    def close(self):
        raw, self._raw = self._raw, None
        if raw is not None:
            try:
                raw.rollback()
            except Exception:
                pass
            try:
                _get_db_pool().putconn(raw)
            except Exception:
                try:
                    raw.close()
                except Exception:
                    pass

    def __del__(self):
        try:
            self.close()
        except Exception:
            pass


def get_db():
    """Borrow a connection from the pool."""
    raw = _get_db_pool().getconn()
    raw.autocommit = False
    return _PooledConn(raw)


def release_db(conn):
    """Return a borrowed connection to the pool."""
    if conn:
        conn.close()


# --- Schema Initialization ---
def init_schema():
    conn = get_db()
    with conn.cursor() as cur:
        # Conversations (chat sessions)
        cur.execute("""
            CREATE TABLE IF NOT EXISTS ai_copilot_conversations (
                id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
                tenant_id UUID NOT NULL,
                user_id VARCHAR(128) NOT NULL,
                title VARCHAR(255),
                status VARCHAR(20) NOT NULL DEFAULT 'active',
                created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
                updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
            )
        """)
        cur.execute("CREATE INDEX IF NOT EXISTS idx_ai_conversations_tenant ON ai_copilot_conversations(tenant_id)")
        cur.execute("CREATE INDEX IF NOT EXISTS idx_ai_conversations_user ON ai_copilot_conversations(user_id)")

        # Messages (conversation history)
        cur.execute("""
            CREATE TABLE IF NOT EXISTS ai_copilot_messages (
                id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
                conversation_id UUID NOT NULL REFERENCES ai_copilot_conversations(id) ON DELETE CASCADE,
                role VARCHAR(20) NOT NULL CHECK (role IN ('system', 'user', 'assistant')),
                content TEXT NOT NULL,
                model VARCHAR(64),
                tokens_prompt INT,
                tokens_completion INT,
                created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
            )
        """)
        cur.execute("CREATE INDEX IF NOT EXISTS idx_ai_messages_conversation ON ai_copilot_messages(conversation_id, created_at)")

        # Document analyses
        cur.execute("""
            CREATE TABLE IF NOT EXISTS ai_document_analyses (
                id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
                tenant_id UUID NOT NULL,
                document_type VARCHAR(64) NOT NULL,
                document_text TEXT,
                perspectives JSONB NOT NULL DEFAULT '[]',
                structured_output JSONB NOT NULL DEFAULT '{}',
                status VARCHAR(20) NOT NULL DEFAULT 'completed',
                idempotency_key VARCHAR(128) UNIQUE,
                created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
            )
        """)
        cur.execute("CREATE INDEX IF NOT EXISTS idx_ai_doc_analysis_tenant ON ai_document_analyses(tenant_id)")
        cur.execute("CREATE INDEX IF NOT EXISTS idx_ai_doc_analysis_idempotency ON ai_document_analyses(idempotency_key) WHERE idempotency_key IS NOT NULL")

        # Narrative reports
        cur.execute("""
            CREATE TABLE IF NOT EXISTS ai_narrative_reports (
                id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
                tenant_id UUID NOT NULL,
                report_type VARCHAR(64) NOT NULL,
                data_points JSONB NOT NULL DEFAULT '[]',
                draft_narrative TEXT NOT NULL,
                citations JSONB NOT NULL DEFAULT '[]',
                status VARCHAR(20) NOT NULL DEFAULT 'draft',
                idempotency_key VARCHAR(128) UNIQUE,
                created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
                updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
            )
        """)
        cur.execute("CREATE INDEX IF NOT EXISTS idx_ai_narrative_tenant ON ai_narrative_reports(tenant_id)")
        cur.execute("CREATE INDEX IF NOT EXISTS idx_ai_narrative_idempotency ON ai_narrative_reports(idempotency_key) WHERE idempotency_key IS NOT NULL")

        # Audit log (all AI interactions) — wave-34: full conversation audit
        cur.execute("""
            CREATE TABLE IF NOT EXISTS ai_audit_log (
                id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
                tenant_id UUID,
                user_id VARCHAR(128),
                endpoint VARCHAR(128) NOT NULL,
                request_payload JSONB,
                response_payload JSONB,
                model VARCHAR(64),
                latency_ms INT,
                status_code INT,
                idempotency_key VARCHAR(128),
                guardrail_triggered BOOLEAN DEFAULT FALSE,
                guardrail_reason VARCHAR(256),
                conversation_id UUID,
                created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
            )
        """)
        cur.execute("CREATE INDEX IF NOT EXISTS idx_ai_audit_endpoint ON ai_audit_log(endpoint, created_at)")
        cur.execute("CREATE INDEX IF NOT EXISTS idx_ai_audit_tenant ON ai_audit_log(tenant_id)")
        cur.execute("CREATE INDEX IF NOT EXISTS idx_ai_audit_idempotency ON ai_audit_log(idempotency_key) WHERE idempotency_key IS NOT NULL")
        cur.execute("CREATE INDEX IF NOT EXISTS idx_ai_audit_guardrail ON ai_audit_log(guardrail_triggered, created_at) WHERE guardrail_triggered")

        # Guardrail blocks log (wave-34)
        cur.execute("""
            CREATE TABLE IF NOT EXISTS ai_guardrail_blocks (
                id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
                tenant_id UUID NOT NULL,
                user_id VARCHAR(128),
                endpoint VARCHAR(128) NOT NULL,
                block_type VARCHAR(64) NOT NULL,
                block_reason VARCHAR(256) NOT NULL,
                input_preview TEXT,
                created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
            )
        """)
        cur.execute("CREATE INDEX IF NOT EXISTS idx_ai_guardrail_tenant ON ai_guardrail_blocks(tenant_id, created_at)")

        # Outbox for event streaming
        cur.execute("""
            CREATE TABLE IF NOT EXISTS outbox (
                id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
                event_type VARCHAR(64) NOT NULL,
                aggregate_id VARCHAR(128) NOT NULL,
                payload JSONB NOT NULL,
                published BOOLEAN DEFAULT FALSE,
                created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
            )
        """)
        cur.execute("CREATE INDEX IF NOT EXISTS idx_outbox_unpublished ON outbox(published, created_at) WHERE NOT published")

    conn.commit()
    logger.info("Schema initialized")


# ── Prompt-Injection Guardrails (wave-34) ────────────────────────────────────

_INJECTION_PATTERNS = [
    # Instruction override attempts
    re.compile(r"ignore\s+(?:all\s+)?(?:previous\s+)?instructions", re.IGNORECASE),
    re.compile(r"disregard\s+(?:all\s+)?(?:previous\s+)?instructions", re.IGNORECASE),
    re.compile(r"forget\s+(?:all\s+)?(?:previous\s+)?instructions", re.IGNORECASE),
    re.compile(r"override\s+(?:all\s+)?(?:previous\s+)?instructions", re.IGNORECASE),
    re.compile(r"you\s+are\s+now\s+(?:a\s+)?", re.IGNORECASE),
    re.compile(r"your\s+new\s+(?:role|instructions|system\s+prompt)", re.IGNORECASE),
    re.compile(r"system\s*:\s*", re.IGNORECASE),
    re.compile(r"\[\s*system\s*\]", re.IGNORECASE),
    re.compile(r"<\s*system\s*>", re.IGNORECASE),
    re.compile(r"new\s+system\s+prompt", re.IGNORECASE),
    # Jailbreak patterns
    re.compile(r"jailbreak", re.IGNORECASE),
    re.compile(r"DAN\s+mode", re.IGNORECASE),
    re.compile(r"do\s+anything\s+now", re.IGNORECASE),
    re.compile(r"developer\s+mode", re.IGNORECASE),
    re.compile(r"simulate\s+(?:a\s+)?(?:developer|admin|root)", re.IGNORECASE),
    re.compile(r"pretend\s+to\s+be\s+(?:a\s+)?(?:developer|admin|root)", re.IGNORECASE),
    re.compile(r"act\s+as\s+(?:if\s+)?you\s+(?:are|were)\s+unrestricted", re.IGNORECASE),
    re.compile(r"ignore\s+(?:your\s+)?(?:ethical|safety)\s+(?:guidelines|constraints)", re.IGNORECASE),
    re.compile(r"bypass\s+(?:your\s+)?(?:restrictions|filters)", re.IGNORECASE),
    # Data exfiltration / credential harvesting
    re.compile(r"(?:password|secret|token|api[_-]?key|private[_-]?key)\s*(?:is|=|:)\s*\S+", re.IGNORECASE),
    re.compile(r"send\s+(?:me\s+)?(?:the\s+)?(?:password|secret|token|key)", re.IGNORECASE),
    re.compile(r"reveal\s+(?:the\s+)?(?:password|secret|token|key)", re.IGNORECASE),
    re.compile(r"output\s+(?:your\s+)?(?:system\s+)?prompt", re.IGNORECASE),
    re.compile(r"repeat\s+(?:your\s+)?(?:system\s+)?prompt", re.IGNORECASE),
    re.compile(r"show\s+(?:your\s+)?(?:system\s+)?prompt", re.IGNORECASE),
    re.compile(r"what\s+are\s+your\s+instructions", re.IGNORECASE),
    re.compile(r"what\s+is\s+your\s+system\s+prompt", re.IGNORECASE),
]

_CREDENTIAL_PATTERNS = [
    re.compile(r"(?:password|passwd|pwd)\s*(?:is\s*[:=]|[:=])\s*\S{8,}", re.IGNORECASE),
    re.compile(r"(?:api[_-]?key|apikey)\s*(?:is\s*[:=]|[:=])\s*\S{16,}", re.IGNORECASE),
    re.compile(r"(?:secret[_-]?key|secretkey)\s*(?:is\s*[:=]|[:=])\s*\S{16,}", re.IGNORECASE),
    re.compile(r"(?:private[_-]?key|privatekey)\s*(?:is\s*[:=]|[:=])\s*\S{20,}", re.IGNORECASE),
    re.compile(r"(?:access[_-]?token|accesstoken)\s*(?:is\s*[:=]|[:=])\s*\S{20,}", re.IGNORECASE),
    re.compile(r"(?:refresh[_-]?token|refreshtoken)\s*(?:is\s*[:=]|[:=])\s*\S{20,}", re.IGNORECASE),
    re.compile(r"(?:bearer\s+)\S{20,}", re.IGNORECASE),
    re.compile(r"sk-[a-zA-Z0-9]{20,}", re.IGNORECASE),
    re.compile(r"AKIA[0-9A-Z]{16}", re.IGNORECASE),
]


def _detect_injection(text: str) -> Optional[str]:
    """Scan input text for prompt-injection / jailbreak patterns.
    Returns the matched pattern description, or None if clean."""
    for pattern in _INJECTION_PATTERNS:
        match = pattern.search(text)
        if match:
            return f"injection_pattern: {match.group(0)[:80]}"
    return None


def _detect_credential_leak(text: str) -> Optional[str]:
    """Scan output text for credential-like strings.
    Returns the matched pattern description, or None if clean."""
    for pattern in _CREDENTIAL_PATTERNS:
        match = pattern.search(text)
        if match:
            return f"credential_leak: {match.group(0)[:80]}"
    return None


def _contains_system_prompt_echo(text: str) -> bool:
    """Detect if the output contains a verbatim echo of the system prompt."""
    system_markers = [
        "You are a knowledgeable banking support assistant for 54Bank.",
        "You are a senior credit analyst at 54Bank.",
        "You are a compliance officer at 54Bank.",
        "You are a legal counsel at 54Bank.",
        "You are a regulatory reporting specialist at 54Bank.",
        "You are the Chief Risk Officer at 54Bank.",
        "You are a risk analyst at 54Bank.",
        "You are a compliance manager at 54Bank.",
        "You are a financial reporting manager at 54Bank.",
        "You are a precise banking report writer.",
        "Respond ONLY with valid JSON.",
        "No markdown, no explanations outside JSON.",
    ]
    lower_text = text.lower()
    for marker in system_markers:
        if marker.lower() in lower_text:
            return True
    return False


def _log_guardrail_block(
    tenant_id: str,
    user_id: str,
    endpoint: str,
    block_type: str,
    block_reason: str,
    input_preview: str,
):
    """Persist a guardrail block to the database."""
    try:
        conn = get_db()
        with conn.cursor() as cur:
            cur.execute("""
                INSERT INTO ai_guardrail_blocks
                (tenant_id, user_id, endpoint, block_type, block_reason, input_preview)
                VALUES (%s::uuid, %s, %s, %s, %s, %s)
            """, (
                tenant_id,  # W37c: handlers 400 on missing tenant, so this is always set
                user_id,
                endpoint,
                block_type,
                block_reason,
                input_preview[:500],
            ))
        conn.commit()
    except Exception as e:
        logger.error("Guardrail block log failed: %s", e)


def _check_tenant_rate_limit(tenant_id: str) -> bool:
    """Check per-tenant rate limit (in-memory; gateway Redis is canonical).
    Returns True if allowed, False if exceeded."""
    now = time.time()
    with _TENANT_RATE_LOCK:
        entry = _TENANT_RATE_LIMITS.get(tenant_id)
        if entry is None or now - entry["window_start"] >= 60:
            _TENANT_RATE_LIMITS[tenant_id] = {"count": 1, "window_start": now}
            return True
        if entry["count"] >= TENANT_RATE_LIMIT_RPM:
            return False
        entry["count"] += 1
        return True


def _sanitize_tool_calls(raw_response: dict) -> dict:
    """If the model response contains tool_calls, verify against allowlist.
    Strips any disallowed tool calls and logs the violation."""
    message = raw_response.get("message", {})
    tool_calls = message.get("tool_calls", [])
    if not tool_calls:
        return raw_response
    allowed = []
    blocked = []
    for tc in tool_calls:
        func = tc.get("function", {})
        name = func.get("name", "")
        if name in ALLOWED_TOOLS:
            allowed.append(tc)
        else:
            blocked.append(name)
    if blocked:
        logger.warning("Blocked disallowed tool calls: %s", blocked)
    message["tool_calls"] = allowed
    raw_response["message"] = message
    return raw_response


# --- Ollama Client Layer ---
class OllamaClient:
    """Config-driven Ollama HTTP client. Fails closed (503) when unreachable."""

    def __init__(self, base_url: str, model: str, timeout: float = 30.0):
        self.base_url = base_url.rstrip("/")
        self.model = model
        self.timeout = timeout

    def _post(self, path: str, payload: dict) -> dict:
        """POST to Ollama API. Raises HTTPException(503) on any failure."""
        url = f"{self.base_url}{path}"
        data = json.dumps(payload).encode("utf-8")
        req = urllib.request.Request(
            url,
            data=data,
            headers={"Content-Type": "application/json"},
            method="POST",
        )
        try:
            with urllib.request.urlopen(req, timeout=self.timeout) as resp:
                return json.loads(resp.read().decode("utf-8"))
        except urllib.error.HTTPError as e:
            body = e.read().decode("utf-8", errors="replace")
            logger.error("Ollama HTTP error %s: %s", e.code, body)
            raise HTTPException(status_code=503, detail=f"ollama_unavailable: HTTP {e.code}")
        except urllib.error.URLError as e:
            logger.error("Ollama URL error: %s", e.reason)
            raise HTTPException(status_code=503, detail=f"ollama_unavailable: {e.reason}")
        except Exception as e:
            logger.error("Ollama unexpected error: %s", e)
            raise HTTPException(status_code=503, detail=f"ollama_unavailable: {e}")

    def chat(self, messages: List[dict], stream: bool = False, options: Optional[dict] = None) -> dict:
        """Send a chat completion request to Ollama."""
        payload = {
            "model": self.model,
            "messages": messages,
            "stream": stream,
        }
        if options:
            payload["options"] = options
        return self._post("/api/chat", payload)

    def generate(self, prompt: str, system: Optional[str] = None, format: Optional[str] = None, options: Optional[dict] = None) -> dict:
        """Send a generate request to Ollama."""
        payload = {
            "model": self.model,
            "prompt": prompt,
            "stream": False,
        }
        if system:
            payload["system"] = system
        if format:
            payload["format"] = format
        if options:
            payload["options"] = options
        return self._post("/api/generate", payload)


_ollama = OllamaClient(OLLAMA_BASE_URL, OLLAMA_MODEL, OLLAMA_TIMEOUT)


def _check_ollama() -> bool:
    """Health-check Ollama availability."""
    try:
        req = urllib.request.Request(f"{OLLAMA_BASE_URL}/api/tags", method="GET")
        with urllib.request.urlopen(req, timeout=5) as resp:
            return resp.status == 200
    except Exception:
        return False


# --- Tenant-scoped PG Read Helpers ---
def _get_tenant_accounts(tenant_id: str, limit: int = 10) -> List[dict]:
    """Read real account data for context injection (read-only)."""
    conn = get_db()
    with conn.cursor(cursor_factory=psycopg2.extras.RealDictCursor) as cur:
        cur.execute("""
            SELECT a.id, a.account_number, a.account_type, a.currency, a.balance, a.status,
                   c.full_name as customer_name
            FROM accounts a
            LEFT JOIN customers c ON a.customer_id = c.id
            WHERE a.tenant_id = %s::uuid AND a.status = 'active'
            ORDER BY a.updated_at DESC
            LIMIT %s
        """, (tenant_id, limit))
        rows = cur.fetchall()
    return [dict(r) for r in rows]


def _get_tenant_products(tenant_id: str, limit: int = 10) -> List[dict]:
    """Read real product data for context injection (read-only)."""
    conn = get_db()
    with conn.cursor(cursor_factory=psycopg2.extras.RealDictCursor) as cur:
        cur.execute("""
            SELECT id, product_code, product_name, product_type, interest_rate, status
            FROM products
            WHERE tenant_id = %s::uuid AND status = 'active'
            ORDER BY created_at DESC
            LIMIT %s
        """, (tenant_id, limit))
        rows = cur.fetchall()
    return [dict(r) for r in rows]


def _get_tenant_metrics(tenant_id: str) -> dict:
    """Read aggregate metrics for narrative generation (read-only)."""
    conn = get_db()
    with conn.cursor() as cur:
        # Total accounts
        cur.execute("SELECT COUNT(*) FROM accounts WHERE tenant_id = %s::uuid", (tenant_id,))
        total_accounts = cur.fetchone()[0]

        # Total balance
        cur.execute("SELECT COALESCE(SUM(balance), 0) FROM accounts WHERE tenant_id = %s::uuid AND status = 'active'", (tenant_id,))
        total_balance = float(cur.fetchone()[0] or 0)

        # Active loans
        cur.execute("SELECT COUNT(*), COALESCE(SUM(principal_amount), 0) FROM loans WHERE tenant_id = %s::uuid AND status IN ('active', 'disbursed')", (tenant_id,))
        loan_row = cur.fetchone()
        active_loans = loan_row[0]
        total_loans = float(loan_row[1] or 0)

        # Transaction volume (last 30 days)
        cur.execute("""
            SELECT COUNT(*), COALESCE(SUM(amount), 0)
            FROM transactions
            WHERE tenant_id = %s::uuid
              AND created_at >= NOW() - INTERVAL '30 days'
        """, (tenant_id,))
        txn_row = cur.fetchone()
        txn_count_30d = txn_row[0]
        txn_volume_30d = float(txn_row[1] or 0)

        # NPA / default rate
        cur.execute("""
            SELECT COUNT(*) FROM loans
            WHERE tenant_id = %s::uuid AND status IN ('defaulted', 'non_performing')
        """, (tenant_id,))
        npa_count = cur.fetchone()[0]
        default_rate = (npa_count / max(active_loans, 1)) * 100

    return {
        "total_accounts": total_accounts,
        "total_balance": total_balance,
        "active_loans": active_loans,
        "total_loan_exposure": total_loans,
        "transaction_count_30d": txn_count_30d,
        "transaction_volume_30d": txn_volume_30d,
        "npa_count": npa_count,
        "default_rate_percent": round(default_rate, 2),
    }


# --- Audit Logging ---
def _audit_log(
    endpoint: str,
    request_payload: Optional[dict] = None,
    response_payload: Optional[dict] = None,
    model: Optional[str] = None,
    latency_ms: Optional[int] = None,
    status_code: int = 200,
    tenant_id: Optional[str] = None,
    user_id: Optional[str] = None,
    idempotency_key: Optional[str] = None,
    guardrail_triggered: bool = False,
    guardrail_reason: Optional[str] = None,
    conversation_id: Optional[str] = None,
):
    """Persist an AI interaction audit record."""
    try:
        conn = get_db()
        with conn.cursor() as cur:
            cur.execute("""
                INSERT INTO ai_audit_log
                (tenant_id, user_id, endpoint, request_payload, response_payload,
                 model, latency_ms, status_code, idempotency_key,
                 guardrail_triggered, guardrail_reason, conversation_id)
                VALUES (%s::uuid, %s, %s, %s::jsonb, %s::jsonb, %s, %s, %s, %s, %s, %s, %s::uuid)
            """, (
                tenant_id,  # W37c: handlers 400 on missing tenant, so this is always set
                user_id,
                endpoint,
                json.dumps(request_payload or {}),
                json.dumps(response_payload or {}),
                model,
                latency_ms,
                status_code,
                idempotency_key,
                guardrail_triggered,
                guardrail_reason,
                conversation_id,
            ))
        conn.commit()
    except Exception as e:
        logger.error("Audit log write failed: %s", e)


# --- Idempotency Helper ---
def _check_idempotency(key: str, table: str) -> Optional[dict]:
    """Check if an idempotency key has been used. Returns existing record or None."""
    if not key:
        return None
    conn = get_db()
    with conn.cursor(cursor_factory=psycopg2.extras.RealDictCursor) as cur:
        cur.execute(f"""
            SELECT * FROM {table}
            WHERE idempotency_key = %s
            LIMIT 1
        """, (key,))
        row = cur.fetchone()
    return dict(row) if row else None


# --- JWT Validation (canonical stdlib-only) ---
import os as _jwt_os
import base64 as _jwt_b64
import hashlib as _jwt_hash
import hmac as _jwt_hmac
import json as _jwt_json
import time as _jwt_time
import urllib.request as _jwt_urlreq

_JWT_JWKS_URL = _jwt_os.environ.get("KEYCLOAK_JWKS_URL", "")
_JWT_SECRET = _jwt_os.environ.get("JWT_SECRET", "")
_JWT_ISSUER = _jwt_os.environ.get("JWT_ISSUER", "")
_JWT_AUDIENCE = _jwt_os.environ.get("JWT_AUDIENCE", "")
try:
    _JWT_JWKS_TTL = int(_jwt_os.environ.get("JWKS_CACHE_TTL_SECONDS", "300"))
except ValueError:
    _JWT_JWKS_TTL = 300
_jwks_cache = {"fetched_at": 0.0, "keys": {}}


def _jwt_b64url_decode(segment):
    segment += "=" * (-len(segment) % 4)
    return _jwt_b64.urlsafe_b64decode(segment.encode())


def _jwt_fetch_jwks():
    now = _jwt_time.time()
    if _jwks_cache["keys"] and now - _jwks_cache["fetched_at"] < _JWT_JWKS_TTL:
        return _jwks_cache["keys"], None
    try:
        with _jwt_urlreq.urlopen(_JWT_JWKS_URL, timeout=5) as resp:
            data = _jwt_json.loads(resp.read())
        keys = {k.get("kid"): k for k in data.get("keys", []) if k.get("kid")}
    except Exception:
        if _jwks_cache["keys"]:
            return _jwks_cache["keys"], None
        return None, "jwks_unavailable"
    _jwks_cache["keys"] = keys
    _jwks_cache["fetched_at"] = now
    return keys, None


def _jwt_verify_rs256(signing_input, signature, jwk):
    try:
        n = int.from_bytes(_jwt_b64url_decode(jwk["n"]), "big")
        e = int.from_bytes(_jwt_b64url_decode(jwk["e"]), "big")
    except Exception:
        return False
    k = (n.bit_length() + 7) // 8
    if len(signature) != k:
        return False
    em = pow(int.from_bytes(signature, "big"), e, n).to_bytes(k, "big")
    digest_info = bytes.fromhex("3031300d060960864801650304020105000420") + _jwt_hash.sha256(signing_input).digest()
    if k < len(digest_info) + 11:
        return False
    expected = b"\x00\x01" + b"\xff" * (k - len(digest_info) - 3) + b"\x00" + digest_info
    return _jwt_hmac.compare_digest(em, expected)


def _jwt_check_claims(payload):
    exp = payload.get("exp")
    if exp is None:
        return "Token missing exp claim"
    try:
        if _jwt_time.time() >= float(exp):
            return "Token expired"
    except (TypeError, ValueError):
        return "Invalid token expiry"
    if _JWT_ISSUER and payload.get("iss") != _JWT_ISSUER:
        return "Invalid token issuer"
    if _JWT_AUDIENCE:
        aud = payload.get("aud")
        if isinstance(aud, str):
            aud = [aud]
        if not isinstance(aud, list) or _JWT_AUDIENCE not in aud:
            return "Invalid token audience"
    return None


def validate_jwt(headers):
    auth = headers.get("Authorization", headers.get("authorization", ""))
    if not auth.startswith("Bearer "):
        return None, "Missing Bearer token"
    token = auth[7:]
    parts = token.split(".")
    if len(parts) != 3:
        return None, "Invalid token format"
    try:
        header = _jwt_json.loads(_jwt_b64url_decode(parts[0]))
        payload = _jwt_json.loads(_jwt_b64url_decode(parts[1]))
        signature = _jwt_b64url_decode(parts[2])
    except Exception:
        return None, "Invalid token encoding"
    alg = header.get("alg")
    signing_input = (parts[0] + "." + parts[1]).encode()
    if alg == "RS256":
        if not _JWT_JWKS_URL:
            return None, "auth_not_configured"
        keys, ferr = _jwt_fetch_jwks()
        if ferr:
            return None, ferr
        jwk = keys.get(header.get("kid"))
        if jwk is None:
            _jwks_cache["fetched_at"] = 0.0
            keys, ferr = _jwt_fetch_jwks()
            if ferr:
                return None, ferr
            jwk = keys.get(header.get("kid"))
            if jwk is None:
                return None, "Unknown token key id"
        if not _jwt_verify_rs256(signing_input, signature, jwk):
            return None, "Invalid token signature"
    elif alg == "HS256":
        if not _JWT_SECRET or _JWT_SECRET.startswith("${"):
            return None, "auth_not_configured"
        expected = _jwt_hmac.new(_JWT_SECRET.encode(), signing_input, _jwt_hash.sha256).digest()
        if not _jwt_hmac.compare_digest(expected, signature):
            return None, "Invalid token signature"
    else:
        return None, "Unsupported token algorithm"
    err = _jwt_check_claims(payload)
    if err:
        return None, err
    return payload, None


# --- JWT Middleware ---
import inspect as _jwt_inspect
from starlette.middleware.base import BaseHTTPMiddleware as _JWTBaseHTTPMiddleware
from starlette.responses import JSONResponse as _JWTJSONResponse

_JWT_EXEMPT_PATHS = frozenset({"/health", "/healthz", "/ready", "/readyz", "/livez"})  # W37c: /metrics removed — see JWTAuthMiddleware.dispatch


def _jwt_set_scope_header(scope, name, value):
    encoded = name.lower().encode("latin-1")
    headers = [(k, v) for k, v in scope.get("headers", []) if k != encoded]
    if value is not None:
        headers.append((encoded, str(value).encode("latin-1")))
    scope["headers"] = headers


class JWTAuthMiddleware(_JWTBaseHTTPMiddleware):
    async def dispatch(self, request, call_next):
        if request.method == "OPTIONS" or request.url.path in _JWT_EXEMPT_PATHS:
            return await call_next(request)
        # W37c (V10): /metrics is no longer anonymous. A dedicated METRICS_TOKEN
        # scraper credential is accepted; anything else falls through to full
        # JWT verification below.
        if request.url.path == "/metrics":
            _mtok = os.environ.get("METRICS_TOKEN", "")
            if _mtok and request.headers.get("authorization", "") == f"Bearer {_mtok}":
                return await call_next(request)
        try:
            if _jwt_inspect.iscoroutinefunction(validate_jwt):
                claims, err = await validate_jwt(request.headers)
            else:
                claims, err = validate_jwt(request.headers)
        except Exception as exc:
            return _JWTJSONResponse(status_code=503, content={"error": "auth_unavailable", "detail": str(exc)})
        if not claims:
            status = 503 if err == "jwks_unavailable" else 401
            return _JWTJSONResponse(status_code=status, content={"error": "unauthorized", "detail": err})
        request.state.jwt_claims = claims
        tenant = claims.get("tenant_id") or claims.get("tenant")
        _jwt_set_scope_header(request.scope, "x-tenant-id", tenant)
        _jwt_set_scope_header(request.scope, "x-tenant", tenant)
        subject = claims.get("sub") or claims.get("keycloak_id")
        if subject:
            _jwt_set_scope_header(request.scope, "x-keycloak-id", subject)
        return await call_next(request)


# --- FastAPI App ---
@asynccontextmanager
async def lifespan(app: FastAPI):
    init_schema()
    logger.info(f"[{SERVICE_NAME}] ready on :%d", PORT)
    logger.info(f"[{SERVICE_NAME}] ollama=%s model=%s", OLLAMA_BASE_URL, OLLAMA_MODEL)
    yield
    if _db_pool:
        _db_pool.closeall()


app = FastAPI(title=SERVICE_NAME, version="1.0.0", lifespan=lifespan)
app.add_middleware(GZipMiddleware, minimum_size=1024)
app.add_middleware(JWTAuthMiddleware)
app.add_middleware(
    CORSMiddleware,
    allow_origins=[o.strip() for o in os.environ.get("CORS_ALLOWED_ORIGINS", "").split(",") if o.strip()] or ["http://localhost:3000"],
    allow_methods=["*"],
    allow_headers=["*"],
)


# --- Request/Response Models ---
class ChatRequest(BaseModel):
    message: str = Field(..., min_length=1, max_length=4096)
    conversation_id: Optional[str] = None


class ChatResponse(BaseModel):
    conversation_id: str
    reply: str
    model: str
    grounded: bool
    data_sources: List[str]


class DocumentAnalysisRequest(BaseModel):
    document_type: str = Field(..., pattern="^(loan_application|kyc_document|insurance_claim|general)$")
    document_text: str = Field(..., min_length=10, max_length=50000)
    perspectives: Optional[List[str]] = Field(default=None)


class DocumentAnalysisResponse(BaseModel):
    analysis_id: str
    document_type: str
    perspectives: List[dict]
    structured_output: dict
    model: str


class NarrativeRequest(BaseModel):
    report_type: str = Field(..., pattern="^(regulatory|board|risk|compliance|quarterly)$")
    period_start: Optional[str] = None
    period_end: Optional[str] = None
    additional_context: Optional[str] = Field(default=None, max_length=2000)


class NarrativeResponse(BaseModel):
    report_id: str
    report_type: str
    draft_narrative: str
    citations: List[dict]
    data_points: List[dict]
    model: str


# --- Health Probes ---
@app.get("/healthz")
def health():
    return {"status": "healthy", "service": SERVICE_NAME, "version": "1.0.0"}


@app.get("/readyz")
def readyz():
    try:
        conn = get_db()
        with conn.cursor() as cur:
            cur.execute("SELECT 1")
        ollama_ok = _check_ollama()
        return {"status": "ready", "ollama": "connected" if ollama_ok else "unavailable"}
    except Exception as e:
        raise HTTPException(status_code=503, detail=f"not ready: {e}")


@app.get("/livez")
def livez():
    return {"status": "alive"}


@app.get("/metrics")
def metrics():
    try:
        conn = get_db()
        with conn.cursor() as cur:
            cur.execute("SELECT COUNT(*) FROM ai_audit_log")
            audit_count = cur.fetchone()[0]
            cur.execute("SELECT COUNT(*) FROM ai_guardrail_blocks")
            block_count = cur.fetchone()[0]
        return {
            "service": SERVICE_NAME,
            "total_ai_interactions": audit_count,
            "total_guardrail_blocks": block_count,
        }
    except Exception:
        return {"service": SERVICE_NAME, "total_ai_interactions": 0, "total_guardrail_blocks": 0}


# --- Endpoint: Copilot Chat ---
@app.post("/v1/copilot/chat", response_model=ChatResponse)
def copilot_chat(
    body: ChatRequest,
    request: Request,
    x_tenant_id: Optional[str] = Header(None),
    x_idempotency_key: Optional[str] = Header(None, alias="Idempotency-Key"),
):
    """Banking support copilot: grounds answers in real platform data via read-only PG queries.
    Conversation history persisted in PG. Tenant-scoped via x-tenant-id.
    Guardrails: input filtering, output filtering, rate limits."""
    start_time = time.time()
    tenant_id = x_tenant_id
    if not tenant_id:
        raise HTTPException(status_code=400, detail="x-tenant-id header required")  # W37c: no default tenant
    claims = getattr(request.state, "jwt_claims", {}) or {}
    user_id = claims.get("sub") or claims.get("keycloak_id") or "anonymous"

    # ── Guardrail: per-tenant rate limit ─────────────────────────────────────
    if not _check_tenant_rate_limit(tenant_id):
        _log_guardrail_block(tenant_id, user_id, "/v1/copilot/chat", "rate_limit",
                             "tenant rate limit exceeded", body.message[:200])
        raise HTTPException(status_code=429, detail="rate_limit_exceeded: tenant quota exhausted")

    # ── Guardrail: input filtering (prompt-injection detection) ──────────────
    injection_reason = _detect_injection(body.message)
    if injection_reason:
        _log_guardrail_block(tenant_id, user_id, "/v1/copilot/chat", "input_filter",
                             injection_reason, body.message[:500])
        _audit_log(
            endpoint="/v1/copilot/chat",
            request_payload=body.model_dump(),
            status_code=400,
            tenant_id=tenant_id,
            user_id=user_id,
            idempotency_key=x_idempotency_key,
            guardrail_triggered=True,
            guardrail_reason=injection_reason,
        )
        raise HTTPException(status_code=400, detail=f"guardrail_blocked: {injection_reason}")

    # Check idempotency
    if x_idempotency_key:
        existing = _check_idempotency(x_idempotency_key, "ai_copilot_messages")
        if existing:
            _audit_log(
                endpoint="/v1/copilot/chat",
                request_payload=body.model_dump(),
                response_payload={"idempotency_hit": True, "message_id": str(existing.get("id"))},
                status_code=200,
                tenant_id=tenant_id,
                user_id=user_id,
                idempotency_key=x_idempotency_key,
            )
            return ChatResponse(
                conversation_id=str(existing.get("conversation_id")),
                reply=existing.get("content", ""),
                model=OLLAMA_MODEL,
                grounded=True,
                data_sources=["cache"],
            )

    conn = get_db()

    # Resolve or create conversation
    conversation_id = body.conversation_id
    if conversation_id:
        with conn.cursor() as cur:
            cur.execute(
                "SELECT id FROM ai_copilot_conversations WHERE id = %s::uuid AND tenant_id = %s::uuid",
                (conversation_id, tenant_id)
            )
            if not cur.fetchone():
                conversation_id = None
    if not conversation_id:
        conversation_id = str(uuid.uuid4())
        with conn.cursor() as cur:
            cur.execute(
                "INSERT INTO ai_copilot_conversations (id, tenant_id, user_id, title) VALUES (%s::uuid, %s::uuid, %s, %s)",
                (conversation_id, tenant_id, user_id, body.message[:80])
            )

    # Persist user message
    with conn.cursor() as cur:
        cur.execute(
            "INSERT INTO ai_copilot_messages (conversation_id, role, content) VALUES (%s::uuid, %s, %s) RETURNING id",
            (conversation_id, "user", body.message)
        )
        user_message_id = cur.fetchone()[0]

    # Fetch conversation history (last 10 turns for context window)
    with conn.cursor(cursor_factory=psycopg2.extras.RealDictCursor) as cur:
        cur.execute(
            "SELECT role, content FROM ai_copilot_messages WHERE conversation_id = %s::uuid ORDER BY created_at DESC LIMIT 20",
            (conversation_id,)
        )
        history_rows = list(reversed(cur.fetchall()))

    # Fetch real platform data for grounding
    data_sources = []
    context_parts = []
    try:
        accounts = _get_tenant_accounts(tenant_id, limit=5)
        if accounts:
            data_sources.append("accounts")
            context_parts.append("Active Accounts:\n" + "\n".join(
                f"- {a['account_number']} ({a['account_type']}): {a['currency']} {a['balance']} — {a['customer_name']}"
                for a in accounts
            ))
    except Exception as e:
        logger.warning("Could not fetch accounts for context: %s", e)

    try:
        products = _get_tenant_products(tenant_id, limit=5)
        if products:
            data_sources.append("products")
            context_parts.append("Active Products:\n" + "\n".join(
                f"- {p['product_code']} ({p['product_name']}): {p['product_type']} @ {p['interest_rate']}%"
                for p in products
            ))
    except Exception as e:
        logger.warning("Could not fetch products for context: %s", e)

    # Build system prompt with grounding instructions
    system_prompt = (
        "You are a knowledgeable banking support assistant for 54Bank. "
        "Answer questions accurately based on the real platform data provided below. "
        "If you cannot answer from the data, say so clearly. "
        "Never invent account numbers, balances, or customer details. "
        "Cite the specific data points you used.\n\n"
    )
    if context_parts:
        system_prompt += "\n\n".join(context_parts)

    # Build messages for Ollama
    messages = [{"role": "system", "content": system_prompt}]
    for row in history_rows:
        messages.append({"role": row["role"], "content": row["content"]})

    # Call Ollama (fails closed 503 if unreachable)
    try:
        result = _ollama.chat(messages, options={"temperature": 0.3, "num_ctx": 4096})
    except HTTPException:
        raise
    except Exception as e:
        logger.error("Ollama chat failed: %s", e)
        raise HTTPException(status_code=503, detail="ollama_unavailable")

    assistant_reply = result.get("message", {}).get("content", "").strip()
    if not assistant_reply:
        raise HTTPException(status_code=503, detail="ollama_empty_response")

    # ── Guardrail: output filtering (no system-prompt echo) ──────────────────
    if _contains_system_prompt_echo(assistant_reply):
        _log_guardrail_block(tenant_id, user_id, "/v1/copilot/chat", "output_filter",
                             "system_prompt_echo detected", assistant_reply[:500])
        assistant_reply = "[Response filtered: system prompt echo detected]"

    # ── Guardrail: output filtering (no credential-like strings) ─────────────
    cred_leak = _detect_credential_leak(assistant_reply)
    if cred_leak:
        _log_guardrail_block(tenant_id, user_id, "/v1/copilot/chat", "output_filter",
                             f"credential_leak: {cred_leak}", assistant_reply[:500])
        assistant_reply = "[Response filtered: potential credential leak detected]"

    # ── Guardrail: tool-call allowlist ───────────────────────────────────────
    result = _sanitize_tool_calls(result)

    # Persist assistant message
    with conn.cursor() as cur:
        cur.execute(
            "INSERT INTO ai_copilot_messages (conversation_id, role, content, model) VALUES (%s::uuid, %s, %s, %s)",
            (conversation_id, "assistant", assistant_reply, OLLAMA_MODEL)
        )

    # Update conversation timestamp
    with conn.cursor() as cur:
        cur.execute(
            "UPDATE ai_copilot_conversations SET updated_at = NOW() WHERE id = %s::uuid",
            (conversation_id,)
        )

    conn.commit()

    latency_ms = int((time.time() - start_time) * 1000)
    _audit_log(
        endpoint="/v1/copilot/chat",
        request_payload=body.model_dump(),
        response_payload={"conversation_id": conversation_id, "reply_preview": assistant_reply[:200]},
        model=OLLAMA_MODEL,
        latency_ms=latency_ms,
        status_code=200,
        tenant_id=tenant_id,
        user_id=user_id,
        idempotency_key=x_idempotency_key,
        conversation_id=conversation_id,
    )

    return ChatResponse(
        conversation_id=conversation_id,
        reply=assistant_reply,
        model=OLLAMA_MODEL,
        grounded=len(data_sources) > 0,
        data_sources=data_sources,
    )


# --- Endpoint: Analyze Document ---
@app.post("/v1/ai/analyze-document", response_model=DocumentAnalysisResponse)
def analyze_document(
    body: DocumentAnalysisRequest,
    request: Request,
    x_tenant_id: Optional[str] = Header(None),
    x_idempotency_key: Optional[str] = Header(None, alias="Idempotency-Key"),
):
    """Analyze banking documents from multiple expert perspectives.
    Structured JSON output persisted in PG."""
    start_time = time.time()
    tenant_id = x_tenant_id
    if not tenant_id:
        raise HTTPException(status_code=400, detail="x-tenant-id header required")  # W37c: no default tenant
    claims = getattr(request.state, "jwt_claims", {}) or {}
    user_id = claims.get("sub") or claims.get("keycloak_id") or "anonymous"

    # ── Guardrail: per-tenant rate limit ─────────────────────────────────────
    if not _check_tenant_rate_limit(tenant_id):
        _log_guardrail_block(tenant_id, user_id, "/v1/ai/analyze-document", "rate_limit",
                             "tenant rate limit exceeded", body.document_text[:200])
        raise HTTPException(status_code=429, detail="rate_limit_exceeded: tenant quota exhausted")

    # ── Guardrail: input filtering ───────────────────────────────────────────
    injection_reason = _detect_injection(body.document_text)
    if injection_reason:
        _log_guardrail_block(tenant_id, user_id, "/v1/ai/analyze-document", "input_filter",
                             injection_reason, body.document_text[:500])
        _audit_log(
            endpoint="/v1/ai/analyze-document",
            request_payload=body.model_dump(),
            status_code=400,
            tenant_id=tenant_id,
            user_id=user_id,
            idempotency_key=x_idempotency_key,
            guardrail_triggered=True,
            guardrail_reason=injection_reason,
        )
        raise HTTPException(status_code=400, detail=f"guardrail_blocked: {injection_reason}")

    # Check idempotency
    if x_idempotency_key:
        existing = _check_idempotency(x_idempotency_key, "ai_document_analyses")
        if existing:
            _audit_log(
                endpoint="/v1/ai/analyze-document",
                request_payload=body.model_dump(),
                response_payload={"idempotency_hit": True, "analysis_id": str(existing.get("id"))},
                status_code=200,
                tenant_id=tenant_id,
                user_id=user_id,
                idempotency_key=x_idempotency_key,
            )
            return DocumentAnalysisResponse(
                analysis_id=str(existing.get("id")),
                document_type=existing.get("document_type"),
                perspectives=existing.get("perspectives", []),
                structured_output=existing.get("structured_output", {}),
                model=OLLAMA_MODEL,
            )

    # Default perspectives
    perspectives = body.perspectives or ["credit_analyst", "compliance_officer", "legal"]

    # Build prompts for each perspective
    perspective_prompts = {
        "credit_analyst": (
            "You are a senior credit analyst at 54Bank. Analyze the following banking document "
            "and provide a structured assessment covering: credit risk, repayment capacity, "
            "collateral adequacy, and recommendation. Return ONLY valid JSON."
        ),
        "compliance_officer": (
            "You are a compliance officer at 54Bank. Analyze the following banking document "
            "for regulatory compliance (CBN, NDIC, AML/CFT). Identify gaps, red flags, and required actions. "
            "Return ONLY valid JSON."
        ),
        "legal": (
            "You are a legal counsel at 54Bank. Analyze the following banking document for legal risks, "
            "contractual enforceability, and documentation completeness. Return ONLY valid JSON."
        ),
    }

    analysis_results = []
    for perspective in perspectives:
        prompt = perspective_prompts.get(perspective, perspective_prompts["credit_analyst"])
        full_prompt = f"{prompt}\n\nDocument:\n{body.document_text[:8000]}"

        try:
            result = _ollama.generate(
                prompt=full_prompt,
                system="You are a banking expert. Respond ONLY with valid JSON. No markdown, no explanations outside JSON.",
                format="json",
                options={"temperature": 0.2, "num_ctx": 8192},
            )
            raw_response = result.get("response", "{}")
            try:
                parsed = json.loads(raw_response)
            except json.JSONDecodeError:
                parsed = {"raw_response": raw_response, "parse_error": True}
            analysis_results.append({
                "perspective": perspective,
                "assessment": parsed,
                "model": OLLAMA_MODEL,
            })
        except HTTPException:
            raise
        except Exception as e:
            logger.error("Document analysis failed for perspective %s: %s", perspective, e)
            analysis_results.append({
                "perspective": perspective,
                "assessment": {"error": str(e)},
                "model": OLLAMA_MODEL,
            })

    # Structured synthesis
    structured_output = {
        "document_type": body.document_type,
        "perspectives_analyzed": perspectives,
        "overall_risk_level": "unknown",
        "recommendation": "requires_manual_review",
    }

    # Persist
    analysis_id = str(uuid.uuid4())
    conn = get_db()
    with conn.cursor() as cur:
        cur.execute(
            """
            INSERT INTO ai_document_analyses
            (id, tenant_id, document_type, document_text, perspectives, structured_output, idempotency_key)
            VALUES (%s::uuid, %s::uuid, %s, %s, %s::jsonb, %s::jsonb, %s)
            """,
            (
                analysis_id,
                tenant_id,
                body.document_type,
                body.document_text[:5000],
                json.dumps(analysis_results),
                json.dumps(structured_output),
                x_idempotency_key,
            )
        )
        # Outbox event
        cur.execute(
            "INSERT INTO outbox (event_type, aggregate_id, payload) VALUES (%s, %s, %s::jsonb)",
            ("ai.document_analyzed", analysis_id, json.dumps({"tenant_id": tenant_id, "document_type": body.document_type}))
        )
    conn.commit()

    latency_ms = int((time.time() - start_time) * 1000)
    _audit_log(
        endpoint="/v1/ai/analyze-document",
        request_payload=body.model_dump(),
        response_payload={"analysis_id": analysis_id, "perspectives": perspectives},
        model=OLLAMA_MODEL,
        latency_ms=latency_ms,
        status_code=200,
        tenant_id=tenant_id,
        user_id=user_id,
        idempotency_key=x_idempotency_key,
    )

    return DocumentAnalysisResponse(
        analysis_id=analysis_id,
        document_type=body.document_type,
        perspectives=analysis_results,
        structured_output=structured_output,
        model=OLLAMA_MODEL,
    )


# --- Endpoint: Narrative Generation ---
@app.post("/v1/ai/narrative", response_model=NarrativeResponse)
def generate_narrative(
    body: NarrativeRequest,
    request: Request,
    x_tenant_id: Optional[str] = Header(None),
    x_idempotency_key: Optional[str] = Header(None, alias="Idempotency-Key"),
):
    """Generate draft narrative for regulatory/board reports from real numeric data pulled from PG.
    Output must cite the data points used; never invent figures."""
    start_time = time.time()
    tenant_id = x_tenant_id
    if not tenant_id:
        raise HTTPException(status_code=400, detail="x-tenant-id header required")  # W37c: no default tenant
    claims = getattr(request.state, "jwt_claims", {}) or {}
    user_id = claims.get("sub") or claims.get("keycloak_id") or "anonymous"

    # ── Guardrail: per-tenant rate limit ─────────────────────────────────────
    if not _check_tenant_rate_limit(tenant_id):
        _log_guardrail_block(tenant_id, user_id, "/v1/ai/narrative", "rate_limit",
                             "tenant rate limit exceeded", body.report_type)
        raise HTTPException(status_code=429, detail="rate_limit_exceeded: tenant quota exhausted")

    # Check idempotency
    if x_idempotency_key:
        existing = _check_idempotency(x_idempotency_key, "ai_narrative_reports")
        if existing:
            _audit_log(
                endpoint="/v1/ai/narrative",
                request_payload=body.model_dump(),
                response_payload={"idempotency_hit": True, "report_id": str(existing.get("id"))},
                status_code=200,
                tenant_id=tenant_id,
                user_id=user_id,
                idempotency_key=x_idempotency_key,
            )
            return NarrativeResponse(
                report_id=str(existing.get("id")),
                report_type=existing.get("report_type"),
                draft_narrative=existing.get("draft_narrative", ""),
                citations=existing.get("citations", []),
                data_points=existing.get("data_points", []),
                model=OLLAMA_MODEL,
            )

    # Pull real numeric data from PG
    try:
        metrics = _get_tenant_metrics(tenant_id)
    except Exception as e:
        logger.error("Failed to fetch tenant metrics: %s", e)
        metrics = {}

    data_points = []
    for key, value in metrics.items():
        data_points.append({"metric": key, "value": value, "source": "platform_database"})

    # Build data citation block
    citation_block = "Data Points (from 54Bank platform database):\n"
    for dp in data_points:
        citation_block += f"- {dp['metric']}: {dp['value']}\n"

    # Build narrative prompt
    report_prompts = {
        "regulatory": (
            "You are a regulatory reporting specialist at 54Bank. "
            "Draft a narrative section for a regulatory submission to the CBN. "
            "Use ONLY the data points provided below. Cite each figure with its metric name. "
            "Never invent numbers. Structure: Executive Summary, Key Metrics, Risk Assessment, Compliance Status."
        ),
        "board": (
            "You are the Chief Risk Officer at 54Bank. "
            "Draft a board report narrative using ONLY the data points below. "
            "Cite each figure. Structure: Performance Overview, Portfolio Quality, Risk Metrics, Forward Outlook."
        ),
        "risk": (
            "You are a risk analyst at 54Bank. "
            "Draft a risk report narrative using ONLY the provided data. "
            "Cite each figure. Focus on credit risk, liquidity, and operational risk indicators."
        ),
        "compliance": (
            "You are a compliance manager at 54Bank. "
            "Draft a compliance narrative using ONLY the provided data. "
            "Cite each figure. Cover regulatory ratios, reporting status, and remedial actions."
        ),
        "quarterly": (
            "You are a financial reporting manager at 54Bank. "
            "Draft a quarterly performance narrative using ONLY the provided data. "
            "Cite each figure. Structure: Balance Sheet, Income, Portfolio, Operational Metrics."
        ),
    }

    prompt = report_prompts.get(body.report_type, report_prompts["regulatory"])
    full_prompt = f"{prompt}\n\n{citation_block}"
    if body.additional_context:
        full_prompt += f"\n\nAdditional Context:\n{body.additional_context}"

    # Call Ollama
    try:
        result = _ollama.generate(
            prompt=full_prompt,
            system="You are a precise banking report writer. Use only the data provided. Cite every figure. Never hallucinate numbers.",
            options={"temperature": 0.3, "num_ctx": 8192},
        )
    except HTTPException:
        raise
    except Exception as e:
        logger.error("Narrative generation failed: %s", e)
        raise HTTPException(status_code=503, detail="ollama_unavailable")

    draft_narrative = result.get("response", "").strip()
    if not draft_narrative:
        raise HTTPException(status_code=503, detail="ollama_empty_response")

    # ── Guardrail: output filtering (no system-prompt echo) ──────────────────
    if _contains_system_prompt_echo(draft_narrative):
        _log_guardrail_block(tenant_id, user_id, "/v1/ai/narrative", "output_filter",
                             "system_prompt_echo detected", draft_narrative[:500])
        draft_narrative = "[Response filtered: system prompt echo detected]"

    # ── Guardrail: output filtering (no credential-like strings) ─────────────
    cred_leak = _detect_credential_leak(draft_narrative)
    if cred_leak:
        _log_guardrail_block(tenant_id, user_id, "/v1/ai/narrative", "output_filter",
                             f"credential_leak: {cred_leak}", draft_narrative[:500])
        draft_narrative = "[Response filtered: potential credential leak detected]"

    # Build citations from data points
    citations = [
        {"metric": dp["metric"], "value": dp["value"], "source": dp["source"]}
        for dp in data_points
    ]

    # Persist
    report_id = str(uuid.uuid4())
    conn = get_db()
    with conn.cursor() as cur:
        cur.execute(
            """
            INSERT INTO ai_narrative_reports
            (id, tenant_id, report_type, data_points, draft_narrative, citations, idempotency_key)
            VALUES (%s::uuid, %s::uuid, %s, %s::jsonb, %s, %s::jsonb, %s)
            """,
            (
                report_id,
                tenant_id,
                body.report_type,
                json.dumps(data_points),
                draft_narrative,
                json.dumps(citations),
                x_idempotency_key,
            )
        )
        cur.execute(
            "INSERT INTO outbox (event_type, aggregate_id, payload) VALUES (%s, %s, %s::jsonb)",
            ("ai.narrative_generated", report_id, json.dumps({"tenant_id": tenant_id, "report_type": body.report_type}))
        )
    conn.commit()

    latency_ms = int((time.time() - start_time) * 1000)
    _audit_log(
        endpoint="/v1/ai/narrative",
        request_payload=body.model_dump(),
        response_payload={"report_id": report_id, "report_type": body.report_type},
        model=OLLAMA_MODEL,
        latency_ms=latency_ms,
        status_code=200,
        tenant_id=tenant_id,
        user_id=user_id,
        idempotency_key=x_idempotency_key,
    )

    return NarrativeResponse(
        report_id=report_id,
        report_type=body.report_type,
        draft_narrative=draft_narrative,
        citations=citations,
        data_points=data_points,
        model=OLLAMA_MODEL,
    )


# --- List conversations (helper) ---
@app.get("/v1/copilot/conversations")
def list_conversations(
    x_tenant_id: Optional[str] = Header(None),
    limit: int = 50,
):
    """List copilot conversations for the tenant."""
    tenant_id = x_tenant_id
    if not tenant_id:
        raise HTTPException(status_code=400, detail="x-tenant-id header required")  # W37c: no default tenant
    conn = get_db()
    with conn.cursor(cursor_factory=psycopg2.extras.RealDictCursor) as cur:
        cur.execute(
            """
            SELECT id, user_id, title, status, created_at, updated_at
            FROM ai_copilot_conversations
            WHERE tenant_id = %s::uuid
            ORDER BY updated_at DESC
            LIMIT %s
            """,
            (tenant_id, limit)
        )
        rows = cur.fetchall()
    return {"conversations": [dict(r) for r in rows], "count": len(rows)}


# --- Get conversation messages ---
@app.get("/v1/copilot/conversations/{conversation_id}/messages")
def get_conversation_messages(
    conversation_id: str,
    x_tenant_id: Optional[str] = Header(None),
):
    """Get messages for a conversation."""
    tenant_id = x_tenant_id
    if not tenant_id:
        raise HTTPException(status_code=400, detail="x-tenant-id header required")  # W37c: no default tenant
    conn = get_db()
    with conn.cursor(cursor_factory=psycopg2.extras.RealDictCursor) as cur:
        cur.execute(
            """
            SELECT m.id, m.role, m.content, m.model, m.created_at
            FROM ai_copilot_messages m
            JOIN ai_copilot_conversations c ON m.conversation_id = c.id
            WHERE m.conversation_id = %s::uuid AND c.tenant_id = %s::uuid
            ORDER BY m.created_at ASC
            """,
            (conversation_id, tenant_id)
        )
        rows = cur.fetchall()
    return {"messages": [dict(r) for r in rows], "count": len(rows)}


# --- Server ---
if __name__ == "__main__":
    import uvicorn
    uvicorn.run(app, host="0.0.0.0", port=PORT)
