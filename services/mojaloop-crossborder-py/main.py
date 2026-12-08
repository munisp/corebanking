"""
mojaloop-crossborder-py - Production-ready cross-border transfer service with PostgreSQL persistence.
Middleware: Keycloak JWT, Kafka events, OpenSearch indexing, Permify authorization.
"""

import os
import json
import uuid
import logging
import hashlib
import base64
from datetime import datetime, timezone, timedelta
from contextlib import asynccontextmanager
from decimal import Decimal, ROUND_HALF_UP
from typing import Optional, Dict, Any

import psycopg2
import psycopg2.extras
import threading
import psycopg2.pool
from fastapi import Depends, FastAPI, HTTPException, Header, Request
from permify_guard import require_permify  # W12-B5P1DD
from fastapi.middleware.cors import CORSMiddleware
from fastapi.middleware.gzip import GZipMiddleware
from pydantic import BaseModel, Field

logging.basicConfig(level=logging.INFO, format="%(asctime)s [%(name)s] %(message)s")
logger = logging.getLogger("mojaloop-crossborder-py")

# Configuration
def _require_env(name):
    """Fail-fast required environment variable (finding R3-NEW-3).

    No credential-bearing or otherwise insecure defaults: refuse to start when
    the variable is unset or left as an unexpanded '${...}' placeholder."""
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
PORT = int(os.getenv("PORT", "8428"))
ILP_SECRET = os.getenv("ILP_SECRET", "")

# --- Constants ---
QUOTE_STATES = frozenset({"pending", "accepted", "rejected", "expired"})
TRANSFER_STATES = frozenset({"prepared", "fulfilled", "rejected", "aborted"})
DEFAULT_FEE_PERCENT = Decimal("0.50")
DEFAULT_FX_SPREAD_BPS = Decimal("25")
QUOTE_EXPIRY_MINUTES = 5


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
    """Borrowed pooled connection.

    Returned to the pool on close() or when the last reference is dropped
    (CPython refcounting), so existing `conn = get_db()` call sites remain
    safe without an explicit release_db() call."""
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
    """Borrow a connection from the pool (thread-safe)."""
    raw = _get_db_pool().getconn()
    raw.autocommit = False
    return _PooledConn(raw)

def release_db(conn):
    """Return a borrowed connection to the pool."""
    if conn:
        conn.close()


def _db_error_response(exc: Exception):
    """Fail-closed: any DB error surfaces as 503."""
    logger.error("Database error (fail-closed 503): %s", exc)
    raise HTTPException(status_code=503, detail="database unavailable")


def init_schema():
    conn = get_db()
    try:
        with conn.cursor() as cur:
            # Quotes table: real cross-border quote flow
            cur.execute("""CREATE TABLE IF NOT EXISTS quotes (
                id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
                quote_id VARCHAR(64) UNIQUE NOT NULL,
                tenant_id VARCHAR(64) NOT NULL,
                payee_party_id VARCHAR(128) NOT NULL,
                payer_party_id VARCHAR(128) NOT NULL,
                amount DECIMAL(18,4) NOT NULL,
                currency VARCHAR(3) NOT NULL,
                fx_rate DECIMAL(18,8),
                fx_spread_bps DECIMAL(8,4) NOT NULL DEFAULT 25,
                fee_amount DECIMAL(18,4) NOT NULL DEFAULT 0,
                fee_currency VARCHAR(3) NOT NULL,
                total_amount DECIMAL(18,4) NOT NULL,
                expiry_at TIMESTAMPTZ NOT NULL,
                state VARCHAR(32) NOT NULL DEFAULT 'pending'
                    CHECK (state IN ('pending','accepted','rejected','expired')),
                idempotency_key VARCHAR(128),
                condition VARCHAR(256),
                note TEXT,
                created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
                updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
                UNIQUE(tenant_id, idempotency_key)
            )""")

            # Transfers table: real transfer lifecycle
            cur.execute("""CREATE TABLE IF NOT EXISTS transfers (
                id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
                transfer_id VARCHAR(64) UNIQUE NOT NULL,
                tenant_id VARCHAR(64) NOT NULL,
                quote_id VARCHAR(64),
                payee_party_id VARCHAR(128) NOT NULL,
                payer_party_id VARCHAR(128) NOT NULL,
                amount DECIMAL(18,4) NOT NULL,
                currency VARCHAR(3) NOT NULL,
                fee_amount DECIMAL(18,4) NOT NULL DEFAULT 0,
                total_amount DECIMAL(18,4) NOT NULL,
                state VARCHAR(32) NOT NULL DEFAULT 'prepared'
                    CHECK (state IN ('prepared','fulfilled','rejected','aborted')),
                idempotency_key VARCHAR(128),
                condition VARCHAR(256),
                fulfillment VARCHAR(256),
                error_reason TEXT,
                created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
                updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
                UNIQUE(tenant_id, idempotency_key)
            )""")

            # Outbox for events
            cur.execute("""CREATE TABLE IF NOT EXISTS outbox (
                id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
                event_type VARCHAR(64) NOT NULL,
                aggregate_id VARCHAR(128) NOT NULL,
                payload JSONB NOT NULL,
                published BOOLEAN DEFAULT FALSE,
                created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
            )""")

            cur.execute("CREATE INDEX IF NOT EXISTS idx_quotes_tenant ON quotes(tenant_id, created_at DESC)")
            cur.execute("CREATE INDEX IF NOT EXISTS idx_quotes_state ON quotes(state)")
            cur.execute("CREATE INDEX IF NOT EXISTS idx_quotes_idempotency ON quotes(tenant_id, idempotency_key)")
            cur.execute("CREATE INDEX IF NOT EXISTS idx_transfers_tenant ON transfers(tenant_id, created_at DESC)")
            cur.execute("CREATE INDEX IF NOT EXISTS idx_transfers_state ON transfers(state)")
            cur.execute("CREATE INDEX IF NOT EXISTS idx_transfers_quote ON transfers(quote_id)")
            cur.execute("CREATE INDEX IF NOT EXISTS idx_transfers_idempotency ON transfers(tenant_id, idempotency_key)")
            cur.execute("CREATE INDEX IF NOT EXISTS idx_outbox_unpublished ON outbox(published, created_at) WHERE NOT published")
        conn.commit()
        logger.info("Schema initialized (quotes + transfers)")
    except Exception as exc:
        conn.rollback()
        logger.error("Schema init failed: %s", exc)
        raise
    finally:
        release_db(conn)


@asynccontextmanager
async def lifespan(app: FastAPI):
    init_schema()
    logger.info(f"[mojaloop-crossborder-py] ready on :%d", PORT)
    logger.info(f"[mojaloop-crossborder-py] middleware: keycloak=%s kafka=%s redis=%s opensearch=%s permify=%s",
                KEYCLOAK_URL, KAFKA_BROKERS, REDIS_URL, OPENSEARCH_URL, PERMIFY_URL)
    yield
    if _db_pool:
        _db_pool.closeall()


app = FastAPI(title="mojaloop-crossborder-py", version="1.0.0", lifespan=lifespan)

app.add_middleware(GZipMiddleware, minimum_size=1024)

# --- Canonical JWT validation (ported from services/shared/auth/jwt_validation.py; stdlib-only) ---
# RS256 via Keycloak JWKS (fetched with a 5s timeout + TTL cache) when KEYCLOAK_JWKS_URL
# is set; HS256 via JWT_SECRET otherwise; iss/aud checked when JWT_ISSUER / JWT_AUDIENCE
# are configured. Fail-closed: missing/malformed/expired/unknown-kid tokens are rejected;
# a JWKS outage with a cold cache yields "jwks_unavailable" (surfaced as HTTP 503).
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
    """Pure-stdlib RS256 (PKCS#1 v1.5 + SHA-256) verification against a JWK."""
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
    """Validate a Bearer JWT from a headers mapping.

    Returns (claims, None) on success or (None, reason) on failure. Fails closed:
    any token that cannot be cryptographically verified is rejected, and when
    neither KEYCLOAK_JWKS_URL nor JWT_SECRET is configured the result is
    (None, "auth_not_configured").
    """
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

# --- JWT enforcement middleware ---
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


app.add_middleware(JWTAuthMiddleware)

app.add_middleware(
    CORSMiddleware,
    allow_origins=[o.strip() for o in os.environ.get("CORS_ALLOWED_ORIGINS", "").split(",") if o.strip()] or ["http://localhost:3000"],
    allow_methods=["*"],
    allow_headers=["*"],
)


# --- Helpers ---
def _tenant_or_default(x_tenant_id: Optional[str], jwt_claims: Optional[dict] = None) -> str:
    return x_tenant_id or (jwt_claims or {}).get("tenant_id") or (jwt_claims or {}).get("tenant") or "default"


def _compute_fee(amount: Decimal, fee_percent: Optional[Decimal] = None) -> Decimal:
    pct = fee_percent if fee_percent is not None else DEFAULT_FEE_PERCENT
    return (amount * (pct / Decimal("100"))).quantize(Decimal("0.0001"), rounding=ROUND_HALF_UP)


def _compute_fx_spread(amount: Decimal, spread_bps: Optional[Decimal] = None) -> Decimal:
    bps = spread_bps if spread_bps is not None else DEFAULT_FX_SPREAD_BPS
    return (amount * (bps / Decimal("10000"))).quantize(Decimal("0.0001"), rounding=ROUND_HALF_UP)


def _generate_quote_id() -> str:
    return f"Q{datetime.utcnow().strftime('%Y%m%d%H%M%S%f')[:-3]}"


def _generate_transfer_id() -> str:
    return f"T{datetime.utcnow().strftime('%Y%m%d%H%M%S%f')[:-3]}"


def _condition_from_secret(secret: bytes) -> str:
    """Generate an ILP condition (SHA-256 of a preimage)."""
    return base64.urlsafe_b64encode(hashlib.sha256(secret).digest()).decode().rstrip("=")


# --- Pydantic models ---
class QuoteRequest(BaseModel):
    payee_party_id: str = Field(min_length=1, max_length=128)
    payer_party_id: str = Field(min_length=1, max_length=128)
    amount: Decimal = Field(gt=Decimal("0"))
    currency: str = Field(min_length=3, max_length=3)
    fee_percent: Optional[Decimal] = Field(default=None, ge=Decimal("0"), le=Decimal("100"))
    fx_spread_bps: Optional[Decimal] = Field(default=None, ge=Decimal("0"), le=Decimal("1000"))
    note: Optional[str] = Field(default=None, max_length=512)
    idempotency_key: Optional[str] = Field(default=None, min_length=8, max_length=128)


class QuoteAcceptRequest(BaseModel):
    pass


class QuoteRejectRequest(BaseModel):
    reason: Optional[str] = Field(default=None, max_length=256)


class TransferRequest(BaseModel):
    quote_id: Optional[str] = Field(default=None, max_length=64)
    payee_party_id: str = Field(min_length=1, max_length=128)
    payer_party_id: str = Field(min_length=1, max_length=128)
    amount: Decimal = Field(gt=Decimal("0"))
    currency: str = Field(min_length=3, max_length=3)
    condition: Optional[str] = Field(default=None, max_length=256)
    idempotency_key: Optional[str] = Field(default=None, min_length=8, max_length=128)


class TransferFulfilRequest(BaseModel):
    fulfillment: str = Field(min_length=1, max_length=256)


class TransferRejectRequest(BaseModel):
    reason: Optional[str] = Field(default=None, max_length=256)


# --- Health / Probe endpoints ---
@app.get("/healthz")
def health():
    return {"status": "healthy", "service": "mojaloop-crossborder-py", "version": "1.0.0", "scaffold": False, "deprecated": False}


@app.get("/readyz")
def readyz():
    try:
        conn = get_db()
        with conn.cursor() as cur:
            cur.execute("SELECT 1")
        return {"status": "ready"}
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
            cur.execute("SELECT COUNT(*) FROM quotes")
            qcount = cur.fetchone()[0]
            cur.execute("SELECT COUNT(*) FROM transfers")
            tcount = cur.fetchone()[0]
        return {"service": "mojaloop-crossborder-py", "quotes": qcount, "transfers": tcount}
    except Exception:
        return {"service": "mojaloop-crossborder-py", "quotes": 0, "transfers": 0}


# --- Quote routes ---
@app.post("/api/v1/quotes", status_code=201, dependencies=[Depends(require_permify("transfer", "create"))])
def create_quote(body: QuoteRequest, x_tenant_id: Optional[str] = Header(None), request: Request = None):
    tenant_id = _tenant_or_default(x_tenant_id, getattr(request.state, "jwt_claims", None) if request else None)
    quote_id = _generate_quote_id()
    fee = _compute_fee(body.amount, body.fee_percent)
    fx_spread = _compute_fx_spread(body.amount, body.fx_spread_bps)
    total = (body.amount + fee + fx_spread).quantize(Decimal("0.0001"), rounding=ROUND_HALF_UP)
    expiry = datetime.utcnow() + timedelta(minutes=QUOTE_EXPIRY_MINUTES)
    condition = _condition_from_secret(os.urandom(32))

    conn = get_db()
    try:
        with conn.cursor() as cur:
            # Idempotency check
            if body.idempotency_key:
                cur.execute(
                    "SELECT quote_id, state, amount, currency, total_amount, fee_amount, expiry_at, created_at FROM quotes WHERE tenant_id = %s AND idempotency_key = %s",
                    (tenant_id, body.idempotency_key)
                )
                row = cur.fetchone()
                if row:
                    return {
                        "quote_id": row[0], "state": row[1], "amount": float(row[2]),
                        "currency": row[3], "total_amount": float(row[4]),
                        "fee_amount": float(row[5]), "expiry_at": row[6].isoformat(),
                        "created_at": row[7].isoformat(), "idempotent_replay": True
                    }

            cur.execute(
                """INSERT INTO quotes (
                    quote_id, tenant_id, payee_party_id, payer_party_id,
                    amount, currency, fee_amount, fee_currency, total_amount,
                    expiry_at, state, idempotency_key, condition, note, fx_spread_bps
                ) VALUES (%s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s)""",
                (
                    quote_id, tenant_id, body.payee_party_id, body.payer_party_id,
                    body.amount, body.currency.upper(), fee, body.currency.upper(), total,
                    expiry, "pending", body.idempotency_key, condition, body.note,
                    body.fx_spread_bps or DEFAULT_FX_SPREAD_BPS
                )
            )
            cur.execute(
                "INSERT INTO outbox (event_type, aggregate_id, payload) VALUES (%s, %s, %s::jsonb)",
                ("quote.created", quote_id, json.dumps({
                    "quote_id": quote_id, "tenant_id": tenant_id,
                    "amount": float(body.amount), "currency": body.currency.upper(),
                    "fee": float(fee), "total": float(total)
                }))
            )
        conn.commit()
        return {
            "quote_id": quote_id, "state": "pending",
            "amount": float(body.amount), "currency": body.currency.upper(),
            "fee_amount": float(fee), "fee_currency": body.currency.upper(),
            "fx_spread_bps": float(body.fx_spread_bps or DEFAULT_FX_SPREAD_BPS),
            "total_amount": float(total), "expiry_at": expiry.isoformat(),
            "condition": condition, "created_at": datetime.utcnow().isoformat()
        }
    except HTTPException:
        conn.rollback()
        raise
    except Exception as exc:
        conn.rollback()
        _db_error_response(exc)
    finally:
        release_db(conn)


@app.get("/api/v1/quotes")
def list_quotes(x_tenant_id: Optional[str] = Header(None), request: Request = None, state: Optional[str] = None):
    tenant_id = _tenant_or_default(x_tenant_id, getattr(request.state, "jwt_claims", None) if request else None)
    conn = get_db()
    try:
        with conn.cursor(cursor_factory=psycopg2.extras.RealDictCursor) as cur:
            if state:
                cur.execute(
                    "SELECT * FROM quotes WHERE tenant_id = %s AND state = %s ORDER BY created_at DESC LIMIT 100",
                    (tenant_id, state)
                )
            else:
                cur.execute(
                    "SELECT * FROM quotes WHERE tenant_id = %s ORDER BY created_at DESC LIMIT 100",
                    (tenant_id,)
                )
            rows = cur.fetchall()
        return {
            "data": [
                {
                    "quote_id": r["quote_id"], "state": r["state"],
                    "amount": float(r["amount"]), "currency": r["currency"],
                    "fee_amount": float(r["fee_amount"]), "total_amount": float(r["total_amount"]),
                    "expiry_at": r["expiry_at"].isoformat() if r["expiry_at"] else None,
                    "created_at": r["created_at"].isoformat()
                }
                for r in rows
            ],
            "count": len(rows)
        }
    except HTTPException:
        raise
    except Exception as exc:
        _db_error_response(exc)
    finally:
        release_db(conn)


@app.get("/api/v1/quotes/{quote_id}")
def get_quote(quote_id: str, x_tenant_id: Optional[str] = Header(None), request: Request = None):
    tenant_id = _tenant_or_default(x_tenant_id, getattr(request.state, "jwt_claims", None) if request else None)
    conn = get_db()
    try:
        with conn.cursor(cursor_factory=psycopg2.extras.RealDictCursor) as cur:
            cur.execute("SELECT * FROM quotes WHERE quote_id = %s AND tenant_id = %s", (quote_id, tenant_id))
            row = cur.fetchone()
        if not row:
            raise HTTPException(status_code=404, detail="quote not found")
        # Auto-expire if past expiry
        if row["state"] == "pending" and row["expiry_at"] and row["expiry_at"] < datetime.utcnow():
            with conn.cursor() as cur:
                cur.execute("UPDATE quotes SET state = 'expired', updated_at = NOW() WHERE quote_id = %s", (quote_id,))
                cur.execute(
                    "INSERT INTO outbox (event_type, aggregate_id, payload) VALUES (%s, %s, %s::jsonb)",
                    ("quote.expired", quote_id, json.dumps({"quote_id": quote_id, "reason": "expiry"}))
                )
            conn.commit()
            row["state"] = "expired"
        return {
            "quote_id": row["quote_id"], "state": row["state"],
            "payee_party_id": row["payee_party_id"], "payer_party_id": row["payer_party_id"],
            "amount": float(row["amount"]), "currency": row["currency"],
            "fee_amount": float(row["fee_amount"]), "fee_currency": row["fee_currency"],
            "fx_rate": float(row["fx_rate"]) if row["fx_rate"] else None,
            "fx_spread_bps": float(row["fx_spread_bps"]),
            "total_amount": float(row["total_amount"]),
            "expiry_at": row["expiry_at"].isoformat() if row["expiry_at"] else None,
            "condition": row["condition"], "note": row["note"],
            "created_at": row["created_at"].isoformat(), "updated_at": row["updated_at"].isoformat()
        }
    except HTTPException:
        conn.rollback()
        raise
    except Exception as exc:
        conn.rollback()
        _db_error_response(exc)
    finally:
        release_db(conn)


@app.put("/api/v1/quotes/{quote_id}/accept", dependencies=[Depends(require_permify("transfer", "update"))])
def accept_quote(quote_id: str, x_tenant_id: Optional[str] = Header(None), request: Request = None):
    tenant_id = _tenant_or_default(x_tenant_id, getattr(request.state, "jwt_claims", None) if request else None)
    conn = get_db()
    try:
        with conn.cursor(cursor_factory=psycopg2.extras.RealDictCursor) as cur:
            cur.execute("SELECT state, expiry_at FROM quotes WHERE quote_id = %s AND tenant_id = %s", (quote_id, tenant_id))
            row = cur.fetchone()
        if not row:
            raise HTTPException(status_code=404, detail="quote not found")
        if row["state"] != "pending":
            raise HTTPException(status_code=409, detail=f"quote is {row['state']}, cannot accept")
        if row["expiry_at"] and row["expiry_at"] < datetime.utcnow():
            with conn.cursor() as cur:
                cur.execute("UPDATE quotes SET state = 'expired', updated_at = NOW() WHERE quote_id = %s", (quote_id,))
                cur.execute(
                    "INSERT INTO outbox (event_type, aggregate_id, payload) VALUES (%s, %s, %s::jsonb)",
                    ("quote.expired", quote_id, json.dumps({"quote_id": quote_id, "reason": "expiry_on_accept"}))
                )
            conn.commit()
            raise HTTPException(status_code=409, detail="quote expired")

        with conn.cursor() as cur:
            cur.execute("UPDATE quotes SET state = 'accepted', updated_at = NOW() WHERE quote_id = %s", (quote_id,))
            cur.execute(
                "INSERT INTO outbox (event_type, aggregate_id, payload) VALUES (%s, %s, %s::jsonb)",
                ("quote.accepted", quote_id, json.dumps({"quote_id": quote_id, "tenant_id": tenant_id}))
            )
        conn.commit()
        return {"quote_id": quote_id, "state": "accepted"}
    except HTTPException:
        conn.rollback()
        raise
    except Exception as exc:
        conn.rollback()
        _db_error_response(exc)
    finally:
        release_db(conn)


@app.put("/api/v1/quotes/{quote_id}/reject", dependencies=[Depends(require_permify("transfer", "update"))])
def reject_quote(quote_id: str, body: QuoteRejectRequest = None, x_tenant_id: Optional[str] = Header(None), request: Request = None):
    tenant_id = _tenant_or_default(x_tenant_id, getattr(request.state, "jwt_claims", None) if request else None)
    conn = get_db()
    try:
        with conn.cursor(cursor_factory=psycopg2.extras.RealDictCursor) as cur:
            cur.execute("SELECT state FROM quotes WHERE quote_id = %s AND tenant_id = %s", (quote_id, tenant_id))
            row = cur.fetchone()
        if not row:
            raise HTTPException(status_code=404, detail="quote not found")
        if row["state"] not in ("pending", "accepted"):
            raise HTTPException(status_code=409, detail=f"quote is {row['state']}, cannot reject")
        with conn.cursor() as cur:
            cur.execute("UPDATE quotes SET state = 'rejected', updated_at = NOW() WHERE quote_id = %s", (quote_id,))
            cur.execute(
                "INSERT INTO outbox (event_type, aggregate_id, payload) VALUES (%s, %s, %s::jsonb)",
                ("quote.rejected", quote_id, json.dumps({"quote_id": quote_id, "reason": (body.reason if body else None)}))
            )
        conn.commit()
        return {"quote_id": quote_id, "state": "rejected", "reason": (body.reason if body else None)}
    except HTTPException:
        conn.rollback()
        raise
    except Exception as exc:
        conn.rollback()
        _db_error_response(exc)
    finally:
        release_db(conn)


# --- Transfer routes ---
@app.post("/api/v1/transfers", status_code=201, dependencies=[Depends(require_permify("transfer", "create"))])
def create_transfer(body: TransferRequest, x_tenant_id: Optional[str] = Header(None), request: Request = None):
    tenant_id = _tenant_or_default(x_tenant_id, getattr(request.state, "jwt_claims", None) if request else None)
    transfer_id = _generate_transfer_id()
    fee = _compute_fee(body.amount)
    total = (body.amount + fee).quantize(Decimal("0.0001"), rounding=ROUND_HALF_UP)
    condition = body.condition or _condition_from_secret(os.urandom(32))

    conn = get_db()
    try:
        with conn.cursor() as cur:
            # Idempotency check
            if body.idempotency_key:
                cur.execute(
                    "SELECT transfer_id, state, amount, currency, total_amount, created_at FROM transfers WHERE tenant_id = %s AND idempotency_key = %s",
                    (tenant_id, body.idempotency_key)
                )
                row = cur.fetchone()
                if row:
                    return {
                        "transfer_id": row[0], "state": row[1], "amount": float(row[2]),
                        "currency": row[3], "total_amount": float(row[4]),
                        "created_at": row[5].isoformat(), "idempotent_replay": True
                    }

            # If quote_id provided, validate it exists and is accepted
            if body.quote_id:
                cur.execute("SELECT state, expiry_at FROM quotes WHERE quote_id = %s AND tenant_id = %s", (body.quote_id, tenant_id))
                qrow = cur.fetchone()
                if not qrow:
                    raise HTTPException(status_code=404, detail="quote not found")
                if qrow[0] != "accepted":
                    raise HTTPException(status_code=409, detail=f"quote is {qrow[0]}, cannot create transfer")
                if qrow[1] and qrow[1] < datetime.utcnow():
                    raise HTTPException(status_code=409, detail="quote expired")

            cur.execute(
                """INSERT INTO transfers (
                    transfer_id, tenant_id, quote_id, payee_party_id, payer_party_id,
                    amount, currency, fee_amount, total_amount,
                    state, idempotency_key, condition
                ) VALUES (%s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s)""",
                (
                    transfer_id, tenant_id, body.quote_id, body.payee_party_id, body.payer_party_id,
                    body.amount, body.currency.upper(), fee, total,
                    "prepared", body.idempotency_key, condition
                )
            )
            cur.execute(
                "INSERT INTO outbox (event_type, aggregate_id, payload) VALUES (%s, %s, %s::jsonb)",
                ("transfer.prepared", transfer_id, json.dumps({
                    "transfer_id": transfer_id, "tenant_id": tenant_id,
                    "amount": float(body.amount), "currency": body.currency.upper(),
                    "fee": float(fee), "total": float(total), "condition": condition
                }))
            )
        conn.commit()
        return {
            "transfer_id": transfer_id, "state": "prepared",
            "amount": float(body.amount), "currency": body.currency.upper(),
            "fee_amount": float(fee), "total_amount": float(total),
            "condition": condition, "created_at": datetime.utcnow().isoformat()
        }
    except HTTPException:
        conn.rollback()
        raise
    except Exception as exc:
        conn.rollback()
        _db_error_response(exc)
    finally:
        release_db(conn)


@app.get("/api/v1/transfers")
def list_transfers(x_tenant_id: Optional[str] = Header(None), request: Request = None, state: Optional[str] = None):
    tenant_id = _tenant_or_default(x_tenant_id, getattr(request.state, "jwt_claims", None) if request else None)
    conn = get_db()
    try:
        with conn.cursor(cursor_factory=psycopg2.extras.RealDictCursor) as cur:
            if state:
                cur.execute(
                    "SELECT * FROM transfers WHERE tenant_id = %s AND state = %s ORDER BY created_at DESC LIMIT 100",
                    (tenant_id, state)
                )
            else:
                cur.execute(
                    "SELECT * FROM transfers WHERE tenant_id = %s ORDER BY created_at DESC LIMIT 100",
                    (tenant_id,)
                )
            rows = cur.fetchall()
        return {
            "data": [
                {
                    "transfer_id": r["transfer_id"], "state": r["state"],
                    "amount": float(r["amount"]), "currency": r["currency"],
                    "fee_amount": float(r["fee_amount"]), "total_amount": float(r["total_amount"]),
                    "created_at": r["created_at"].isoformat()
                }
                for r in rows
            ],
            "count": len(rows)
        }
    except HTTPException:
        raise
    except Exception as exc:
        _db_error_response(exc)
    finally:
        release_db(conn)


@app.get("/api/v1/transfers/{transfer_id}")
def get_transfer(transfer_id: str, x_tenant_id: Optional[str] = Header(None), request: Request = None):
    tenant_id = _tenant_or_default(x_tenant_id, getattr(request.state, "jwt_claims", None) if request else None)
    conn = get_db()
    try:
        with conn.cursor(cursor_factory=psycopg2.extras.RealDictCursor) as cur:
            cur.execute("SELECT * FROM transfers WHERE transfer_id = %s AND tenant_id = %s", (transfer_id, tenant_id))
            row = cur.fetchone()
        if not row:
            raise HTTPException(status_code=404, detail="transfer not found")
        return {
            "transfer_id": row["transfer_id"], "state": row["state"],
            "quote_id": row["quote_id"],
            "payee_party_id": row["payee_party_id"], "payer_party_id": row["payer_party_id"],
            "amount": float(row["amount"]), "currency": row["currency"],
            "fee_amount": float(row["fee_amount"]), "total_amount": float(row["total_amount"]),
            "condition": row["condition"], "fulfillment": row["fulfillment"],
            "error_reason": row["error_reason"],
            "created_at": row["created_at"].isoformat(), "updated_at": row["updated_at"].isoformat()
        }
    except HTTPException:
        raise
    except Exception as exc:
        _db_error_response(exc)
    finally:
        release_db(conn)


@app.put("/api/v1/transfers/{transfer_id}/fulfil", dependencies=[Depends(require_permify("transfer", "update"))])
def fulfil_transfer(transfer_id: str, body: TransferFulfilRequest, x_tenant_id: Optional[str] = Header(None), request: Request = None):
    tenant_id = _tenant_or_default(x_tenant_id, getattr(request.state, "jwt_claims", None) if request else None)
    conn = get_db()
    try:
        with conn.cursor(cursor_factory=psycopg2.extras.RealDictCursor) as cur:
            cur.execute("SELECT state, condition FROM transfers WHERE transfer_id = %s AND tenant_id = %s", (transfer_id, tenant_id))
            row = cur.fetchone()
        if not row:
            raise HTTPException(status_code=404, detail="transfer not found")
        if row["state"] != "prepared":
            raise HTTPException(status_code=409, detail=f"transfer is {row['state']}, cannot fulfil")

        # Verify fulfillment: SHA-256(fulfillment) must match condition
        try:
            fulfilment_bytes = base64.urlsafe_b64decode(body.fulfillment + "=="[: (4 - len(body.fulfillment) % 4) % 4])
        except Exception:
            raise HTTPException(status_code=400, detail="invalid fulfillment encoding")
        computed = base64.urlsafe_b64encode(hashlib.sha256(fulfilment_bytes).digest()).decode().rstrip("=")
        if computed != row["condition"]:
            raise HTTPException(status_code=400, detail="fulfillment does not match condition")

        with conn.cursor() as cur:
            cur.execute(
                "UPDATE transfers SET state = 'fulfilled', fulfillment = %s, updated_at = NOW() WHERE transfer_id = %s",
                (body.fulfillment, transfer_id)
            )
            cur.execute(
                "INSERT INTO outbox (event_type, aggregate_id, payload) VALUES (%s, %s, %s::jsonb)",
                ("transfer.fulfilled", transfer_id, json.dumps({
                    "transfer_id": transfer_id, "tenant_id": tenant_id, "fulfillment": body.fulfillment
                }))
            )
        conn.commit()
        return {"transfer_id": transfer_id, "state": "fulfilled", "fulfillment": body.fulfillment}
    except HTTPException:
        conn.rollback()
        raise
    except Exception as exc:
        conn.rollback()
        _db_error_response(exc)
    finally:
        release_db(conn)


@app.put("/api/v1/transfers/{transfer_id}/reject", dependencies=[Depends(require_permify("transfer", "update"))])
def reject_transfer(transfer_id: str, body: TransferRejectRequest = None, x_tenant_id: Optional[str] = Header(None), request: Request = None):
    tenant_id = _tenant_or_default(x_tenant_id, getattr(request.state, "jwt_claims", None) if request else None)
    conn = get_db()
    try:
        with conn.cursor(cursor_factory=psycopg2.extras.RealDictCursor) as cur:
            cur.execute("SELECT state FROM transfers WHERE transfer_id = %s AND tenant_id = %s", (transfer_id, tenant_id))
            row = cur.fetchone()
        if not row:
            raise HTTPException(status_code=404, detail="transfer not found")
        if row["state"] not in ("prepared",):
            raise HTTPException(status_code=409, detail=f"transfer is {row['state']}, cannot reject")
        with conn.cursor() as cur:
            cur.execute(
                "UPDATE transfers SET state = 'rejected', error_reason = %s, updated_at = NOW() WHERE transfer_id = %s",
                ((body.reason if body else None), transfer_id)
            )
            cur.execute(
                "INSERT INTO outbox (event_type, aggregate_id, payload) VALUES (%s, %s, %s::jsonb)",
                ("transfer.rejected", transfer_id, json.dumps({
                    "transfer_id": transfer_id, "reason": (body.reason if body else None)
                }))
            )
        conn.commit()
        return {"transfer_id": transfer_id, "state": "rejected", "reason": (body.reason if body else None)}
    except HTTPException:
        conn.rollback()
        raise
    except Exception as exc:
        conn.rollback()
        _db_error_response(exc)
    finally:
        release_db(conn)


@app.put("/api/v1/transfers/{transfer_id}/abort", dependencies=[Depends(require_permify("transfer", "delete"))])
def abort_transfer(transfer_id: str, body: TransferRejectRequest = None, x_tenant_id: Optional[str] = Header(None), request: Request = None):
    tenant_id = _tenant_or_default(x_tenant_id, getattr(request.state, "jwt_claims", None) if request else None)
    conn = get_db()
    try:
        with conn.cursor(cursor_factory=psycopg2.extras.RealDictCursor) as cur:
            cur.execute("SELECT state FROM transfers WHERE transfer_id = %s AND tenant_id = %s", (transfer_id, tenant_id))
            row = cur.fetchone()
        if not row:
            raise HTTPException(status_code=404, detail="transfer not found")
        if row["state"] not in ("prepared", "rejected"):
            raise HTTPException(status_code=409, detail=f"transfer is {row['state']}, cannot abort")
        with conn.cursor() as cur:
            cur.execute(
                "UPDATE transfers SET state = 'aborted', error_reason = %s, updated_at = NOW() WHERE transfer_id = %s",
                ((body.reason if body else None), transfer_id)
            )
            cur.execute(
                "INSERT INTO outbox (event_type, aggregate_id, payload) VALUES (%s, %s, %s::jsonb)",
                ("transfer.aborted", transfer_id, json.dumps({
                    "transfer_id": transfer_id, "reason": (body.reason if body else None)
                }))
            )
        conn.commit()
        return {"transfer_id": transfer_id, "state": "aborted", "reason": (body.reason if body else None)}
    except HTTPException:
        conn.rollback()
        raise
    except Exception as exc:
        conn.rollback()
        _db_error_response(exc)
    finally:
        release_db(conn)


if __name__ == "__main__":
    import uvicorn
    uvicorn.run(app, host="0.0.0.0", port=PORT)
