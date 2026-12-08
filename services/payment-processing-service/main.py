# DEPRECATED: payment-processing-service is superseded by payments-hub-go (platform canonical).
# Do not add new payment flows here. Migrate to payments-hub-go.
import logging as _logging
_logging.warning("DEPRECATED: payment-processing-service — migrate to payments-hub-go")

from fastapi import FastAPI
from fastapi.middleware.gzip import GZipMiddleware

from database import Base, engine
from api import (
    health_router,
    payment_router,
    qr_router,
    system_router,
    charges_router,
    transfers_router,
    internal_funds_router,
)
from utils import get_config
from utils.coa_client import CoAClient
from middlewares import RequiredHeadersMiddleware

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

# Setup config
config = get_config()

# Initialize CoA Client
coa_client = CoAClient()

app = FastAPI(
    title="Payment processing service",
    description="54Link payment processing service.",
    version="0.0.1",
)
app.add_middleware(GZipMiddleware, minimum_size=1024)

# --- OpenTelemetry init (SPEC w9 §2.5): OTLP gRPC traces+metrics, W3C ---
# propagation, FastAPI server spans, TenantMiddleware (tenant.id span attr).
# Honors OTEL_SDK_DISABLED; never raises.
try:
    from otelkit import init_telemetry

    init_telemetry("payment-processing-service", app)
except Exception as _otel_exc:
    _logging.getLogger("otel").warning("otelkit init skipped: %s", _otel_exc)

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
        _jwt_set_scope_header(request.scope, "x-tenant-id", tenant)
        _jwt_set_scope_header(request.scope, "x-tenant", tenant)
        subject = claims.get("sub") or claims.get("keycloak_id")
        if subject:
            _jwt_set_scope_header(request.scope, "x-keycloak-id", subject)
        return await call_next(request)


app.add_middleware(JWTAuthMiddleware)


app.add_middleware(
    RequiredHeadersMiddleware,
    required_headers=[
        "x-tenant-id",
        "x-keycloak-id",
        "x-ledger-id",
        "x-mint-account-id",
    ],
    exclude_prefixes=["/health", "/dapr", "/charges", "/transfers"],
)

# W13-RISK-15/16: register durable outbox tables before create_all.
from models import outbox as _outbox_models  # noqa: F401,E402

Base.metadata.create_all(bind=engine)

# W35: cheques table lives outside SQLAlchemy metadata (raw SQL) — ensure it.
# Non-fatal at boot: endpoints fail closed (503) if the table is missing.
try:
    _w35_gen = get_session()
    _w35_db = next(_w35_gen)
    try:
        _w35_ensure_cheques(_w35_db)
    finally:
        _w35_gen.close()
except Exception as _w35_exc:
    _logging.warning(f"W35 cheques schema ensure failed (endpoints will 503): {_w35_exc}")

# W13-RISK-15/16: start the durable outbox relay (audit events + external
# payment notifications persisted on downstream failure are retried forever).
from services.outbox_relay import start_relay_thread  # noqa: E402

start_relay_thread()

app.include_router(health_router, prefix="", tags=["health"])
app.include_router(charges_router, prefix="/charges", tags=["charges"])
app.include_router(transfers_router, prefix="/transfers", tags=["transfers"])
app.include_router(payment_router, prefix="/payment", tags=["payment"])
app.include_router(qr_router, prefix="/qr", tags=["qr"])
app.include_router(system_router, prefix="/system", tags=["system"])
# MN-07: real TB pending-transfer reserve/release for payment-hub.
app.include_router(internal_funds_router, prefix="/internal", tags=["internal"])


# ==================== W35: cheques + QR aliases (fixed db access) ====================
# The wave-era cheque handlers below previously referenced an undefined
# `db_pool` with asyncpg-style calls AND used Depends/Header/HTTPException/
# datetime without importing them — the module could not even import.
# Rewritten on the service's real SQLAlchemy session (database.get_session),
# tenant-scoped, fail-closed 503. QR aliases map the mobile app's
# /qr-payment and /qr-code paths onto the existing QRService.

import uuid
from datetime import datetime, timezone

from fastapi import Depends, Header, HTTPException
from sqlalchemy import text
from sqlalchemy.exc import SQLAlchemyError
from sqlalchemy.orm import Session

from database import get_session
from schemas import GenerateQRSchema, ValidateQRSchema, Context
from services import QRService, QRSigningKeyUnavailable

_w35_logger = _logging.getLogger("payment-processing-service.w35")


def _w35_ensure_cheques(db: Session):
    db.execute(text("""CREATE TABLE IF NOT EXISTS cheques (
        cheque_id VARCHAR(64) PRIMARY KEY,
        tenant_id VARCHAR(64) NOT NULL,
        user_id VARCHAR(128),
        account_id VARCHAR(128),
        cheque_number VARCHAR(64),
        number_of_leaves INT,
        delivery_method VARCHAR(64),
        delivery_address TEXT,
        branch_name VARCHAR(255),
        status VARCHAR(32) NOT NULL DEFAULT 'requested',
        stop_reason TEXT,
        stop_date TIMESTAMPTZ,
        created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
    )"""))
    db.execute(text("CREATE INDEX IF NOT EXISTS idx_cheques_tenant ON cheques(tenant_id)"))
    db.commit()


@app.post("/cheques/request", status_code=201)
def request_cheque(
    payload: dict,
    db: Session = Depends(get_session),
    tenant_id: str = Header(..., alias="x-tenant-id"),
    keycloak_id: str = Header(..., alias="x-keycloak-id"),
):
    cheque_id = f"CHQ{uuid.uuid4().hex[:16].upper()}"
    try:
        db.execute(
            text("""INSERT INTO cheques (cheque_id, tenant_id, user_id, account_id, cheque_number,
                    number_of_leaves, delivery_method, delivery_address, branch_name, status)
                    VALUES (:id, :tenant, :user, :account, :number, :leaves, :method, :address, :branch, 'requested')"""),
            {
                "id": cheque_id, "tenant": tenant_id, "user": keycloak_id,
                "account": payload.get("account_id"), "number": f"CHK-{cheque_id}",
                "leaves": payload.get("number_of_leaves"), "method": payload.get("delivery_method"),
                "address": payload.get("delivery_address"), "branch": payload.get("branch_name"),
            },
        )
        db.commit()
    except SQLAlchemyError as exc:
        db.rollback()
        _w35_logger.error(f"cheque request failed: {exc}")
        raise HTTPException(status_code=503, detail="cheque store unavailable")
    return {"success": True, "data": {"id": cheque_id, "status": "requested"}}


@app.post("/cheques/{cheque_id}/stop")
def stop_cheque(
    cheque_id: str,
    payload: dict,
    db: Session = Depends(get_session),
    tenant_id: str = Header(..., alias="x-tenant-id"),
):
    try:
        res = db.execute(
            text("""UPDATE cheques SET status = 'stopped', stop_reason = :reason, stop_date = NOW()
                    WHERE cheque_id = :id AND tenant_id = :tenant AND status <> 'stopped'"""),
            {"reason": str(payload.get("reason", ""))[:500], "id": cheque_id, "tenant": tenant_id},
        )
        if res.rowcount == 0:
            db.rollback()
            raise HTTPException(status_code=404, detail="Cheque not found")
        db.commit()
    except HTTPException:
        raise
    except SQLAlchemyError as exc:
        db.rollback()
        _w35_logger.error(f"cheque stop failed: {exc}")
        raise HTTPException(status_code=503, detail="cheque store unavailable")
    return {"success": True, "message": "Cheque stopped successfully"}


@app.get("/cheques/{cheque_id}")
def get_cheque(
    cheque_id: str,
    db: Session = Depends(get_session),
    tenant_id: str = Header(..., alias="x-tenant-id"),
):
    try:
        row = db.execute(
            text("""SELECT cheque_id, account_id, cheque_number, number_of_leaves, delivery_method,
                    delivery_address, branch_name, status, stop_reason, stop_date, created_at
                    FROM cheques WHERE cheque_id = :id AND tenant_id = :tenant"""),
            {"id": cheque_id, "tenant": tenant_id},
        ).mappings().first()
    except SQLAlchemyError as exc:
        _w35_logger.error(f"cheque fetch failed: {exc}")
        raise HTTPException(status_code=503, detail="cheque store unavailable")
    if not row:
        raise HTTPException(status_code=404, detail="Cheque not found")
    return {"success": True, "data": dict(row)}


@app.get("/qr-code")
def get_qr_code(
    recipient: str,
    amount: str,
    currency: str = "NGN",
    note: str = "",
    tenant_id: str = Header(..., alias="x-tenant-id"),
    keycloak_id: str = Header(..., alias="x-keycloak-id"),
    ledger_id: str = Header(..., alias="x-ledger-id"),
    mint_account_id: str = Header(..., alias="x-mint-account-id"),
):
    """Mobile-app GET alias for POST /qr/generate (payment_service.dart)."""
    payload = GenerateQRSchema(recipient=recipient, amount=amount, currency=currency, note=note)
    context = Context(tenant_id=tenant_id, keycloak_id=keycloak_id,
                      ledger_id=ledger_id, mint_account_id=mint_account_id)
    try:
        return {"message": "success", "qr_code_data": QRService().generate_qr_code(payload, context)}
    except QRSigningKeyUnavailable as e:
        _w35_logger.error(f"QR signing key unavailable: {e}")
        raise HTTPException(status_code=503, detail="QR signing is not available on this service.")


@app.post("/qr-payment")
def post_qr_payment(
    payload: ValidateQRSchema,
    tenant_id: str = Header(..., alias="x-tenant-id"),
    keycloak_id: str = Header(..., alias="x-keycloak-id"),
    ledger_id: str = Header(..., alias="x-ledger-id"),
    mint_account_id: str = Header(..., alias="x-mint-account-id"),
):
    """Mobile-app alias for POST /qr/validate (payment_service.dart)."""
    context = Context(tenant_id=tenant_id, keycloak_id=keycloak_id,
                      ledger_id=ledger_id, mint_account_id=mint_account_id)
    try:
        valid = QRService().validate_qr_code(payload, context)
    except QRSigningKeyUnavailable as e:
        _w35_logger.error(f"QR signing key unavailable: {e}")
        raise HTTPException(status_code=503, detail="QR signing is not available on this service.")
    return {"message": "success", "valid": bool(valid)}
