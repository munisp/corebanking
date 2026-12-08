import uuid
import logging
from contextlib import asynccontextmanager

from fastapi import FastAPI, Depends

from database import Base, engine
from database.migrate import run_migrations
from api import health_router, transaction_router, investigation_router
from utils import get_config
from utils.coa_client import CoAClient
from middlewares import swagger_keycloak_id_auth, get_request_auth_headers
from dapr.ext.fastapi import DaprApp  # type: ignore
from events import subscribe

# --- OpenTelemetry (SPEC w9 §2.5): make the shared otelkit importable ---
import os as _otel_os
import sys as _otel_sys

_otel_sys.path.insert(
    0,
    _otel_os.path.normpath(
        _otel_os.path.join(
            _otel_os.path.dirname(__file__), "..", "..", "shared", "otel", "python"
        )
    ),
)

logger = logging.getLogger(__name__)

# Setup config
config = get_config()

# Initialize CoA Client
coa_client = CoAClient()


@asynccontextmanager
async def lifespan(app: FastAPI):
    try:
        # Dev bootstrap: create the model-owned tables if absent. The
        # authoritative schema deltas (idempotency constraint, kobo
        # projection, RLS, idempotency + audit tables) are the migrations
        # below — create_all alone never applies them.
        Base.metadata.create_all(bind=engine)
        logger.info("Database tables created/verified")
    except Exception as exc:
        logger.error("Failed to run create_all: %s", exc)

    # W7-C-18: run the Flyway-style migrations (V002 idempotency/numeric,
    # V003 kobo + RLS). They are idempotent (tracked in schema_migrations).
    # In production a failed migration is startup-fatal: serving traffic
    # against a schema missing the idempotency/RLS constraints is worse than
    # not serving at all.
    try:
        run_migrations(config.DATABASE_URI)
    except Exception:
        from utils.config import config_name

        if config_name == "production":
            raise
        logger.exception("Migration run failed (non-production; continuing)")

    yield


app = FastAPI(
    title="Transaction ledger",
    description="54Link transaction ledger.",
    version="0.0.0",
    lifespan=lifespan,
)

# --- OpenTelemetry init (SPEC w9 §2.5): OTLP gRPC traces+metrics, W3C ---
# propagation, FastAPI server spans, TenantMiddleware (tenant.id span attr).
# Honors OTEL_SDK_DISABLED; never raises.
try:
    from otelkit import init_telemetry

    init_telemetry("transaction-ledger", app)
except Exception as _otel_exc:
    logger.warning("otelkit init skipped: %s", _otel_exc)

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
            return _jwks_cache["keys"], None  # stale cache: signatures are still really verified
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
            _jwks_cache["fetched_at"] = 0.0  # one forced refresh for an unknown kid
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

# --- JWT enforcement middleware (finding N-1: fail-closed JWT auth on the live FastAPI path) ---
import inspect as _jwt_inspect
from starlette.middleware.base import BaseHTTPMiddleware as _JWTBaseHTTPMiddleware
from starlette.responses import JSONResponse as _JWTJSONResponse
from sqlalchemy import text

# Probe endpoints are exempt; everything else requires a verifiable Bearer JWT.
_JWT_EXEMPT_PATHS = frozenset({"/health", "/healthz", "/ready", "/readyz", "/livez"})  # W37c: /metrics removed — see JWTAuthMiddleware.dispatch


def _jwt_set_scope_header(scope, name, value):
    """Overwrite (or remove, when value is None) a request header in the ASGI scope so
    downstream handlers see identity derived ONLY from verified token claims."""
    encoded = name.lower().encode("latin-1")
    headers = [(k, v) for k, v in scope.get("headers", []) if k != encoded]
    if value is not None:
        headers.append((encoded, str(value).encode("latin-1")))
    scope["headers"] = headers


class JWTAuthMiddleware(_JWTBaseHTTPMiddleware):
    """Fail-closed JWT authentication for all domain routes.

    Only the probe paths /health, /ready, /metrics (and their k8s variants
    /healthz, /readyz, /livez) plus CORS preflight (OPTIONS) are exempt. On
    success the verified claims are stored on request.state.jwt_claims and the
    tenant identity headers (x-tenant-id / x-tenant) in the ASGI scope are
    overwritten with the verified claim values, so downstream header readers
    receive ONLY the authenticated tenant. Failure: 401 JSON (503 when the JWKS
    endpoint is unreachable with a cold cache). Works with sync or async
    validate_jwt implementations.
    """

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
        if not tenant:
            # Fail-closed (wave-7.5): tenant identity comes ONLY from verified
            # claims; tokens without a tenant claim are rejected before any query.
            return _JWTJSONResponse(status_code=403, content={"error": "forbidden", "detail": "token has no tenant claim"})
        _jwt_set_scope_header(request.scope, "x-tenant-id", tenant)
        _jwt_set_scope_header(request.scope, "x-tenant", tenant)
        subject = claims.get("sub") or claims.get("keycloak_id")
        if subject:
            _jwt_set_scope_header(request.scope, "x-keycloak-id", subject)
        return await call_next(request)


app.add_middleware(JWTAuthMiddleware)


dapr_app = DaprApp(app)

app.middleware("http")(get_request_auth_headers)

app.include_router(health_router, prefix="", tags=["health"])
app.include_router(transaction_router, prefix="/txn", tags=["transactions"])
app.include_router(investigation_router, prefix="/v1/investigations", tags=["investigations"])
# W35: singular alias — tenant-admin paymentsApi.ts calls /v1/investigation
app.include_router(investigation_router, prefix="/v1/investigation", tags=["investigations"])

subscribe(dapr_app)


@app.get("/my-wallet/balance")
async def get_wallet_balance(
    db=Depends(lambda: db_pool),
    tenant_id: str = Header(..., alias="x-tenant-id"),
    keycloak_id: str = Header(..., alias="x-keycloak-id"),
):
    async with db.acquire() as conn:
        balance = await conn.fetchval("""
            SELECT COALESCE(SUM(amount), 0) FROM transactions 
            WHERE tenant_id = $1 AND account_id = $2
        """, tenant_id, keycloak_id)
        return {"balance": float(balance), "currency": "NGN"}

@app.get("/my-wallet/statistics")
async def get_wallet_statistics(
    db=Depends(lambda: db_pool),
    tenant_id: str = Header(..., alias="x-tenant-id"),
    keycloak_id: str = Header(..., alias="x-keycloak-id"),
):
    async with db.acquire() as conn:
        total_in = await conn.fetchval("""
            SELECT COALESCE(SUM(amount), 0) FROM transactions 
            WHERE tenant_id = $1 AND account_id = $2 AND amount > 0
        """, tenant_id, keycloak_id)
        total_out = await conn.fetchval("""
            SELECT COALESCE(SUM(ABS(amount)), 0) FROM transactions 
            WHERE tenant_id = $1 AND account_id = $2 AND amount < 0
        """, tenant_id, keycloak_id)
        count = await conn.fetchval("""
            SELECT COUNT(*) FROM transactions 
            WHERE tenant_id = $1 AND account_id = $2
        """, tenant_id, keycloak_id)
        return {"total_in": float(total_in), "total_out": float(total_out), "transaction_count": count}


# W23 FTA Missing Routes (UPGRADED)

@app.post("/check/cashing")
def post_check_cashing(body: dict, x_tenant_id: str = Header(..., alias="x-tenant-id")):
    try:
        with engine.begin() as conn:
            record_id = str(uuid.uuid4())
            conn.execute(text("""CREATE TABLE IF NOT EXISTS check_cashing (id VARCHAR PRIMARY KEY, tenant_id VARCHAR NOT NULL, check_number VARCHAR, amount DECIMAL(15,2), status VARCHAR DEFAULT 'pending', created_at TIMESTAMPTZ DEFAULT NOW())"""))
            result = conn.execute(text("""INSERT INTO check_cashing (id, tenant_id, check_number, amount, status, created_at) VALUES (:id, :tenant_id, :check_number, :amount, :status, NOW()) RETURNING id"""), {"id": record_id, "tenant_id": x_tenant_id, "check_number": body.get("check_number", ""), "amount": body.get("amount", 0), "status": body.get("status", "pending")})
            row = result.fetchone()
            return {"status": "created", "id": row[0], "tenant_id": x_tenant_id}
    except Exception as e:
        raise HTTPException(status_code=503, detail=str(e))


@app.get("/pending-approvals")
def get_pending_approvals(x_tenant_id: str = Header(..., alias="x-tenant-id")):
    try:
        with engine.begin() as conn:
            conn.execute(text("""CREATE TABLE IF NOT EXISTS pending_approvals (id VARCHAR PRIMARY KEY, tenant_id VARCHAR NOT NULL, approval_type VARCHAR, payload JSONB, status VARCHAR DEFAULT 'pending', created_at TIMESTAMPTZ DEFAULT NOW())"""))
            result = conn.execute(text("""SELECT id, tenant_id, approval_type, payload, status, created_at FROM pending_approvals WHERE tenant_id = :tenant_id ORDER BY created_at DESC LIMIT 50"""), {"tenant_id": x_tenant_id})
            rows = result.fetchall()
            items = [{"id": str(r[0]), "tenant_id": r[1], "approval_type": r[2], "payload": r[3], "status": r[4], "created_at": str(r[5])} for r in rows]
            return {"status": "ok", "items": items, "tenant_id": x_tenant_id}
    except Exception as e:
        raise HTTPException(status_code=503, detail=str(e))
