"""
mojaloop-protocol-py - Production-ready ILP packet handling service with PostgreSQL persistence.
Middleware: Keycloak JWT, Kafka events, OpenSearch indexing, Permify authorization.
"""

import os
import json
import uuid
import logging
import hashlib
import hmac
import base64
import secrets
from datetime import datetime, timezone, timedelta
from contextlib import asynccontextmanager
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
logger = logging.getLogger("mojaloop-protocol-py")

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
PORT = int(os.getenv("PORT", "8847"))
ILP_SECRET = os.getenv("ILP_SECRET", "")
HMAC_SECRET = os.getenv("HMAC_SECRET", "")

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
    raw = _get_db_pool().getconn()
    raw.autocommit = False
    return _PooledConn(raw)

def release_db(conn):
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
            # ILP packet log table
            cur.execute("""CREATE TABLE IF NOT EXISTS ilp_packets (
                id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
                packet_id VARCHAR(64) UNIQUE NOT NULL,
                tenant_id VARCHAR(64) NOT NULL,
                packet_type VARCHAR(32) NOT NULL
                    CHECK (packet_type IN ('prepare','fulfill','reject','quote_request','quote_response')),
                condition VARCHAR(256),
                fulfillment VARCHAR(256),
                amount DECIMAL(18,4),
                currency VARCHAR(3),
                expires_at TIMESTAMPTZ,
                payload JSONB NOT NULL DEFAULT '{}',
                hmac_valid BOOLEAN,
                validation_error TEXT,
                source_address VARCHAR(256),
                destination_address VARCHAR(256),
                created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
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

            cur.execute("CREATE INDEX IF NOT EXISTS idx_ilp_packets_tenant ON ilp_packets(tenant_id, created_at DESC)")
            cur.execute("CREATE INDEX IF NOT EXISTS idx_ilp_packets_type ON ilp_packets(packet_type)")
            cur.execute("CREATE INDEX IF NOT EXISTS idx_ilp_packets_condition ON ilp_packets(condition)")
            cur.execute("CREATE INDEX IF NOT EXISTS idx_outbox_unpublished ON outbox(published, created_at) WHERE NOT published")
        conn.commit()
        logger.info("Schema initialized (ilp_packets)")
    except Exception as exc:
        conn.rollback()
        logger.error("Schema init failed: %s", exc)
        raise
    finally:
        release_db(conn)


@asynccontextmanager
async def lifespan(app: FastAPI):
    init_schema()
    logger.info(f"[mojaloop-protocol-py] ready on :%d", PORT)
    logger.info(f"[mojaloop-protocol-py] middleware: keycloak=%s kafka=%s redis=%s opensearch=%s permify=%s",
                KEYCLOAK_URL, KAFKA_BROKERS, REDIS_URL, OPENSEARCH_URL, PERMIFY_URL)
    yield
    if _db_pool:
        _db_pool.closeall()


app = FastAPI(title="mojaloop-protocol-py", version="1.0.0", lifespan=lifespan)

app.add_middleware(GZipMiddleware, minimum_size=1024)

# --- Canonical JWT validation (ported from services/shared/auth/jwt_validation.py; stdlib-only) ---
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


# --- ILP Helpers ---
def _tenant_or_default(x_tenant_id: Optional[str], jwt_claims: Optional[dict] = None) -> str:
    return x_tenant_id or (jwt_claims or {}).get("tenant_id") or (jwt_claims or {}).get("tenant") or "default"


def _generate_packet_id() -> str:
    return f"P{datetime.utcnow().strftime('%Y%m%d%H%M%S%f')[:-3]}"


def _validate_condition(condition_b64: str) -> bytes:
    """Decode and validate an ILP condition (must be 32 bytes after base64url decode)."""
    try:
        decoded = base64.urlsafe_b64decode(condition_b64 + "=="[: (4 - len(condition_b64) % 4) % 4])
    except Exception:
        raise HTTPException(status_code=400, detail="invalid condition encoding")
    if len(decoded) != 32:
        raise HTTPException(status_code=400, detail="condition must be 32 bytes")
    return decoded


def _validate_fulfillment(fulfillment_b64: str) -> bytes:
    """Decode and validate an ILP fulfillment (must be 32 bytes after base64url decode)."""
    try:
        decoded = base64.urlsafe_b64decode(fulfillment_b64 + "=="[: (4 - len(fulfillment_b64) % 4) % 4])
    except Exception:
        raise HTTPException(status_code=400, detail="invalid fulfillment encoding")
    if len(decoded) != 32:
        raise HTTPException(status_code=400, detail="fulfillment must be 32 bytes")
    return decoded


def _condition_from_fulfillment(fulfillment_bytes: bytes) -> str:
    """Compute the ILP condition from a fulfillment using SHA-256."""
    return base64.urlsafe_b64encode(hashlib.sha256(fulfillment_bytes).digest()).decode().rstrip("=")


def _verify_fulfillment(condition_b64: str, fulfillment_b64: str) -> bool:
    """Verify that SHA-256(fulfillment) == condition."""
    try:
        fulfillment_bytes = _validate_fulfillment(fulfillment_b64)
        computed = _condition_from_fulfillment(fulfillment_bytes)
        return hmac.compare_digest(computed, condition_b64)
    except Exception:
        return False


def _hmac_validate(payload: bytes, provided_hmac: str, secret: str) -> bool:
    """Validate HMAC-SHA256 of payload against provided hex digest."""
    if not secret:
        return False
    try:
        expected = hmac.new(secret.encode(), payload, hashlib.sha256).hexdigest()
        return hmac.compare_digest(expected, provided_hmac)
    except Exception:
        return False


# --- Pydantic models ---
class PacketPrepareRequest(BaseModel):
    packet_type: str = Field(default="prepare")
    condition: str = Field(min_length=1, max_length=256)
    amount: Optional[Decimal] = Field(default=None, gt=Decimal("0"))
    currency: Optional[str] = Field(default=None, min_length=3, max_length=3)
    expires_at: Optional[str] = Field(default=None, max_length=64)
    source_address: Optional[str] = Field(default=None, max_length=256)
    destination_address: Optional[str] = Field(default=None, max_length=256)
    payload: Optional[Dict[str, Any]] = Field(default=None)


class PacketFulfilRequest(BaseModel):
    packet_type: str = Field(default="fulfill")
    condition: str = Field(min_length=1, max_length=256)
    fulfillment: str = Field(min_length=1, max_length=256)
    amount: Optional[Decimal] = Field(default=None, gt=Decimal("0"))
    currency: Optional[str] = Field(default=None, min_length=3, max_length=3)
    payload: Optional[Dict[str, Any]] = Field(default=None)


class PacketRejectRequest(BaseModel):
    packet_type: str = Field(default="reject")
    condition: Optional[str] = Field(default=None, max_length=256)
    reason: Optional[str] = Field(default=None, max_length=256)
    payload: Optional[Dict[str, Any]] = Field(default=None)


class QuotePacketRequest(BaseModel):
    packet_type: str = Field(default="quote_request")
    source_address: str = Field(min_length=1, max_length=256)
    destination_address: str = Field(min_length=1, max_length=256)
    amount: Decimal = Field(gt=Decimal("0"))
    currency: str = Field(min_length=3, max_length=3)
    payload: Optional[Dict[str, Any]] = Field(default=None)


# --- Health / Probe endpoints ---
@app.get("/healthz")
def health():
    return {"status": "healthy", "service": "mojaloop-protocol-py", "version": "1.0.0", "scaffold": False, "deprecated": False}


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
            cur.execute("SELECT COUNT(*) FROM ilp_packets")
            count = cur.fetchone()[0]
        return {"service": "mojaloop-protocol-py", "total_packets": count}
    except Exception:
        return {"service": "mojaloop-protocol-py", "total_packets": 0}


# --- ILP packet routes ---
@app.post("/api/v1/packets/prepare", status_code=201, dependencies=[Depends(require_permify("transfer", "create"))])
def prepare_packet(
    body: PacketPrepareRequest,
    x_tenant_id: Optional[str] = Header(None),
    x_hmac_signature: Optional[str] = Header(None),
    request: Request = None,
):
    tenant_id = _tenant_or_default(x_tenant_id, getattr(request.state, "jwt_claims", None) if request else None)
    packet_id = _generate_packet_id()

    # Validate condition
    _validate_condition(body.condition)

    # HMAC header validation (fail-closed: reject if header present but invalid)
    hmac_valid = None
    if x_hmac_signature:
        if not HMAC_SECRET or HMAC_SECRET.startswith("${"):
            raise HTTPException(status_code=400, detail="HMAC validation requested but HMAC_SECRET not configured")
        payload_bytes = json.dumps(body.model_dump(exclude_none=True), sort_keys=True).encode()
        if not _hmac_validate(payload_bytes, x_hmac_signature, HMAC_SECRET):
            raise HTTPException(status_code=401, detail="invalid HMAC signature")
        hmac_valid = True

    conn = get_db()
    try:
        with conn.cursor() as cur:
            cur.execute(
                """INSERT INTO ilp_packets (
                    packet_id, tenant_id, packet_type, condition, amount, currency,
                    expires_at, source_address, destination_address, payload, hmac_valid
                ) VALUES (%s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s)""",
                (
                    packet_id, tenant_id, "prepare", body.condition,
                    body.amount, body.currency.upper() if body.currency else None,
                    body.expires_at, body.source_address, body.destination_address,
                    json.dumps(body.payload or {}), hmac_valid
                )
            )
            cur.execute(
                "INSERT INTO outbox (event_type, aggregate_id, payload) VALUES (%s, %s, %s::jsonb)",
                ("ilp.prepare", packet_id, json.dumps({
                    "packet_id": packet_id, "tenant_id": tenant_id,
                    "condition": body.condition, "amount": float(body.amount) if body.amount else None
                }))
            )
        conn.commit()
        return {
            "packet_id": packet_id, "packet_type": "prepare", "state": "accepted",
            "condition": body.condition, "hmac_valid": hmac_valid,
            "created_at": datetime.utcnow().isoformat()
        }
    except HTTPException:
        conn.rollback()
        raise
    except Exception as exc:
        conn.rollback()
        _db_error_response(exc)
    finally:
        release_db(conn)


@app.post("/api/v1/packets/fulfill", status_code=201, dependencies=[Depends(require_permify("transfer", "update"))])
def fulfill_packet(
    body: PacketFulfilRequest,
    x_tenant_id: Optional[str] = Header(None),
    x_hmac_signature: Optional[str] = Header(None),
    request: Request = None,
):
    tenant_id = _tenant_or_default(x_tenant_id, getattr(request.state, "jwt_claims", None) if request else None)
    packet_id = _generate_packet_id()

    # Validate condition and fulfillment
    _validate_condition(body.condition)
    _validate_fulfillment(body.fulfillment)

    # Real cryptographic verification: SHA-256(fulfillment) must equal condition
    if not _verify_fulfillment(body.condition, body.fulfillment):
        raise HTTPException(status_code=400, detail="fulfillment does not match condition")

    # HMAC header validation
    hmac_valid = None
    if x_hmac_signature:
        if not HMAC_SECRET or HMAC_SECRET.startswith("${"):
            raise HTTPException(status_code=400, detail="HMAC validation requested but HMAC_SECRET not configured")
        payload_bytes = json.dumps(body.model_dump(exclude_none=True), sort_keys=True).encode()
        if not _hmac_validate(payload_bytes, x_hmac_signature, HMAC_SECRET):
            raise HTTPException(status_code=401, detail="invalid HMAC signature")
        hmac_valid = True

    conn = get_db()
    try:
        with conn.cursor() as cur:
            cur.execute(
                """INSERT INTO ilp_packets (
                    packet_id, tenant_id, packet_type, condition, fulfillment,
                    amount, currency, payload, hmac_valid
                ) VALUES (%s, %s, %s, %s, %s, %s, %s, %s, %s)""",
                (
                    packet_id, tenant_id, "fulfill", body.condition, body.fulfillment,
                    body.amount, body.currency.upper() if body.currency else None,
                    json.dumps(body.payload or {}), hmac_valid
                )
            )
            cur.execute(
                "INSERT INTO outbox (event_type, aggregate_id, payload) VALUES (%s, %s, %s::jsonb)",
                ("ilp.fulfill", packet_id, json.dumps({
                    "packet_id": packet_id, "tenant_id": tenant_id,
                    "condition": body.condition, "fulfillment": body.fulfillment
                }))
            )
        conn.commit()
        return {
            "packet_id": packet_id, "packet_type": "fulfill", "state": "verified",
            "condition": body.condition, "fulfillment": body.fulfillment,
            "hmac_valid": hmac_valid, "created_at": datetime.utcnow().isoformat()
        }
    except HTTPException:
        conn.rollback()
        raise
    except Exception as exc:
        conn.rollback()
        _db_error_response(exc)
    finally:
        release_db(conn)


@app.post("/api/v1/packets/reject", status_code=201, dependencies=[Depends(require_permify("transfer", "delete"))])
def reject_packet(
    body: PacketRejectRequest,
    x_tenant_id: Optional[str] = Header(None),
    x_hmac_signature: Optional[str] = Header(None),
    request: Request = None,
):
    tenant_id = _tenant_or_default(x_tenant_id, getattr(request.state, "jwt_claims", None) if request else None)
    packet_id = _generate_packet_id()

    # HMAC header validation
    hmac_valid = None
    if x_hmac_signature:
        if not HMAC_SECRET or HMAC_SECRET.startswith("${"):
            raise HTTPException(status_code=400, detail="HMAC validation requested but HMAC_SECRET not configured")
        payload_bytes = json.dumps(body.model_dump(exclude_none=True), sort_keys=True).encode()
        if not _hmac_validate(payload_bytes, x_hmac_signature, HMAC_SECRET):
            raise HTTPException(status_code=401, detail="invalid HMAC signature")
        hmac_valid = True

    conn = get_db()
    try:
        with conn.cursor() as cur:
            cur.execute(
                """INSERT INTO ilp_packets (
                    packet_id, tenant_id, packet_type, condition,
                    payload, hmac_valid, validation_error
                ) VALUES (%s, %s, %s, %s, %s, %s, %s)""",
                (
                    packet_id, tenant_id, "reject", body.condition,
                    json.dumps(body.payload or {}), hmac_valid, body.reason
                )
            )
            cur.execute(
                "INSERT INTO outbox (event_type, aggregate_id, payload) VALUES (%s, %s, %s::jsonb)",
                ("ilp.reject", packet_id, json.dumps({
                    "packet_id": packet_id, "tenant_id": tenant_id, "reason": body.reason
                }))
            )
        conn.commit()
        return {
            "packet_id": packet_id, "packet_type": "reject", "state": "rejected",
            "reason": body.reason, "hmac_valid": hmac_valid,
            "created_at": datetime.utcnow().isoformat()
        }
    except HTTPException:
        conn.rollback()
        raise
    except Exception as exc:
        conn.rollback()
        _db_error_response(exc)
    finally:
        release_db(conn)


@app.post("/api/v1/packets/quote", status_code=201, dependencies=[Depends(require_permify("transfer", "create"))])
def quote_packet(
    body: QuotePacketRequest,
    x_tenant_id: Optional[str] = Header(None),
    x_hmac_signature: Optional[str] = Header(None),
    request: Request = None,
):
    tenant_id = _tenant_or_default(x_tenant_id, getattr(request.state, "jwt_claims", None) if request else None)
    packet_id = _generate_packet_id()

    # HMAC header validation
    hmac_valid = None
    if x_hmac_signature:
        if not HMAC_SECRET or HMAC_SECRET.startswith("${"):
            raise HTTPException(status_code=400, detail="HMAC validation requested but HMAC_SECRET not configured")
        payload_bytes = json.dumps(body.model_dump(exclude_none=True), sort_keys=True).encode()
        if not _hmac_validate(payload_bytes, x_hmac_signature, HMAC_SECRET):
            raise HTTPException(status_code=401, detail="invalid HMAC signature")
        hmac_valid = True

    conn = get_db()
    try:
        with conn.cursor() as cur:
            cur.execute(
                """INSERT INTO ilp_packets (
                    packet_id, tenant_id, packet_type, amount, currency,
                    source_address, destination_address, payload, hmac_valid
                ) VALUES (%s, %s, %s, %s, %s, %s, %s, %s, %s)""",
                (
                    packet_id, tenant_id, "quote_request", body.amount,
                    body.currency.upper(), body.source_address, body.destination_address,
                    json.dumps(body.payload or {}), hmac_valid
                )
            )
            cur.execute(
                "INSERT INTO outbox (event_type, aggregate_id, payload) VALUES (%s, %s, %s::jsonb)",
                ("ilp.quote_request", packet_id, json.dumps({
                    "packet_id": packet_id, "tenant_id": tenant_id,
                    "amount": float(body.amount), "currency": body.currency.upper()
                }))
            )
        conn.commit()
        return {
            "packet_id": packet_id, "packet_type": "quote_request", "state": "accepted",
            "amount": float(body.amount), "currency": body.currency.upper(),
            "hmac_valid": hmac_valid, "created_at": datetime.utcnow().isoformat()
        }
    except HTTPException:
        conn.rollback()
        raise
    except Exception as exc:
        conn.rollback()
        _db_error_response(exc)
    finally:
        release_db(conn)


@app.get("/api/v1/packets")
def list_packets(
    x_tenant_id: Optional[str] = Header(None),
    request: Request = None,
    packet_type: Optional[str] = None,
    condition: Optional[str] = None,
):
    tenant_id = _tenant_or_default(x_tenant_id, getattr(request.state, "jwt_claims", None) if request else None)
    conn = get_db()
    try:
        with conn.cursor(cursor_factory=psycopg2.extras.RealDictCursor) as cur:
            sql = "SELECT * FROM ilp_packets WHERE tenant_id = %s"
            params = [tenant_id]
            if packet_type:
                sql += " AND packet_type = %s"
                params.append(packet_type)
            if condition:
                sql += " AND condition = %s"
                params.append(condition)
            sql += " ORDER BY created_at DESC LIMIT 100"
            cur.execute(sql, params)
            rows = cur.fetchall()
        return {
            "data": [
                {
                    "packet_id": r["packet_id"], "packet_type": r["packet_type"],
                    "condition": r["condition"], "fulfillment": r["fulfillment"],
                    "amount": float(r["amount"]) if r["amount"] else None,
                    "currency": r["currency"], "hmac_valid": r["hmac_valid"],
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


@app.get("/api/v1/packets/{packet_id}")
def get_packet(packet_id: str, x_tenant_id: Optional[str] = Header(None), request: Request = None):
    tenant_id = _tenant_or_default(x_tenant_id, getattr(request.state, "jwt_claims", None) if request else None)
    conn = get_db()
    try:
        with conn.cursor(cursor_factory=psycopg2.extras.RealDictCursor) as cur:
            cur.execute("SELECT * FROM ilp_packets WHERE packet_id = %s AND tenant_id = %s", (packet_id, tenant_id))
            row = cur.fetchone()
        if not row:
            raise HTTPException(status_code=404, detail="packet not found")
        return {
            "packet_id": row["packet_id"], "packet_type": row["packet_type"],
            "condition": row["condition"], "fulfillment": row["fulfillment"],
            "amount": float(row["amount"]) if row["amount"] else None,
            "currency": row["currency"], "expires_at": row["expires_at"].isoformat() if row["expires_at"] else None,
            "source_address": row["source_address"], "destination_address": row["destination_address"],
            "payload": row["payload"], "hmac_valid": row["hmac_valid"],
            "validation_error": row["validation_error"],
            "created_at": row["created_at"].isoformat()
        }
    except HTTPException:
        raise
    except Exception as exc:
        _db_error_response(exc)
    finally:
        release_db(conn)


@app.post("/api/v1/packets/validate", dependencies=[Depends(require_permify("transfer", "read"))])
def validate_packet(
    body: PacketFulfilRequest,
    x_tenant_id: Optional[str] = Header(None),
    request: Request = None,
):
    """Standalone validation endpoint: verify condition/fulfillment pair without persisting."""
    tenant_id = _tenant_or_default(x_tenant_id, getattr(request.state, "jwt_claims", None) if request else None)
    _validate_condition(body.condition)
    _validate_fulfillment(body.fulfillment)
    valid = _verify_fulfillment(body.condition, body.fulfillment)
    return {
        "tenant_id": tenant_id,
        "condition": body.condition,
        "fulfillment": body.fulfillment,
        "valid": valid,
        "algorithm": "SHA-256"
    }


if __name__ == "__main__":
    import uvicorn
    uvicorn.run(app, host="0.0.0.0", port=PORT)
