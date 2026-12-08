"""
UBO (Ultimate Beneficial Owner) Identification Service
Analyzes ownership structures to identify individuals with >25% ownership
"""

import os
from typing import Dict, Any, Optional, List
from datetime import datetime

from fastapi import FastAPI, HTTPException, Header, Request
from fastapi.middleware.gzip import GZipMiddleware
from pydantic import BaseModel
import structlog
import networkx as nx
import asyncpg

logger = structlog.get_logger()

app = FastAPI(
    title="54link-dev UBO Identification Service",
    description="Ultimate Beneficial Owner identification and verification",
    version="1.0.0"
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
# --- Permify authorization (W12-B5-P0-D2) ---
# Every mutating handler performs a REAL Permify permission check AFTER
# JWTAuthMiddleware has authenticated the caller. Subject = verified JWT sub,
# tenant = verified tenant claim, resource = domain entity id, permission per
# action (schema entities: services/auth-service/schemas/permify/
# v2-kyc-compliance.fragment). FAIL-CLOSED: Permify unreachable/non-200 => 503;
# denied => 403. Canonical pattern: services/auth-service/adapters/permify.py
# check_permission (REST /v1/tenants/{tenant}/permissions/check).
import json as _permify_json
import logging as _permify_logging
import urllib.request as _permify_urlreq


def _permify_http_post(url, payload):
    """POST a Permify check; returns (status, json_body) or None on transport/error."""
    data = _permify_json.dumps(payload).encode()
    req = _permify_urlreq.Request(url, data=data, headers={"Content-Type": "application/json"}, method="POST")
    try:
        with _permify_urlreq.urlopen(req, timeout=5) as resp:
            try:
                return resp.status, _permify_json.loads(resp.read().decode() or "{}")
            except Exception:
                return resp.status, None
    except _permify_urlreq.HTTPError as exc:  # non-2xx still yields a status
        return exc.code, None
    except Exception as exc:
        _permify_logging.getLogger(__name__).error("permify check unreachable: %s", exc)
        return None

_PERMIFY_URL = os.getenv("PERMIFY_URL", "http://permify:3476").rstrip("/")
_PERMIFY_DEFAULT_TENANT = os.getenv("PERMIFY_DEFAULT_TENANT", "bpmgd")
_permify_logger = _permify_logging.getLogger(__name__)


def permify_authorize(request, entity_type, entity_id, permission):
    """Enforce <permission> on entity_type:entity_id for the JWT-verified caller.

    Raises HTTPException(403) on denial and HTTPException(503) when Permify is
    unreachable or errors (fail-closed). Returns True when allowed.
    """
    claims = getattr(request.state, "jwt_claims", None) or {}
    subject = claims.get("sub") or claims.get("keycloak_id") or ""
    tenant_id = claims.get("tenant_id") or claims.get("tenant") or _PERMIFY_DEFAULT_TENANT
    entity_id = str(entity_id or "")
    if not subject or not entity_id:
        raise HTTPException(status_code=403, detail="authorization context incomplete")
    payload = {
        "metadata": {"schema_version": "", "snap_token": "", "depth": 20},
        "entity": {"type": entity_type, "id": entity_id},
        "permission": permission,
        "subject": {"type": "user", "id": subject},
    }
    url = f"{_PERMIFY_URL}/v1/tenants/{tenant_id}/permissions/check"
    resp = _permify_http_post(url, payload)
    if resp is None:
        raise HTTPException(status_code=503, detail="authorization_unavailable: permify unreachable (fail-closed)")
    status, body = resp
    if status != 200:
        _permify_logger.error("permify check %s on %s:%s http=%s", permission, entity_type, entity_id, status)
        raise HTTPException(status_code=503, detail="authorization_unavailable: permify check failed (fail-closed)")
    can = (body or {}).get("can")
    allowed = can == "CHECK_RESULT_ALLOWED" or can is True
    if not allowed:
        raise HTTPException(status_code=403, detail=f"permify: {permission} denied on {entity_type}:{entity_id}")
    return True


# --- AsyncPG pool and boot-time schema ---
_db_pool: Optional[asyncpg.Pool] = None


async def get_db_pool() -> asyncpg.Pool:
    global _db_pool
    if _db_pool is None:
        dsn = os.getenv("DATABASE_URL", "postgresql://localhost:5432/postgres")
        _db_pool = await asyncpg.create_pool(dsn, min_size=2, max_size=10)
    return _db_pool


async def init_schema():
    pool = await get_db_pool()
    async with pool.acquire() as conn:
        await conn.execute("""
            CREATE TABLE IF NOT EXISTS ubo_nodes (
                id TEXT PRIMARY KEY,
                name TEXT NOT NULL,
                type TEXT NOT NULL,
                tenant_id TEXT NOT NULL DEFAULT '',
                created_at TIMESTAMPTZ DEFAULT NOW()
            )
        """)
        await conn.execute("""
            CREATE TABLE IF NOT EXISTS ubo_edges (
                id SERIAL PRIMARY KEY,
                source_id TEXT NOT NULL REFERENCES ubo_nodes(id) ON DELETE CASCADE,
                target_id TEXT NOT NULL REFERENCES ubo_nodes(id) ON DELETE CASCADE,
                ownership_percentage DOUBLE PRECISION NOT NULL DEFAULT 0,
                tenant_id TEXT NOT NULL DEFAULT '',
                created_at TIMESTAMPTZ DEFAULT NOW(),
                UNIQUE(source_id, target_id)
            )
        """)
        await conn.execute("CREATE INDEX IF NOT EXISTS idx_ubo_nodes_tenant ON ubo_nodes(tenant_id)")
        await conn.execute("CREATE INDEX IF NOT EXISTS idx_ubo_edges_tenant ON ubo_edges(tenant_id)")
        await conn.execute("CREATE INDEX IF NOT EXISTS idx_ubo_edges_source ON ubo_edges(source_id)")
        await conn.execute("CREATE INDEX IF NOT EXISTS idx_ubo_edges_target ON ubo_edges(target_id)")


class OwnershipNode(BaseModel):
    entity_id: str
    entity_name: str
    entity_type: str  # "individual" or "company"
    ownership_percentage: float


class OwnershipStructureRequest(BaseModel):
    company_rc_number: str
    company_name: str
    shareholders: List[OwnershipNode]


class AddNodeRequest(BaseModel):
    entity_id: str
    entity_name: str
    entity_type: str


class AddEdgeRequest(BaseModel):
    source_id: str
    target_id: str
    ownership_percentage: float


@app.on_event("startup")
async def on_startup():
    try:
        await init_schema()
        logger.info("UBO service schema initialized")
    except Exception as e:
        logger.error(f"UBO service schema init failed: {e}")
        raise


@app.get("/health")
async def health_check():
    return {"status": "healthy"}


@app.post("/api/v1/identify-ubo")
async def identify_ubo(request: OwnershipStructureRequest, http_request: Request, x_tenant_id: str = Header(...)):
    """
    Identify Ultimate Beneficial Owners (individuals with >25% ownership)
    """
    permify_authorize(http_request, "ubo_graph", request.company_rc_number, "identify")
    pool = await get_db_pool()
    try:
        async with pool.acquire() as conn:
            async with conn.transaction():
                # Persist company node
                await conn.execute(
                    """INSERT INTO ubo_nodes (id, name, type, tenant_id)
                       VALUES ($1, $2, $3, $4)
                       ON CONFLICT (id) DO UPDATE SET name = $2, type = $3""",
                    request.company_rc_number, request.company_name, "company", x_tenant_id
                )
                # Persist shareholder nodes and edges
                for shareholder in request.shareholders:
                    await conn.execute(
                        """INSERT INTO ubo_nodes (id, name, type, tenant_id)
                           VALUES ($1, $2, $3, $4)
                           ON CONFLICT (id) DO UPDATE SET name = $2, type = $3""",
                        shareholder.entity_id, shareholder.entity_name, shareholder.entity_type, x_tenant_id
                    )
                    await conn.execute(
                        """INSERT INTO ubo_edges (source_id, target_id, ownership_percentage, tenant_id)
                           VALUES ($1, $2, $3, $4)
                           ON CONFLICT (source_id, target_id) DO UPDATE SET ownership_percentage = $3""",
                        shareholder.entity_id, request.company_rc_number, shareholder.ownership_percentage, x_tenant_id
                    )

        # Rebuild graph from PG (tenant-scoped)
        G = nx.DiGraph()
        async with pool.acquire() as conn:
            nodes = await conn.fetch(
                "SELECT id, name, type FROM ubo_nodes WHERE tenant_id = $1", x_tenant_id
            )
            for row in nodes:
                G.add_node(row["id"], name=row["name"], type=row["type"])
            edges = await conn.fetch(
                "SELECT source_id, target_id, ownership_percentage FROM ubo_edges WHERE tenant_id = $1", x_tenant_id
            )
            for row in edges:
                G.add_edge(row["source_id"], row["target_id"], ownership=row["ownership_percentage"])

        # Identify UBOs (individuals with >25% ownership)
        ubos = []
        for node in G.nodes():
            node_data = G.nodes[node]
            if node_data.get("type") == "individual":
                edges = list(G.out_edges(node, data=True))
                if edges:
                    ownership = edges[0][2].get("ownership", 0)
                    if ownership > 25.0:
                        ubos.append({
                            "individual_id": node,
                            "name": node_data["name"],
                            "ownership_percentage": ownership,
                            "ubo_status": "confirmed",
                            "requires_kyc": True
                        })

        logger.info(
            "UBO identification completed",
            company=request.company_name,
            ubos_found=len(ubos)
        )

        return {
            "company_rc_number": request.company_rc_number,
            "company_name": request.company_name,
            "ubos": ubos,
            "ubo_count": len(ubos),
            "identification_date": datetime.utcnow().isoformat(),
            "requires_ubo_kyc": len(ubos) > 0
        }

    except asyncpg.PostgresError as e:
        logger.error(f"UBO identification DB error: {str(e)}")
        raise HTTPException(status_code=503, detail=f"db_unavailable: {str(e)}")
    except Exception as e:
        logger.error(f"UBO identification failed: {str(e)}")
        raise HTTPException(status_code=500, detail=f"UBO identification failed: {str(e)}")


@app.post("/api/v1/ubo-nodes")
async def add_node(body: AddNodeRequest, http_request: Request, x_tenant_id: str = Header(...)):
    permify_authorize(http_request, "ubo_graph", body.entity_id, "create")
    pool = await get_db_pool()
    try:
        async with pool.acquire() as conn:
            await conn.execute(
                "INSERT INTO ubo_nodes (id, name, type, tenant_id) VALUES ($1, $2, $3, $4)",
                body.entity_id, body.entity_name, body.entity_type, x_tenant_id
            )
        return {"id": body.entity_id, "status": "created"}
    except asyncpg.PostgresError as e:
        logger.error(f"add_node DB error: {e}")
        raise HTTPException(status_code=503, detail=f"db_unavailable: {str(e)}")


@app.post("/api/v1/ubo-edges")
async def add_edge(body: AddEdgeRequest, http_request: Request, x_tenant_id: str = Header(...)):
    permify_authorize(http_request, "ubo_graph", f"{body.source_id}->{body.target_id}", "create")
    pool = await get_db_pool()
    try:
        async with pool.acquire() as conn:
            await conn.execute(
                """INSERT INTO ubo_edges (source_id, target_id, ownership_percentage, tenant_id)
                   VALUES ($1, $2, $3, $4)
                   ON CONFLICT (source_id, target_id) DO UPDATE SET ownership_percentage = $3""",
                body.source_id, body.target_id, body.ownership_percentage, x_tenant_id
            )
        return {"source": body.source_id, "target": body.target_id, "status": "created"}
    except asyncpg.PostgresError as e:
        logger.error(f"add_edge DB error: {e}")
        raise HTTPException(status_code=503, detail=f"db_unavailable: {str(e)}")


if __name__ == "__main__":
    import uvicorn
    uvicorn.run("main:app", host="0.0.0.0", port=int(os.getenv("PORT", 8021)), workers=int(os.environ.get("UVICORN_WORKERS", "4")))
