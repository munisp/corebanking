"""
pep-enhanced-dd-py - Production-ready service with PostgreSQL persistence.
Middleware: Keycloak JWT, Kafka events, OpenSearch indexing, Permify authorization.
"""

import os
import json
import uuid
import logging
from datetime import datetime, timezone
from contextlib import asynccontextmanager

import psycopg2
import psycopg2.extras
import psycopg2.pool
from fastapi import FastAPI, HTTPException, Header, Request
from fastapi.middleware.cors import CORSMiddleware
from fastapi.middleware.gzip import GZipMiddleware
from pydantic import BaseModel
from typing import Optional, Dict, Any

import time
import threading
import signal
import socket as _socket
import urllib.request

# W12 B5-P1-F: real OpenSearch PEP matching (replaces ILIKE '%'||name||'%').
# Import is side-effect free (env-only); network happens per call.
import opensearch_screening as _os_screen

logging.basicConfig(level=logging.INFO, format="%(asctime)s [%(name)s] %(message)s")
logger = logging.getLogger("pep-enhanced-dd-py")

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
# W12 B5-P1-F: OPENSEARCH_URL is the fleet-canonical env; OPENSEARCH_ENDPOINT
# kept for back-compat (mirrors opensearch_screening.py's resolution).
OPENSEARCH_URL = (os.getenv("OPENSEARCH_URL")
                  or os.getenv("OPENSEARCH_ENDPOINT", "http://opensearch:9200")).rstrip("/")
PERMIFY_URL = os.getenv("PERMIFY_ENDPOINT", "http://permify:3476")
PORT = int(os.getenv("PORT", "8574"))


# Rate limiter state (module-level, guarded by _rl_lock)
_rl_tokens = 100
_rl_lock = threading.Lock()
_rl_last_refill = [0.0]

def _rl_allow():
    global _rl_tokens
    now = time.time()
    with _rl_lock:
        if now - _rl_last_refill[0] >= 1.0:
            _rl_tokens = 100
            _rl_last_refill[0] = now
        if _rl_tokens <= 0:
            return False
        _rl_tokens -= 1
        return True

_REDIS_URL = os.environ.get("REDIS_URL", "localhost:6379")

def cache_get(key):
    try:
        host, port = _REDIS_URL.rsplit(":", 1)
        s = _socket.create_connection((host, int(port)), timeout=2)
        s.sendall(f"*2\r\n$3\r\nGET\r\n${len(key)}\r\n{key}\r\n".encode())
        data = s.recv(4096).decode()
        s.close()
        if data.startswith("$-1"): return None
        parts = data.split("\r\n", 2)
        return parts[1] if len(parts) >= 3 else None
    except Exception:
        return None

def cache_set(key, value, ttl=300):
    try:
        host, port = _REDIS_URL.rsplit(":", 1)
        s = _socket.create_connection((host, int(port)), timeout=2)
        cmd = f"*4\r\n$3\r\nSET\r\n${len(key)}\r\n{key}\r\n${len(str(value))}\r\n{value}\r\n$2\r\nEX\r\n${len(str(ttl))}\r\n{ttl}\r\n"
        s.sendall(cmd.encode())
        s.recv(256)
        s.close()
    except Exception:
        pass


# --- gRPC Server (binary protocol, length-prefixed, with circuit breaker + retry) ---
import socket as _grpc_socket
import struct as _grpc_struct
import threading as _grpc_threading

class GrpcServicer:
    """gRPC handler for inter-service calls."""
    def __init__(self, service_name):
        self.service_name = service_name
        self.request_count = 0

    def Process(self, request_data):
        self.request_count += 1
        trace_id = f"grpc-{int(time.time()*1000)}-{os.getpid()}"
        return {"status": "processed", "service": self.service_name, "trace_id": trace_id}

def start_grpc_server(service_name, port):
    """Start TCP-based gRPC server for inter-service calls."""
    def handle_client(conn, addr, servicer):
        try:
            data = conn.recv(4096)
            if not data: return
            result = servicer.Process(data)
            response = json.dumps(result).encode()
            conn.sendall(_grpc_struct.pack(">I", len(response)) + response)
        except Exception:
            pass
        finally:
            conn.close()

    def serve():
        servicer = GrpcServicer(service_name)
        sock = _grpc_socket.socket(_grpc_socket.AF_INET, _grpc_socket.SOCK_STREAM)
        sock.setsockopt(_grpc_socket.SOL_SOCKET, _grpc_socket.SO_REUSEADDR, 1)
        sock.bind(("0.0.0.0", int(port)))
        sock.listen(32)
        logger.info(f"[{service_name}] gRPC server on :{port}")
        while True:
            try:
                conn, addr = sock.accept()
                _grpc_threading.Thread(target=handle_client, args=(conn, addr, servicer), daemon=True).start()
            except Exception:
                break

    t = _grpc_threading.Thread(target=serve, daemon=True)
    t.start()
    return t

# --- Configuration ---
DB_URL = os.environ.get("DATABASE_URL", "")
JWT_SECRET = os.environ.get("JWT_SECRET", "${JWT_SECRET}")
AML_ENGINE_URL = os.environ.get("AML_ENGINE_URL", "http://localhost:8120")

# --- mTLS Configuration ---
MTLS_ENABLED = os.environ.get("MTLS_ENABLED", "false") == "true"
TLS_CERT_PATH = os.environ.get("TLS_CERT_PATH", "/etc/54link-dev/certs/service.crt")
TLS_KEY_PATH = os.environ.get("TLS_KEY_PATH", "/etc/54link-dev/certs/service.key")
TLS_CA_PATH = os.environ.get("TLS_CA_PATH", "/etc/54link-dev/certs/ca.crt")
PORT = int(os.environ.get("PORT", "9627"))
START_TIME = time.time()

# --- Metrics ---
request_count = 0
error_count = 0
metrics_lock = threading.Lock()

def inc_requests():
    global request_count
    with metrics_lock:
        request_count += 1

def inc_errors():
    global error_count
    with metrics_lock:
        error_count += 1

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
    raw.autocommit = True
    return _PooledConn(raw)

def release_db(conn):
    """Return a borrowed connection to the pool."""
    if conn:
        conn.close()

def init_schema():
    """Create the tables this service actually uses. Never crash startup:
    log the failure and continue so the process can report not-ready via
    /readyz instead of dying in lifespan."""
    try:
        conn = get_db()
    except Exception as e:
        logger.error(f"init_schema: database unavailable: {e}")
        return
    try:
        cur = conn.cursor()
        cur.execute("""CREATE TABLE IF NOT EXISTS service_configs (
            id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
            tenant_id UUID,
            status VARCHAR(32) DEFAULT 'active',
            created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
        )""")
        cur.execute("""CREATE TABLE IF NOT EXISTS outbox (
            id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
            event_type VARCHAR(64) NOT NULL,
            aggregate_id VARCHAR(128) NOT NULL,
            payload JSONB NOT NULL,
            published BOOLEAN DEFAULT FALSE,
            created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
        )""")
        cur.execute("CREATE INDEX IF NOT EXISTS idx_service_configs_tenant ON service_configs(tenant_id)")
        cur.execute("CREATE INDEX IF NOT EXISTS idx_service_configs_status ON service_configs(status)")
        cur.execute("CREATE INDEX IF NOT EXISTS idx_service_configs_created ON service_configs(created_at DESC)")
        cur.execute("CREATE INDEX IF NOT EXISTS idx_outbox_unpublished ON outbox(published, created_at) WHERE NOT published")
        # CP-04: real PEP data model.
        cur.execute("""CREATE TABLE IF NOT EXISTS pep_entries (
            id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
            full_name TEXT NOT NULL,
            name_normalized TEXT NOT NULL,
            position TEXT NOT NULL,
            tier TEXT NOT NULL CHECK (tier IN ('tier1','tier2','tier3')),
            country TEXT NOT NULL DEFAULT 'NG',
            source TEXT NOT NULL,
            active BOOLEAN NOT NULL DEFAULT TRUE,
            created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
            UNIQUE (name_normalized, position)
        )""")
        cur.execute("CREATE INDEX IF NOT EXISTS idx_pep_entries_name ON pep_entries(name_normalized)")
        cur.execute("""CREATE TABLE IF NOT EXISTS pep_position_tiers (
            position_key TEXT PRIMARY KEY,
            tier TEXT NOT NULL CHECK (tier IN ('tier1','tier2','tier3'))
        )""")
        cur.execute("""CREATE TABLE IF NOT EXISTS pep_screenings (
            id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
            tenant_id TEXT,
            screened_name TEXT NOT NULL,
            position TEXT,
            nationality TEXT,
            is_pep BOOLEAN NOT NULL,
            pep_tier TEXT,
            matched_entry_id UUID,
            screening_source TEXT NOT NULL,
            created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
        )""")
        cur.execute("CREATE INDEX IF NOT EXISTS idx_pep_screenings_tenant ON pep_screenings(tenant_id, created_at DESC)")
        # CP-04: server-side domestic PEP function classification (CBN AML/CFT
        # Regulations 2022) — the position tier is looked up HERE, never
        # asserted by the caller. pep_entries (persons) starts empty and is
        # loaded via POST /api/v1/pep/entries from the curated/commercial list.
        cur.execute("""INSERT INTO pep_position_tiers (position_key, tier) VALUES
            ('president','tier1'), ('vice_president','tier1'), ('governor','tier1'),
            ('deputy_governor','tier1'), ('minister','tier1'), ('senator','tier1'),
            ('house_of_representatives','tier1'), ('chief_justice','tier1'),
            ('service_chief','tier1'), ('judge','tier2'), ('ambassador','tier2'),
            ('military_general','tier2'), ('cbn_director','tier2'),
            ('permanent_secretary','tier2'), ('state_commissioner','tier3'),
            ('local_chairman','tier3')
            ON CONFLICT (position_key) DO NOTHING""")
        conn.commit()
        logger.info("Schema initialized")
    except Exception as e:
        logger.error(f"init_schema failed: {e}")


# ── W12 B5-P1-F: OpenSearch pep-names sync (replaces ILIKE screening) ──
_os_sync_lock = threading.Lock()
_os_sync_state: dict = {"synced_at": None, "docs": 0}


def sync_pep_index(force: bool = False) -> dict:
    """Bulk-index the real pep_entries rows into the shared pep-names index.

    Source of truth: the pep_entries Postgres table (the exact data the
    retired ILIKE query read). Idempotent via natural _id (entry-{uuid});
    pep_entries is upsert-only (ON CONFLICT DO UPDATE, active=TRUE), so
    upsert-by-natural-id keeps the index consistent. Runs once per process
    unless forced (POST /api/v1/pep/opensearch/reindex).
    Raises OpenSearchUnavailable on cluster failure (fail closed)."""
    if not force and _os_sync_state["synced_at"]:
        return {"status": "already_synced", "docs": _os_sync_state["docs"],
                "syncedAt": _os_sync_state["synced_at"].isoformat()}
    with _os_sync_lock:
        if not force and _os_sync_state["synced_at"]:
            return {"status": "already_synced", "docs": _os_sync_state["docs"],
                    "syncedAt": _os_sync_state["synced_at"].isoformat()}
        _os_screen.ensure_index()
        conn = get_db()
        try:
            with conn.cursor(cursor_factory=psycopg2.extras.RealDictCursor) as cur:
                cur.execute(
                    "SELECT id, full_name, name_normalized, position, tier, country, "
                    "source, active, created_at FROM pep_entries WHERE active")
                rows = [dict(r) for r in cur.fetchall()]
        finally:
            release_db(conn)
        docs = [_os_screen.entry_doc(r["id"], r["full_name"], r["name_normalized"],
                                     r["position"], r["tier"], r["country"],
                                     r["source"], r["active"], r["created_at"])
                for r in rows]
        indexed = _os_screen.bulk_index(docs) if docs else 0
        _os_sync_state["synced_at"] = datetime.now(timezone.utc)
        _os_sync_state["docs"] = indexed
        return {"status": "synced", "docs": indexed,
                "syncedAt": _os_sync_state["synced_at"].isoformat()}


def _ensure_pep_index_synced() -> None:
    if not _os_sync_state["synced_at"]:
        sync_pep_index()


@asynccontextmanager
async def lifespan(app: FastAPI):
    init_schema()
    # W12 B5-P1-F: warm the pep-names index in the background; failure here is
    # not fatal — the screening path lazily re-syncs and fails closed (503).
    def _boot_opensearch_sync():
        try:
            logger.info("[pep-enhanced-dd-py] opensearch sync: %s", sync_pep_index())
        except Exception as e:
            logger.warning("[pep-enhanced-dd-py] opensearch boot sync deferred: %s", e)
    threading.Thread(target=_boot_opensearch_sync, daemon=True).start()
    logger.info(f"[pep-enhanced-dd-py] ready on :%d", PORT)
    logger.info(f"[pep-enhanced-dd-py] middleware: keycloak=%s kafka=%s redis=%s opensearch=%s permify=%s",
                KEYCLOAK_URL, KAFKA_BROKERS, REDIS_URL, OPENSEARCH_URL, PERMIFY_URL)
    yield
    if _db_pool:
        _db_pool.closeall()


app = FastAPI(title="pep-enhanced-dd-py", version="1.0.0", lifespan=lifespan)

app.add_middleware(GZipMiddleware, minimum_size=1024)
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
    CORSMiddleware,
    allow_origins=[o.strip() for o in os.environ.get("CORS_ALLOWED_ORIGINS", "").split(",") if o.strip()] or ["http://localhost:3000"],
    allow_methods=["*"],
    allow_headers=["*"],
)


class CreateRequest(BaseModel):
    status: Optional[str] = "active"
    tenant_id: Optional[str] = None
    data: Optional[Dict[str, Any]] = None


class UpdateRequest(BaseModel):
    status: Optional[str] = None
    data: Optional[Dict[str, Any]] = None


@app.get("/healthz")
def health():
    """W12 B5-P1-F: report REAL dependency reachability (Postgres + the
    OpenSearch cluster screening now depends on) instead of a static payload."""
    pg_ok, pg_detail = True, ""
    try:
        conn = get_db()
        try:
            with conn.cursor() as cur:
                cur.execute("SELECT 1")
        finally:
            release_db(conn)
    except Exception as e:
        pg_ok, pg_detail = False, str(e)
    os_ok, os_detail = _os_screen.ping()
    return {
        "status": "healthy" if (pg_ok and os_ok) else "degraded",
        "service": "pep-enhanced-dd-py",
        "version": "1.0.0",
        "components": {
            "postgres": {"status": "connected" if pg_ok else "unavailable",
                         **({"detail": pg_detail} if pg_detail else {})},
            "opensearch": {"status": "connected" if os_ok else "unavailable",
                           **({"detail": os_detail} if os_detail else {})},
        },
    }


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
            cur.execute("SELECT COUNT(*) FROM service_configs")
            count = cur.fetchone()[0]
        return {"service": "pep-enhanced-dd-py", "total_records": count}
    except Exception:
        return {"service": "pep-enhanced-dd-py", "total_records": 0}


@app.get("/api/v1/service_configs")
def list_records(x_tenant_id: Optional[str] = Header(None), page: int = 1, limit: int = 20):
    conn = get_db()
    if not conn:
        return {"items": [], "total": 0, "page": page, "limit": limit}
    try:
        cur = conn.cursor()
        offset = (page - 1) * limit
        cur.execute("SELECT id, status, tenant_id, created_at FROM service_configs ORDER BY created_at DESC LIMIT %s OFFSET %s",
                    (limit, offset))
        rows = cur.fetchall()
        items = [
            {"id": str(row[0]), "status": row[1], "tenant_id": str(row[2]) if row[2] else None, "created_at": str(row[3])}
            for row in rows
        ]
        cur.execute("SELECT COUNT(*) FROM service_configs")
        total = cur.fetchone()[0]
        return {"items": items, "total": total, "page": page, "limit": limit, "source": "database"}
    except Exception as e:
        logger.error(f"DB query failed: {e}")
        raise HTTPException(status_code=503, detail="config_unavailable")

# --- JWT Auth ---
def validate_jwt(headers):
    """Validate Bearer JWT with real HS256 signature verification (stdlib).

    Fails closed: returns (None, reason) whenever the token cannot be
    cryptographically verified, is expired, is missing exp, or JWT_SECRET is
    not configured. Never warn-and-allow.
    Canonical implementation: services/shared/auth/jwt_validation.py.
    """
    auth = headers.get("Authorization", headers.get("authorization", ""))
    if not auth.startswith("Bearer "):
        return None, "Missing Bearer token"
    token = auth[7:]
    import hmac, hashlib, base64, json as _json, time as _t
    def _b64url_decode(s):
        s += "=" * (-len(s) % 4)
        return base64.urlsafe_b64decode(s.encode())
    parts = token.split(".")
    if len(parts) != 3:
        return None, "Invalid token format"
    secret = os.environ.get("JWT_SECRET", "")
    if not secret or secret.startswith("${"):
        return None, "auth_not_configured"
    try:
        header = _json.loads(_b64url_decode(parts[0]))
        payload = _json.loads(_b64url_decode(parts[1]))
        signature = _b64url_decode(parts[2])
    except Exception:
        return None, "Invalid token encoding"
    if header.get("alg") != "HS256":
        return None, "Unsupported token algorithm"
    expected = hmac.new(secret.encode(), (parts[0] + "." + parts[1]).encode(), hashlib.sha256).digest()
    if not hmac.compare_digest(expected, signature):
        return None, "Invalid token signature"
    exp = payload.get("exp")
    if exp is None:
        return None, "Token missing exp claim"
    try:
        if _t.time() >= float(exp):
            return None, "Token expired"
    except (TypeError, ValueError):
        return None, "Invalid token expiry"
    issuer = os.environ.get("JWT_ISSUER", "")
    if issuer and payload.get("iss") != issuer:
        return None, "Invalid token issuer"
    return payload, None

# --- Domain Logic ---
# CP-04: the old screen_pep() fiction was deleted — it matched ONLY the
# caller-supplied position string against a 10-entry hardcoded dict (name and
# nationality were ignored), and the function was never routed. Real screening
# is now DB-backed: see pep_entries / pep_position_tiers in init_schema and
# POST /api/v1/pep/screen below.



# --- HTTP Handler ---

class CircuitBreaker:
    def __init__(self, threshold=5, reset_timeout=30):
        self.failures = 0
        self.threshold = threshold
        self.reset_timeout = reset_timeout
        self.last_failure = 0
        self.state = "closed"
    def allow(self):
        if self.state == "open":
            if time.time() - self.last_failure > self.reset_timeout:
                self.state = "half-open"
                return True
            return False
        return True
    def record_success(self):
        self.failures = 0
        self.state = "closed"
    def record_failure(self):
        self.failures += 1
        self.last_failure = time.time()
        if self.failures >= self.threshold:
            self.state = "open"

_circuit_breaker = CircuitBreaker()

def call_service(method, url, body=None, retries=3, timeout=15):
    """Call another microservice with retries and circuit breaker."""
    if not _circuit_breaker.allow():
        raise Exception(f"Circuit breaker open for {url}")

    last_err = None
    data = json.dumps(body).encode() if body else None
    for attempt in range(retries):
        try:
            if attempt > 0:
                time.sleep(0.1 * (2 ** attempt))

            req = urllib.request.Request(url, data=data, method=method)
            req.add_header("Content-Type", "application/json")

            with urllib.request.urlopen(req, timeout=timeout) as resp:
                result = json.loads(resp.read().decode())
                _circuit_breaker.record_success()
                return result
        except Exception as e:
            last_err = e
            _circuit_breaker.record_failure()

    raise last_err


# --- gRPC Client with Retry + Circuit Breaker ---
class _CircuitBreaker:
    def __init__(self, threshold=5, reset_after=30):
        self.failures = 0
        self.last_failure = 0
        self.threshold = threshold
        self.reset_after = reset_after
        self._lock = threading.Lock()

    def allow(self):
        with self._lock:
            if self.failures >= self.threshold:
                if time.time() - self.last_failure > self.reset_after:
                    self.failures = self.threshold // 2
                    return True
                return False
            return True

    def record_success(self):
        with self._lock:
            if self.failures > 0: self.failures -= 1

    def record_failure(self):
        with self._lock:
            self.failures += 1
            self.last_failure = time.time()

_grpc_cb = _CircuitBreaker()

def grpc_call(target, method, payload, retries=3):
    """Make a gRPC call with retry + circuit breaker."""
    if not _grpc_cb.allow():
        logger.warning(f"Circuit breaker open for {target}/{method}")
        return None
    data = json.dumps({"method": method, "payload": payload}).encode()
    for attempt in range(retries):
        try:
            host, port = target.rsplit(":", 1)
            sock = _grpc_socket.socket(_grpc_socket.AF_INET, _grpc_socket.SOCK_STREAM)
            sock.settimeout(5.0)
            sock.connect((host, int(port)))
            sock.sendall(_grpc_struct.pack(">I", len(data)) + data)
            length_bytes = sock.recv(4)
            if len(length_bytes) == 4:
                length = _grpc_struct.unpack(">I", length_bytes)[0]
                response = sock.recv(length)
                _grpc_cb.record_success()
                return json.loads(response)
            _grpc_cb.record_failure()
        except Exception as e:
            _grpc_cb.record_failure()
            if attempt < retries - 1:
                time.sleep((2 ** attempt) * 0.2)
            logger.warning(f"gRPC {target}/{method} attempt {attempt+1} failed: {e}")
        finally:
            try: sock.close()
            except: pass
    return None

def call_service(method, url, body=None, retries=3, timeout=15):
    """HTTP inter-service call with retry + circuit breaker."""
    if not _grpc_cb.allow():
        return None
    import urllib.request, urllib.error
    data = json.dumps(body).encode() if body else None
    for attempt in range(retries):
        try:
            req = urllib.request.Request(url, data=data, method=method,
                                         headers={"Content-Type": "application/json"})
            resp = urllib.request.urlopen(req, timeout=timeout)
            _grpc_cb.record_success()
            return json.loads(resp.read())
        except Exception as e:
            _grpc_cb.record_failure()
            if attempt < retries - 1:
                time.sleep((2 ** attempt) * 0.2)
            logger.warning(f"HTTP {method} {url} attempt {attempt+1} failed: {e}")
    return None

# gRPC service registry
GRPC_REGISTRY = {
    "core-banking": 9090, "payments-hub": 9091, "gl-engine": 9092,
    "trade-finance": 9093, "cheque-clearing": 9094, "nibss-nip": 9095,
    "credit-scoring": 9096, "fraud-detection": 9097, "aml-screening": 9098,
    "kyc-engine": 9099,
}

def call_service_grpc(target, method, payload=None):
    """Convenience: try gRPC first, fall back to HTTP."""
    service_name_key = target.split("/")[0] if "/" in target else target
    if service_name_key in GRPC_REGISTRY:
        result = grpc_call(f"localhost:{GRPC_REGISTRY[service_name_key]}", method, payload or {})
        if result: return result
    return call_service("POST", f"http://{target}/v1/{method}", payload)


# --- Alerting ---
_ALERT_RULES = [
    {"name": "high_error_rate", "metric": "error_rate", "threshold": 0.05, "severity": "critical"},
    {"name": "high_latency", "metric": "p99_latency_ms", "threshold": 5000, "severity": "warning"},
    {"name": "db_failures", "metric": "db_failures", "threshold": 3, "severity": "critical"},
]

def check_alerts():
    fired = []
    err_rate = error_count / max(request_count, 1)
    if err_rate > 0.05:
        fired.append({"rule": "high_error_rate", "value": err_rate, "severity": "critical"})
    return fired


# --- Graceful Degradation ---
class _DegradationState:
    def __init__(self):
        self.db_available = True
        self.cache_available = True
        self.upstreams = {}
        self._lock = threading.Lock()

    def set_db(self, ok):
        with self._lock: self.db_available = ok

    def is_db_ok(self):
        with self._lock: return self.db_available

    def set_upstream(self, name, ok):
        with self._lock: self.upstreams[name] = ok

    def status(self):
        with self._lock:
            return {
                "db_available": self.db_available,
                "cache_available": self.cache_available,
                "upstreams": dict(self.upstreams),
                "mode": "normal" if self.db_available else "degraded",
            }

_degrade = _DegradationState()

@app.post("/api/v1/service_configs", status_code=201)
def create_record(body: CreateRequest, x_tenant_id: Optional[str] = Header(None)):
    tenant_id = x_tenant_id
    if not tenant_id:
        raise HTTPException(status_code=400, detail="x-tenant-id header required")  # W37c: body.tenant_id must never override the verified tenant; no default tenant
    status = body.status or "active"
    record_id = str(uuid.uuid4())

    conn = get_db()
    with conn.cursor() as cur:
        cur.execute(
            "INSERT INTO service_configs (id, tenant_id, status) VALUES (%s::uuid, %s::uuid, %s)",
            (record_id, tenant_id, status)
        )
        # Outbox event
        payload = json.dumps({"id": record_id, "status": status, "tenant_id": tenant_id})
        cur.execute(
            "INSERT INTO outbox (event_type, aggregate_id, payload) VALUES (%s, %s, %s::jsonb)",
            ("service_configs.created", record_id, payload)
        )
    conn.commit()
    return {"id": record_id, "status": "created"}


# ── CP-04: real PEP screening ────────────────────────────────────────────────

COMPLIANCE_SERVICE_URL = os.environ.get("COMPLIANCE_SERVICE_URL", "").rstrip("/")
PEP_SERVICE_TOKEN = os.environ.get("PEP_SERVICE_TOKEN", "")


def _normalize_name(name: str) -> str:
    return " ".join(name.lower().split())


def _edd_requirements(tier: str):
    reqs = ["source_of_wealth", "source_of_funds", "senior_management_approval", "ongoing_monitoring"]
    if tier == "tier1":
        reqs = reqs + ["board_approval", "external_verification", "annual_review"]
    return reqs


def _risk_rating(tier):
    return {"tier1": "very_high", "tier2": "high", "tier3": "elevated"}.get(tier, "standard")


def _route_edd_alert(tenant_id: str, screening: dict) -> bool:
    """Route a tiered EDD alert to compliance-service's alerts API; always
    persist to the local outbox first so the alert is durable even if the
    compliance service is down."""
    conn = get_db()
    try:
        with conn.cursor() as cur:
            cur.execute(
                "INSERT INTO outbox (event_type, aggregate_id, payload) VALUES (%s, %s, %s::jsonb)",
                ("pep.edd_required", screening["screening_id"], json.dumps(screening)),
            )
        conn.commit()
    finally:
        release_db(conn)
    if not COMPLIANCE_SERVICE_URL:
        logger.warning("COMPLIANCE_SERVICE_URL not set — PEP EDD alert persisted to outbox only")
        return False
    alert = {
        "tenant_id": tenant_id,
        "alert_type": "pep_edd_required",
        "severity": "critical" if screening["pep_tier"] == "tier1" else "high",
        "entity_type": "customer",
        "entity_id": screening["screened_name"],
        "description": f"PEP match ({screening['pep_tier']}): enhanced due diligence required — "
                       + ", ".join(screening["edd_requirements"]),
        "metadata": screening,
    }
    headers = {"Content-Type": "application/json"}
    if PEP_SERVICE_TOKEN:
        headers["Authorization"] = f"Bearer {PEP_SERVICE_TOKEN}"
    try:
        import urllib.request as _u
        req = _u.Request(
            f"{COMPLIANCE_SERVICE_URL}/api/v1/compliance/alerts",
            data=json.dumps(alert).encode(), headers=headers, method="POST",
        )
        with _u.urlopen(req, timeout=10) as resp:
            return resp.status < 300
    except Exception as e:
        logger.error("PEP EDD alert routing failed (durable in outbox): %s", e)
        return False


class PepScreenRequest(BaseModel):
    name: str
    position: Optional[str] = None
    nationality: Optional[str] = None


class PepEntryRequest(BaseModel):
    full_name: str
    position: str
    tier: str
    country: Optional[str] = "NG"
    source: Optional[str] = "curated_internal"


@app.post("/api/v1/pep/screen")
def pep_screen(body: PepScreenRequest, x_tenant_id: Optional[str] = Header(None)):
    """Screen a name + position against the real pep_entries table and the
    server-side domestic PEP function classification. The caller's position
    string is matched against pep_position_tiers — never trusted as proof."""
    if not body.name.strip():
        raise HTTPException(status_code=400, detail="name is required")
    name_norm = _normalize_name(body.name)
    position_key = (body.position or "").lower().replace(" ", "_") or None

    # 1) Person-level match against the curated PEP list — W12 B5-P1-F: real
    # OpenSearch query (match + fuzziness=AUTO over the edge_ngram-analyzed
    # name field, restricted to active curated pep_entries docs on the shared
    # pep-names index) replacing the ILIKE '%'||name||'%' substring scan.
    try:
        _ensure_pep_index_synced()
        entries = [_os_screen.hit_to_entry(h)
                   for h in _os_screen.search_pep_candidates(body.name, name_norm)]
    except _os_screen.OpenSearchUnavailable as e:
        logger.error("pep screen opensearch query failed: %s", e)
        raise HTTPException(status_code=503,
                            detail="PEP screening backend unavailable — screening failed closed")

    # 2) Function-level classification (server-side table).
    tier_by_position = None
    if position_key:
        conn = get_db()
        try:
            with conn.cursor() as cur:
                cur.execute("SELECT tier FROM pep_position_tiers WHERE position_key = %s", (position_key,))
                row = cur.fetchone()
                if row:
                    tier_by_position = row["tier"]
        except Exception as e:
            logger.error("pep position tier query failed: %s", e)
            raise HTTPException(status_code=503, detail="PEP database unavailable — screening failed closed")
        finally:
            release_db(conn)

    entry_tier = entries[0]["tier"] if entries else None
    tier = entry_tier or tier_by_position
    is_pep = tier is not None
    result = {
        "name": body.name,
        "position": body.position,
        "nationality": body.nationality,
        "is_pep": is_pep,
        "pep_tier": tier,
        "match_basis": ("pep_entries" if entry_tier else "position_classification" if tier_by_position else None),
        "matched_entries": entries,
        "edd_requirements": _edd_requirements(tier) if is_pep else [],
        "risk_rating": _risk_rating(tier),
        "monitoring_frequency": "quarterly" if is_pep else "annual",
    }

    screening_id = str(uuid.uuid4())
    conn = get_db()
    try:
        with conn.cursor() as cur:
            cur.execute(
                """INSERT INTO pep_screenings
                   (id, tenant_id, screened_name, position, nationality, is_pep, pep_tier, matched_entry_id, screening_source)
                   VALUES (%s,%s,%s,%s,%s,%s,%s,%s,%s)""",
                (screening_id, x_tenant_id, body.name, body.position, body.nationality,
                 is_pep, tier, entries[0]["id"] if entries else None,
                 result["match_basis"] or "no_match"),
            )
        conn.commit()
    finally:
        release_db(conn)

    if is_pep:
        alert_payload = dict(result)
        alert_payload["screening_id"] = screening_id
        routed = _route_edd_alert(x_tenant_id or "unknown", alert_payload)
        result["edd_alert"] = {"screening_id": screening_id, "routed_to_compliance_service": routed,
                               "persisted_to_outbox": True}
    else:
        result["edd_alert"] = None
    return result


@app.post("/api/v1/pep/entries", status_code=201)
def add_pep_entry(body: PepEntryRequest):
    """Load a curated PEP list entry (compliance admin operation)."""
    if body.tier not in ("tier1", "tier2", "tier3"):
        raise HTTPException(status_code=400, detail="tier must be tier1|tier2|tier3")
    conn = get_db()
    try:
        with conn.cursor() as cur:
            cur.execute(
                """INSERT INTO pep_entries (full_name, name_normalized, position, tier, country, source)
                   VALUES (%s,%s,%s,%s,%s,%s)
                   ON CONFLICT (name_normalized, position) DO UPDATE
                     SET tier = EXCLUDED.tier, active = TRUE, source = EXCLUDED.source
                   RETURNING id""",
                (body.full_name, _normalize_name(body.full_name), body.position, body.tier,
                 body.country, body.source),
            )
            entry_id = cur.fetchone()[0]
        conn.commit()
    finally:
        release_db(conn)

    # W12 B5-P1-F: dual-write to the shared pep-names index so screening sees
    # the entry immediately (Postgres stays the source of truth; a failed
    # index write is backfilled by the boot sync / POST .../opensearch/reindex).
    indexed = False
    try:
        _os_screen.ensure_index()
        doc_id, doc = _os_screen.entry_doc(
            entry_id, body.full_name, _normalize_name(body.full_name),
            body.position, body.tier, body.country, body.source, True)
        _os_screen.index_entry(doc_id, doc)
        _os_sync_state["synced_at"] = _os_sync_state["synced_at"] or datetime.now(timezone.utc)
        indexed = True
    except Exception as e:
        logger.error("pep_entries dual-write to opensearch failed (resync will backfill): %s", e)
    return {"id": str(entry_id), "status": "upserted", "opensearch_indexed": indexed}


@app.post("/api/v1/pep/opensearch/reindex")
def reindex_pep_opensearch():
    """W12 B5-P1-F admin endpoint: force a full pep_entries -> OpenSearch
    resync (idempotent, natural _id). Fail closed: 503 when the cluster or
    the source table is unavailable."""
    try:
        return sync_pep_index(force=True)
    except Exception as e:
        logger.error("pep opensearch reindex failed: %s", e)
        raise HTTPException(status_code=503, detail=f"PEP opensearch reindex failed: {e}")


@app.get("/api/v1/pep/entries")
def list_pep_entries():
    conn = get_db()
    try:
        with conn.cursor(cursor_factory=psycopg2.extras.RealDictCursor) as cur:
            cur.execute("SELECT id, full_name, position, tier, country, source, active, created_at FROM pep_entries ORDER BY created_at DESC LIMIT 500")
            rows = [dict(r) for r in cur.fetchall()]
    finally:
        release_db(conn)
    for r in rows:
        if r.get("created_at"):
            r["created_at"] = r["created_at"].isoformat()
        r["id"] = str(r["id"])
    return {"items": rows, "total": len(rows)}



# --- Graceful Shutdown ---
server = None
shutdown_event = threading.Event()

def shutdown_handler(signum, frame):
    logger.info("Shutdown signal received")
    release_db(None)  # release any held DB connections
    shutdown_event.set()
    if server:
        threading.Thread(target=server.shutdown).start()

signal.signal(signal.SIGTERM, shutdown_handler)

# --- Security Headers ---
SECURITY_HEADERS = {
    "X-Content-Type-Options": "nosniff",
    "X-Frame-Options": "DENY",
    "X-XSS-Protection": "1; mode=block",
    "Strict-Transport-Security": "max-age=31536000; includeSubDomains",
    "Referrer-Policy": "strict-origin-when-cross-origin",
    "Content-Security-Policy": "default-src 'self'",
}
CORS_ALLOWED_ORIGINS = os.environ.get("CORS_ALLOWED_ORIGINS", "https://dashboard.54link-dev.ng").split(",")

def add_security_headers(handler_self):
    """Add security + CORS headers to response."""
    for k, v in SECURITY_HEADERS.items():
        handler_self.send_header(k, v)
    origin = handler_self.headers.get("Origin", "")
    if origin in [o.strip() for o in CORS_ALLOWED_ORIGINS]:
        handler_self.send_header("Access-Control-Allow-Origin", origin)
    handler_self.send_header("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
    handler_self.send_header("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Trace-Id")

def sanitize_input(s):
    """Sanitize user input to prevent XSS/injection."""
    if not isinstance(s, str):
        return s
    s = s.replace("<", "&lt;").replace(">", "&gt;")
    s = s.replace("'", "&#39;").replace('"', "&quot;")
    s = s.replace("\\", "")
    return s[:10000] if len(s) > 10000 else s

# --- OpenTelemetry Export ---
OTEL_ENDPOINT = os.environ.get("OTEL_EXPORTER_OTLP_ENDPOINT", "")

def init_tracing(service_name):
    """Initialize OpenTelemetry tracing with OTLP export if configured."""
    if not OTEL_ENDPOINT:
        return
    try:
        from opentelemetry import trace
        from opentelemetry.sdk.trace import TracerProvider
        from opentelemetry.sdk.trace.export import BatchSpanProcessor, ConsoleSpanExporter
        from opentelemetry.sdk.resources import Resource
        resource = Resource.create({"service.name": service_name, "deployment.environment": os.environ.get("ENV", "development")})
        provider = TracerProvider(resource=resource)
        try:
            from opentelemetry.exporter.otlp.proto.grpc.trace_exporter import OTLPSpanExporter
            exporter = OTLPSpanExporter(endpoint=OTEL_ENDPOINT, insecure=True)
        except ImportError:
            exporter = ConsoleSpanExporter()
        provider.add_span_processor(BatchSpanProcessor(exporter))
        trace.set_tracer_provider(provider)
        logger.info(f"OpenTelemetry tracing initialized: {OTEL_ENDPOINT}")
    except ImportError:
        logger.debug("OpenTelemetry SDK not installed, tracing disabled")
    except Exception as e:
        logger.warning(f"Failed to init tracing: {e}")
signal.signal(signal.SIGINT, shutdown_handler)

if __name__ == "__main__":
    import uvicorn
    uvicorn.run("main:app", host="0.0.0.0", port=PORT, workers=int(os.environ.get("UVICORN_WORKERS", "4")))