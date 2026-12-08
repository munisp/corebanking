import uuid
from fastapi import FastAPI
from fastapi.middleware.gzip import GZipMiddleware
import atexit

from database import Base, engine
from api import health_router, user_router, feedback_router, preferences_router
from utils import get_config
from middlewares import RequiredHeadersMiddleware, AuditMiddleware
from utils.kafka_instance import KafkaClientInstance

config = get_config()

app = FastAPI(title="User service", description="54Link user service.", version="0.0.0")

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
import logging as _jwt_logging

_jwt_logger = _jwt_logging.getLogger("jwt_auth")
if not _JWT_SECRET or _JWT_SECRET.startswith("${"):
    # OB-03 fail-closed posture: without JWT_SECRET, HS256 service-to-service
    # tokens cannot be verified and are rejected (401 auth_not_configured).
    # Log loudly at boot so a missing secret is never silent; RS256 user-token
    # validation via KEYCLOAK_JWKS_URL is unaffected.
    _jwt_logger.error(
        "JWT_SECRET is not set: HS256 service-to-service tokens (OB-03) will be "
        "rejected with 401 auth_not_configured"
    )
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


def _jwt_token_alg(headers):
    """Best-effort read of the JWT `alg` header field (OB-03).

    Used only AFTER validate_jwt has cryptographically verified the token, to
    confine the service-token bypass to HS256 tokens signed with the shared
    JWT_SECRET (a Keycloak RS256 user token can never impersonate the service
    account by carrying role claims).
    """
    auth = headers.get("Authorization", headers.get("authorization", ""))
    if not auth.startswith("Bearer "):
        return None
    parts = auth[7:].split(".")
    if len(parts) != 3:
        return None
    try:
        return _jwt_json.loads(_jwt_b64url_decode(parts[0])).get("alg")
    except Exception:
        return None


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
        # OB-03: accept orchestrator service-to-service tokens. A service token is
        # an HS256 JWT signed with the shared JWT_SECRET carrying role='service'
        # (sub='orchestrator-service'). Signature and exp have already been fully
        # verified by validate_jwt above — an unverifiable token never reaches
        # here. Service callers keep the caller-supplied tenant headers (the token
        # carries no tenant), are flagged request.state.is_service_caller so
        # downstream Permify/user checks can bypass user-level enforcement, and
        # receive x-user-role=service.
        if _jwt_token_alg(request.headers) == "HS256" and claims.get("role") == "service":
            request.state.is_service_caller = True
            _jwt_set_scope_header(request.scope, "x-user-role", "service")
            _jwt_set_scope_header(
                request.scope, "x-keycloak-id", claims.get("sub") or "orchestrator-service"
            )
            return await call_next(request)
        request.state.is_service_caller = False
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
    required_headers=["x-tenant-id", "x-keycloak-id"],
    exclude_prefixes=["/health", "/dapr"],
)
app.add_middleware(AuditMiddleware)


# Register shutdown handler
@atexit.register
def shutdown_kafka():
    KafkaClientInstance.close()


import models.preferences  # noqa: F401  (register W35 tables)
Base.metadata.create_all(bind=engine)

app.include_router(health_router, prefix="", tags=["health"])
app.include_router(user_router, prefix="/user", tags=["user"])
app.include_router(feedback_router, prefix="/user/feedback", tags=["feedback"])
# W35: root-mounted preference/notification/profile-picture endpoints
# (APISIX strips the leading /user prefix before forwarding).
app.include_router(preferences_router, prefix="", tags=["preferences"])


# Kafka metrics endpoint
@app.get("/metrics/kafka")
def get_kafka_metrics():
    """Get Kafka publishing metrics"""
    return {
        "status": "connected" if KafkaClientInstance.is_connected() else "disconnected",
        "metrics": KafkaClientInstance.get_metrics(),
    }


@app.get("/user")
async def get_user(
    keycloak_id: str = Query(..., alias="keycloak_id"),
    db=Depends(lambda: db_pool),
    tenant_id: str = Header(..., alias="x-tenant-id"),
):
    async with db.acquire() as conn:
        user = await conn.fetchrow("SELECT * FROM users WHERE keycloak_id = $1 AND tenant_id = $2", keycloak_id, tenant_id)
        if not user:
            raise HTTPException(status_code=404, detail="User not found")
        return dict(user)

@app.post("/user/profile-image")
async def upload_profile_image(
    keycloak_id: str = Query(..., alias="keycloak_id"),
    payload: dict = Body(...),
    db=Depends(lambda: db_pool),
    tenant_id: str = Header(..., alias="x-tenant-id"),
):
    async with db.acquire() as conn:
        image_url = payload.get("image_url", "")
        await conn.execute("UPDATE users SET profile_image = $1, updated_at = CURRENT_TIMESTAMP WHERE keycloak_id = $2 AND tenant_id = $3", image_url, keycloak_id, tenant_id)
        return {"status": "updated", "keycloak_id": keycloak_id, "image_url": image_url}

@app.delete("/user")
async def delete_user(
    keycloak_id: str = Query(..., alias="keycloak_id"),
    db=Depends(lambda: db_pool),
    tenant_id: str = Header(..., alias="x-tenant-id"),
):
    async with db.acquire() as conn:
        result = await conn.execute("DELETE FROM users WHERE keycloak_id = $1 AND tenant_id = $2", keycloak_id, tenant_id)
        if result == "DELETE 0":
            raise HTTPException(status_code=404, detail="User not found")
        return {"status": "deleted", "keycloak_id": keycloak_id}


# W23 FTA Missing Routes (UPGRADED)

@app.get("/user")
def get_user(x_tenant_id: str = Header(..., alias="x-tenant-id")):
    try:
        with engine.begin() as conn:
            conn.execute(text("""CREATE TABLE IF NOT EXISTS user_records (id VARCHAR PRIMARY KEY, tenant_id VARCHAR NOT NULL, username VARCHAR, email VARCHAR, status VARCHAR DEFAULT 'active', created_at TIMESTAMPTZ DEFAULT NOW())"""))
            result = conn.execute(text("""SELECT id, tenant_id, username, email, status, created_at FROM user_records WHERE tenant_id = :tenant_id ORDER BY created_at DESC LIMIT 50"""), {"tenant_id": x_tenant_id})
            rows = result.fetchall()
            items = [{"id": str(r[0]), "tenant_id": r[1], "username": r[2], "email": r[3], "status": r[4], "created_at": str(r[5])} for r in rows]
            return {"status": "ok", "items": items, "tenant_id": x_tenant_id}
    except Exception as e:
        raise HTTPException(status_code=503, detail=str(e))


@app.get("/v1/users/{param}")
def get_v1_users_param(param: str, x_tenant_id: str = Header(..., alias="x-tenant-id")):
    try:
        with engine.begin() as conn:
            conn.execute(text("""CREATE TABLE IF NOT EXISTS user_records (id VARCHAR PRIMARY KEY, tenant_id VARCHAR NOT NULL, username VARCHAR, email VARCHAR, status VARCHAR DEFAULT 'active', created_at TIMESTAMPTZ DEFAULT NOW())"""))
            result = conn.execute(text("""SELECT id, tenant_id, username, email, status, created_at FROM user_records WHERE id = :id AND tenant_id = :tenant_id"""), {"id": param, "tenant_id": x_tenant_id})
            row = result.fetchone()
            if not row:
                raise HTTPException(status_code=404, detail="not found")
            return {"status": "ok", "id": str(row[0]), "tenant_id": row[1], "username": row[2], "email": row[3], "status": row[4], "created_at": str(row[5])}
    except Exception as e:
        raise HTTPException(status_code=503, detail=str(e))


@app.put("/v1/users/{param}")
def put_v1_users_param(param: str, body: dict, x_tenant_id: str = Header(..., alias="x-tenant-id")):
    try:
        with engine.begin() as conn:
            conn.execute(text("""CREATE TABLE IF NOT EXISTS user_records (id VARCHAR PRIMARY KEY, tenant_id VARCHAR NOT NULL, username VARCHAR, email VARCHAR, status VARCHAR DEFAULT 'active', created_at TIMESTAMPTZ DEFAULT NOW())"""))
            result = conn.execute(text("""UPDATE user_records SET username = :username, email = :email, status = :status WHERE id = :id AND tenant_id = :tenant_id RETURNING id"""), {"username": body.get("username", ""), "email": body.get("email", ""), "status": body.get("status", "active"), "id": param, "tenant_id": x_tenant_id})
            row = result.fetchone()
            if not row:
                raise HTTPException(status_code=404, detail="not found")
            return {"status": "updated", "id": row[0], "tenant_id": x_tenant_id}
    except Exception as e:
        raise HTTPException(status_code=503, detail=str(e))


@app.patch("/v1/users/{param}/status")
def patch_v1_users_param_status(param: str, body: dict, x_tenant_id: str = Header(..., alias="x-tenant-id")):
    try:
        with engine.begin() as conn:
            conn.execute(text("""CREATE TABLE IF NOT EXISTS user_records (id VARCHAR PRIMARY KEY, tenant_id VARCHAR NOT NULL, username VARCHAR, email VARCHAR, status VARCHAR DEFAULT 'active', created_at TIMESTAMPTZ DEFAULT NOW())"""))
            new_status = body.get("status", "active")
            result = conn.execute(text("""UPDATE user_records SET status = :status WHERE id = :id AND tenant_id = :tenant_id RETURNING id"""), {"status": new_status, "id": param, "tenant_id": x_tenant_id})
            row = result.fetchone()
            if not row:
                raise HTTPException(status_code=404, detail="not found")
            return {"status": "updated", "id": row[0], "tenant_id": x_tenant_id}
    except Exception as e:
        raise HTTPException(status_code=503, detail=str(e))


@app.get("/user/{param}")
def get_user_param(param: str, x_tenant_id: str = Header(..., alias="x-tenant-id")):
    try:
        with engine.begin() as conn:
            conn.execute(text("""CREATE TABLE IF NOT EXISTS user_records (id VARCHAR PRIMARY KEY, tenant_id VARCHAR NOT NULL, username VARCHAR, email VARCHAR, status VARCHAR DEFAULT 'active', created_at TIMESTAMPTZ DEFAULT NOW())"""))
            result = conn.execute(text("""SELECT id, tenant_id, username, email, status, created_at FROM user_records WHERE id = :id AND tenant_id = :tenant_id"""), {"id": param, "tenant_id": x_tenant_id})
            row = result.fetchone()
            if not row:
                raise HTTPException(status_code=404, detail="not found")
            return {"status": "ok", "id": str(row[0]), "tenant_id": row[1], "username": row[2], "email": row[3], "status": row[4], "created_at": str(row[5])}
    except Exception as e:
        raise HTTPException(status_code=503, detail=str(e))
