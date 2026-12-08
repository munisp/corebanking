import logging
import atexit
from fastapi import FastAPI
from fastapi.middleware.gzip import GZipMiddleware
from sqlalchemy import text

from database import Base, engine
from api.v1 import health_router, admin_router, developer_platform_router
from utils import get_config
from middlewares import RequiredHeadersMiddleware, AuditMiddleware
from utils.kafka_instance import KafkaClientInstance

# Setup logging
logging.basicConfig(level=logging.INFO)
logger = logging.getLogger(__name__)

# Setup config
config = get_config()

app = FastAPI(
    title="Admin service", description="54link admin service.", version="0.0.1"
)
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
    required_headers=[
        "x-tenant-id",
    ],
    exclude_prefixes=["/health", "/dapr", "/metrics", "/metrics/kafka"],
)
app.add_middleware(AuditMiddleware)


# Register shutdown handler
@atexit.register
def shutdown_kafka():
    KafkaClientInstance.close()


try:
    Base.metadata.create_all(bind=engine)
except Exception as _e:
    logger.warning(f"create_all deferred (DB not ready yet): {_e}")

app.include_router(health_router, prefix="", tags=["health"])
app.include_router(admin_router, prefix="/admin", tags=["admin"])
app.include_router(developer_platform_router, prefix="/api/v1/admin", tags=["developer_platform"])


# Kafka metrics endpoint
@app.get("/metrics/kafka")
def get_kafka_metrics():
    """Get Kafka publishing metrics"""
    return {
        "status": "connected" if KafkaClientInstance.is_connected() else "disconnected",
        "metrics": KafkaClientInstance.get_metrics(),
    }


def run_migrations():
    """
    Idempotent schema migrations — safe to run on every startup.
    """
    try:
        with engine.connect() as conn:
            # Migrate access_level from legacy enum to VARCHAR
            result = conn.execute(
                text(
                    "SELECT data_type FROM information_schema.columns "
                    "WHERE table_name='admin' AND column_name='access_level'"
                )
            )
            row = result.fetchone()
            if row and row[0].lower() != "character varying":
                conn.execute(
                    text(
                        "ALTER TABLE admin ALTER COLUMN access_level TYPE VARCHAR(100) "
                        "USING access_level::text"
                    )
                )
                conn.execute(text("DROP TYPE IF EXISTS accesslevel"))
                conn.commit()
                logger.info("✅ Migrated admin.access_level to VARCHAR(100)")

            # Add branch_id column if it doesn't exist
            result = conn.execute(
                text(
                    "SELECT column_name FROM information_schema.columns "
                    "WHERE table_name='admin' AND column_name='branch_id'"
                )
            )
            if not result.fetchone():
                conn.execute(text("ALTER TABLE admin ADD COLUMN branch_id VARCHAR"))
                conn.commit()
                logger.info("✅ Added admin.branch_id column")

            # Add is_verified column if it doesn't exist
            result = conn.execute(
                text(
                    "SELECT column_name FROM information_schema.columns "
                    "WHERE table_name='admin' AND column_name='is_verified'"
                )
            )
            if not result.fetchone():
                conn.execute(text("ALTER TABLE admin ADD COLUMN is_verified BOOLEAN NOT NULL DEFAULT FALSE"))
                conn.commit()
                logger.info("✅ Added admin.is_verified column")
    except Exception as e:
        logger.warning(f"Migration check skipped or already applied: {e}")


@app.on_event("startup")
async def startup_event():
    # Retry create_all in case the DB wasn't ready at import time
    try:
        Base.metadata.create_all(bind=engine)
    except Exception as e:
        logger.warning(f"create_all on startup failed: {e}")
    run_migrations()
    logger.info("🚀 Admin Service is running..")


# W23 FTA Missing Routes

@app.get("/admin")
def get_admin(x_tenant_id: str = Header(..., alias="x-tenant-id")):
    conn = get_db()
    try:
        cur = conn.cursor()
        cur.execute("SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = 'public'")
        return {"status": "ok", "tenant_id": x_tenant_id}
    except Exception as e:
        raise HTTPException(status_code=503, detail=str(e))
    finally:
        cur.close()
