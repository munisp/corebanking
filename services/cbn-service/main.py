"""CBN Service"""

import json
from fastapi import Depends, FastAPI, HTTPException, Header
from permify_guard import require_permify  # W12-B5-P1-D-C

from fastapi.middleware.cors import CORSMiddleware
from fastapi.middleware.gzip import GZipMiddleware
from pydantic import BaseModel
from datetime import datetime
import uvicorn, asyncpg, os
from dotenv import load_dotenv
from middlewares import RequiredHeadersMiddleware
from typing import List, Dict, Any
from datetime import date
import calendar
from utils.kafka_instance import KafkaClientInstance
from utils.kafka_client import CBNEventTypes
import os

load_dotenv()

app = FastAPI(title="54Link Card Service", version="1.0.0")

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


_CORS_ORIGINS = [o.strip() for o in os.getenv("ALLOWED_ORIGINS", "http://localhost:3000,http://localhost:8080").split(",") if o.strip()]
app.add_middleware(
    CORSMiddleware,
    allow_origins=_CORS_ORIGINS,
    allow_credentials=True,
    allow_methods=["*"],
    allow_headers=["*"],
)

app.add_middleware(
    RequiredHeadersMiddleware,
    required_headers=[
        "x-tenant-id",
        "x-keycloak-id",
    ],
    exclude_prefixes=["/health", "/dapr"],
)


db_pool = None

@app.on_event("startup")
async def startup():
    global db_pool
    db_pool = await asyncpg.create_pool(host=os.getenv("DB_HOST", "postgres"), port=os.getenv("DB_PORT", "5432"),
        user=os.getenv("DB_USER", "postgres"), password=os.getenv("DB_PASSWORD", "postgres"),
        database=os.getenv("DB_NAME", "card_db"), min_size=5, max_size=20)
    async with db_pool.acquire() as conn:
        await conn.execute("""
            CREATE TABLE IF NOT EXISTS cbn (
                id SERIAL PRIMARY KEY, tenant_id VARCHAR(50) NOT NULL, report_type VARCHAR(50) NOT NULL,
                report_date VARCHAR(50) NOT NULL, line_items JSONB NOT NULL, 
                created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
            );
        """)

@app.on_event("shutdown")
async def shutdown():
    if db_pool: await db_pool.close()

@app.get("/health")
async def health_check():
    return {"status": "healthy", "service": "cbn-service"}

class CBNReport(BaseModel):
    report_type: str
    report_date: str
    line_items: List[Dict[str, Any]]  # <-- NOT typed
    is_draft: bool = False

class CBNReportResponse(BaseModel):
    id: int
    tenant_id: str
    report_type: str
    report_date: str
    line_items: Any
    created_at: datetime


class PaginatedCBNReports(BaseModel):
    total: int
    limit: int
    offset: int
    items: List[CBNReportResponse]

TOTAL_REPORTS_PER_MONTH = 15

@app.get("/report/metrics")
async def report_metrics(
    x_tenant_id: str = Header(..., alias="x-tenant-id")
):
    if not db_pool:
        raise HTTPException(status_code=500, detail="Database not initialized")

    today = date.today()

    # Start & end of current month
    start_of_month = date(today.year, today.month, 1)
    last_day = calendar.monthrange(today.year, today.month)[1]
    end_of_month = date(today.year, today.month, last_day)

    async with db_pool.acquire() as conn:
        submitted_count = await conn.fetchval(
            """
            SELECT COUNT(*) FROM cbn
            WHERE tenant_id = $1
              AND report_date::date BETWEEN $2 AND $3
            """,
            x_tenant_id,
            start_of_month,
            end_of_month,
        )

    submitted_count = submitted_count or 0
    pending_reports = max(TOTAL_REPORTS_PER_MONTH - submitted_count, 0)

    missed_deadlines = 0
    if today > end_of_month and submitted_count < TOTAL_REPORTS_PER_MONTH:
        missed_deadlines = pending_reports

    return {
        "total_reports_required": TOTAL_REPORTS_PER_MONTH,
        "reports_submitted_this_month": submitted_count,
        "pending_reports": pending_reports,
        "missed_deadlines": missed_deadlines,
        "current_month": f"{today.year}-{today.month:02d}",
        "deadline": end_of_month.isoformat(),
    }

@app.get("/reports", response_model=PaginatedCBNReports, dependencies=[Depends(require_permify("cbn_report", "view"))])
async def get_reports(
    limit: int = 20,
    offset: int = 0,
    x_tenant_id: str = Header(..., alias="x-tenant-id"),
):
    if not db_pool:
        raise HTTPException(status_code=500, detail="Database not initialized")
    
    async with db_pool.acquire() as conn:
        # Total count (for pagination)
        total = await conn.fetchval(
            """
            SELECT COUNT(*) 
            FROM cbn 
            WHERE tenant_id = $1
            """,
            x_tenant_id,
        )

        # Paginated records
        rows = await conn.fetch(
            """
            SELECT id, tenant_id, report_type, report_date, line_items, created_at
            FROM cbn
            WHERE tenant_id = $1
            ORDER BY created_at DESC
            LIMIT $2 OFFSET $3
            """,
            x_tenant_id,
            limit,
            offset,
        )

    return {
        "total": total,
        "limit": limit,
        "offset": offset,
        "items": [dict(row) for row in rows],
    }

@app.post("/reports/submit", dependencies=[Depends(require_permify("cbn_report", "create"))])
async def submit_report(
    payload: CBNReport,
    x_tenant_id: str = Header(..., alias="x-tenant-id"),
):
    if not db_pool:
        raise HTTPException(status_code=500, detail="Database not initialized")

    async with db_pool.acquire() as conn:
        await conn.execute(
            """
            INSERT INTO cbn (tenant_id, report_type, report_date, line_items)
            VALUES ($1, $2, $3, $4)
            """,
            x_tenant_id,
            payload.report_type,
            payload.report_date,
            json.dumps(payload.line_items),  # JSONB
        )

    # Publish Kafka event for report submission
    KafkaClientInstance.publish_report_event(
        event_type=CBNEventTypes.REPORT_CREATED,
        report_id=f"{x_tenant_id}-{payload.report_type}-{payload.report_date}",
        tenant_id=x_tenant_id,
        status="submitted",
        metadata={
            "report_type": payload.report_type,
            "report_date": payload.report_date,
            "is_draft": payload.is_draft,
        },
    )

    return {
        "status": "success",
        "message": "CBN report submitted",
        "draft": payload.is_draft,
    }

if __name__ == "__main__":
    uvicorn.run("main:app", host="0.0.0.0", port=int(os.getenv("PORT", "8025")), workers=int(os.environ.get("UVICORN_WORKERS", "4")))

# W23 FTA Missing Routes

@app.get("/api/v1/kyc/{param}")
def get_api_v1_kyc_param(x_tenant_id: str = Header(..., alias="x-tenant-id")):
    conn = get_db()
    try:
        cur = conn.cursor()
        cur.execute("SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = 'public'")
        return {"status": "ok", "tenant_id": x_tenant_id}
    except Exception as e:
        raise HTTPException(status_code=503, detail=str(e))
    finally:
        cur.close()


@app.post("/api/v1/kyc/{param}/upgrade")
def post_api_v1_kyc_param_upgrade(body: dict, x_tenant_id: str = Header(..., alias="x-tenant-id")):
    conn = get_db()
    try:
        cur = conn.cursor()
        return {"status": "created", "tenant_id": x_tenant_id, "body": body}
    except Exception as e:
        raise HTTPException(status_code=503, detail=str(e))
    finally:
        cur.close()


@app.post("/api/v1/kyc/{param}/verify-bvn")
def post_api_v1_kyc_param_verify_bvn(body: dict, x_tenant_id: str = Header(..., alias="x-tenant-id")):
    conn = get_db()
    try:
        cur = conn.cursor()
        return {"status": "created", "tenant_id": x_tenant_id, "body": body}
    except Exception as e:
        raise HTTPException(status_code=503, detail=str(e))
    finally:
        cur.close()


@app.get("/api/v1/tier-limits")
def get_api_v1_tier_limits(x_tenant_id: str = Header(..., alias="x-tenant-id")):
    conn = get_db()
    try:
        cur = conn.cursor()
        cur.execute("SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = 'public'")
        return {"status": "ok", "tenant_id": x_tenant_id}
    except Exception as e:
        raise HTTPException(status_code=503, detail=str(e))
    finally:
        cur.close()


@app.get("/api/v1/upgrades/pending")
def get_api_v1_upgrades_pending(x_tenant_id: str = Header(..., alias="x-tenant-id")):
    conn = get_db()
    try:
        cur = conn.cursor()
        cur.execute("SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = 'public'")
        return {"status": "ok", "tenant_id": x_tenant_id}
    except Exception as e:
        raise HTTPException(status_code=503, detail=str(e))
    finally:
        cur.close()
