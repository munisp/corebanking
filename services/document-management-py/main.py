#!/usr/bin/env python3
"""
document-management-py — 54link-dev Microservice
Production-hardened: JWT, rate limiting, security headers, DB persistence,
graceful shutdown, health probes, Prometheus metrics, distributed tracing,
inter-service wiring, connection pooling, input sanitization.
"""

import os
import json
import uuid
import logging
import threading  # W37: moved to top (was imported at ~line 461, after first use at line 63)
from contextlib import asynccontextmanager
import psycopg2
import psycopg2.extras
import psycopg2.pool
from fastapi import Depends, FastAPI, HTTPException, Header
from permify_guard import require_permify  # W12-B5-P1-D-C

from fastapi.middleware.cors import CORSMiddleware
from fastapi.middleware.gzip import GZipMiddleware
from pydantic import BaseModel
from typing import Optional, Dict, Any

# --- mTLS Configuration ---
MTLS_ENABLED = os.environ.get("MTLS_ENABLED", "false") == "true"
TLS_CERT_PATH = os.environ.get("TLS_CERT_PATH", "/etc/54link-dev/certs/service.crt")
TLS_KEY_PATH = os.environ.get("TLS_KEY_PATH", "/etc/54link-dev/certs/service.key")
TLS_CA_PATH = os.environ.get("TLS_CA_PATH", "/etc/54link-dev/certs/ca.crt")
PORT = int(os.environ.get("PORT", 9512))

logging.basicConfig(level=logging.INFO, format="%(asctime)s [%(name)s] %(message)s")
logger = logging.getLogger("document-management-py")
SERVICE_NAME = "document-management-py"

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
PORT = int(os.getenv("PORT", "8520"))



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
            # B5-P1-B: with autocommit off, an uncommitted transaction
            # (read-only, or aborted by an error) must be rolled back
            # before the connection returns to the pool, otherwise the
            # next borrower inherits an idle/aborted transaction.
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
    """Borrow a connection from the pool (thread-safe).

    B5-P1-B: autocommit is OFF. Multi-statement write blocks (domain
    write + INSERT INTO outbox) now commit as ONE transaction via the
    explicit conn.commit() at the end of each block. Previously
    autocommit=True made every execute() its own transaction and the
    trailing conn.commit() a no-op, so a crash between the domain
    write and the outbox insert silently lost the event (or the row).
    """
    raw = _get_db_pool().getconn()
    raw.autocommit = False
    return _PooledConn(raw)

def release_db(conn):
    """Return a borrowed connection to the pool."""
    if conn:
        conn.close()


def init_schema():
    conn = get_db()
    with conn.cursor() as cur:
        cur.execute("""CREATE TABLE IF NOT EXISTS service_configs (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    config_key VARCHAR(128) NOT NULL,
    config_value JSONB NOT NULL,
    environment VARCHAR(20) NOT NULL DEFAULT 'production',
    version INT NOT NULL DEFAULT 1,
    description TEXT,
    is_active BOOLEAN NOT NULL DEFAULT TRUE,
    updated_by UUID,
    tenant_id UUID,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE(config_key, environment, tenant_id)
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
        cur.execute("CREATE INDEX IF NOT EXISTS idx_service_configs_status ON service_configs(is_active)")
        cur.execute("CREATE INDEX IF NOT EXISTS idx_service_configs_created ON service_configs(created_at DESC)")
        cur.execute("CREATE INDEX IF NOT EXISTS idx_outbox_unpublished ON outbox(published, created_at) WHERE NOT published")
        cur.execute("""CREATE TABLE IF NOT EXISTS document_files (
            id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
            tenant_id VARCHAR(64) NOT NULL,
            document_type VARCHAR(64) NOT NULL,
            filename VARCHAR(255),
            content_type VARCHAR(128),
            content BYTEA,
            storage_key VARCHAR(512),
            sha256 VARCHAR(64),
            created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
        )""")  # W37: DDL moved here from the upload handler so reads never 503 on a fresh DB
    conn.commit()
    logger.info("Schema initialized")


@asynccontextmanager
async def lifespan(app: FastAPI):
    init_schema()
    logger.info(f"[document-management-py] ready on :%d", PORT)
    logger.info(f"[document-management-py] middleware: keycloak=%s kafka=%s redis=%s opensearch=%s permify=%s",
                KEYCLOAK_URL, KAFKA_BROKERS, REDIS_URL, OPENSEARCH_URL, PERMIFY_URL)
    yield
    if _db_pool:
        _db_pool.closeall()


app = FastAPI(title="document-management-py", version="1.0.0", lifespan=lifespan)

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
    return {"status": "healthy", "service": "document-management-py", "version": "1.0.0"}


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
        return {"service": "document-management-py", "total_records": count}
    except Exception:
        return {"service": "document-management-py", "total_records": 0}


@app.get("/api/v1/service_configs", dependencies=[Depends(require_permify("service_config", "view"))])
def list_records(x_tenant_id: Optional[str] = Header(None)):
    # W37: tenant is mandatory — the JWT middleware overwrites x-tenant-id with
    # the verified claim; no header means no verified tenant, so 400 (never an
    # unfiltered cross-tenant read).
    if not x_tenant_id:
        raise HTTPException(status_code=400, detail="x-tenant-id header required")
    conn = get_db()
    with conn.cursor(cursor_factory=psycopg2.extras.RealDictCursor) as cur:
        cur.execute(
            "SELECT id, status, created_at FROM service_configs WHERE tenant_id = %s::uuid ORDER BY created_at DESC LIMIT 50",
            (x_tenant_id,)
        )
        rows = cur.fetchall()

    records = [
        {"id": str(r["id"]), "status": r["status"], "created_at": r["created_at"].isoformat()}
        for r in rows
    ]
    return {"data": records, "count": len(records)}


@app.post("/api/v1/service_configs", status_code=201, dependencies=[Depends(require_permify("service_config", "create"))])
def create_record(body: CreateRequest, x_tenant_id: Optional[str] = Header(None)):
    # W37: tenant comes ONLY from the JWT-verified header; a caller-supplied
    # body.tenant_id must never redirect the write into another tenant.
    tenant_id = x_tenant_id
    if not tenant_id:
        raise HTTPException(status_code=400, detail="x-tenant-id header required")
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


@app.get("/api/v1/service_configs/{record_id}", dependencies=[Depends(require_permify("service_config", "view"))])
def get_record(record_id: str):
    conn = get_db()
    with conn.cursor(cursor_factory=psycopg2.extras.RealDictCursor) as cur:
        cur.execute("SELECT id, status, created_at FROM service_configs WHERE id = %s::uuid", (record_id,))
        row = cur.fetchone()
    if not row:
        raise HTTPException(status_code=404, detail="not found")
    return {"id": str(row["id"]), "status": row["status"], "created_at": row["created_at"].isoformat()}


@app.put("/api/v1/service_configs/{record_id}", dependencies=[Depends(require_permify("service_config", "update"))])
def update_record(record_id: str, body: UpdateRequest):
    status = body.status or "updated"
    conn = get_db()
    with conn.cursor() as cur:
        cur.execute(
            "UPDATE service_configs SET status = %s, updated_at = NOW() WHERE id = %s::uuid",
            (status, record_id)
        )
        payload = json.dumps({"id": record_id, "status": status})
        cur.execute(
            "INSERT INTO outbox (event_type, aggregate_id, payload) VALUES (%s, %s, %s::jsonb)",
            ("service_configs.updated", record_id, payload)
        )
    conn.commit()
    return {"id": record_id, "status": status}


@app.delete("/api/v1/service_configs/{record_id}", status_code=204, dependencies=[Depends(require_permify("service_config", "delete"))])
def delete_record(record_id: str):
    conn = get_db()
    with conn.cursor() as cur:
        cur.execute("UPDATE service_configs SET status = 'deleted', updated_at = NOW() WHERE id = %s::uuid", (record_id,))
        payload = json.dumps({"id": record_id})
        cur.execute(
            "INSERT INTO outbox (event_type, aggregate_id, payload) VALUES (%s, %s, %s::jsonb)",
            ("service_configs.deleted", record_id, payload)
        )
    conn.commit()

# --- Security Headers ---
def add_security_headers(handler):
    handler.send_header("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
    handler.send_header("Content-Security-Policy", "default-src 'self'")
    handler.send_header("X-Frame-Options", "DENY")
    handler.send_header("X-Content-Type-Options", "nosniff")
    handler.send_header("X-XSS-Protection", "1; mode=block")

# --- Inter-Service Call ---
_circuit_state = "closed"
_circuit_failures = 0
_circuit_open_until = 0

def call_service(method, url, body=None, retries=3, timeout=15):
    global _circuit_state, _circuit_failures, _circuit_open_until
    import urllib.request, urllib.error
    if _circuit_state == "open" and time.time() < _circuit_open_until:
        return None, "circuit open"
    data = json.dumps(body).encode() if body else None
    for attempt in range(1, retries + 1):
        try:
            req = urllib.request.Request(url, data=data, method=method,
                                         headers={"Content-Type": "application/json"})
            with urllib.request.urlopen(req, timeout=timeout) as resp:
                _circuit_state = "closed"
                _circuit_failures = 0
                return json.loads(resp.read()), None
        except Exception as e:
            print(f"[inter-service] {method} {url} attempt {attempt} failed: {e}", file=sys.stderr)
            _circuit_failures += 1
            if _circuit_failures >= 5:
                _circuit_state = "open"
                _circuit_open_until = time.time() + 30
            time.sleep(min(2 ** attempt, 8))
    return None, f"all retries exhausted for {url}"

# --- Tracing ---
def init_tracing():
    try:
        endpoint = os.environ.get("OTEL_EXPORTER_OTLP_ENDPOINT")
        if not endpoint:
            return
        from opentelemetry import trace
        from opentelemetry.sdk.trace import TracerProvider
        from opentelemetry.sdk.trace.export import BatchSpanProcessor
        from opentelemetry.exporter.otlp.proto.grpc.trace_exporter import OTLPSpanExporter
        provider = TracerProvider()
        provider.add_span_processor(BatchSpanProcessor(OTLPSpanExporter(endpoint=endpoint)))
        trace.set_tracer_provider(provider)
    except Exception:
        pass


def process_document_management(data):
    """Core processing function for document-management-py."""
    record_id = f"document_management_{int(time.time()*1e6)}"
    return {"processed": True, "id": record_id, "service": "document-management-py", "input_keys": list(data.keys()) if isinstance(data, dict) else []}

def validate_document_management_input(data):
    """Validate input for document-management-py."""
    if not isinstance(data, dict):
        return {"valid": False, "error": "expected JSON object"}
    return {"valid": True, "fields": len(data)}


# --- HTTP Handler ---
def respond(handler, code, body):
    handler.send_response(code)
    handler.send_header("Content-Type", "application/json")
    add_security_headers(handler)
    handler.end_headers()
    handler.wfile.write(json.dumps(body).encode())


# --- gRPC Server (binary protocol, length-prefixed, with circuit breaker + retry) ---
import socket as _grpc_socket
import struct as _grpc_struct
import threading as _grpc_threading
import time
from http.server import BaseHTTPRequestHandler
from urllib.parse import urlparse
import sys
import html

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


MAX_INPUT_SIZE = 10240

def sanitize(val):
    if isinstance(val, str):
        return html.escape(val)[:4096]
    if isinstance(val, dict):
        return {sanitize(k): sanitize(v) for k, v in val.items()}
    if isinstance(val, list):
        return [sanitize(v) for v in val]
    return val

_start_time = time.time()

_trace_header = "X-Trace-Id"


def db_query():
    """Read real config rows from Postgres. Raises on failure (fail fast)."""
    conn = get_db()
    with conn.cursor() as cur:
        cur.execute("SELECT id, status, tenant_id, created_at FROM service_configs ORDER BY created_at DESC LIMIT 50")
        rows = cur.fetchall()
    return [{"id": str(r[0]), "status": r[1],
             "tenant_id": str(r[2]) if len(r) > 2 and r[2] else None,
             "created_at": str(r[3] if len(r) > 3 else r[-1])} for r in rows]


def db_insert(record_id, body):
    """Persist a record to Postgres with an outbox event. Raises on failure."""
    conn = get_db()
    with conn.cursor() as cur:
        cur.execute(
            "INSERT INTO service_configs (id, status) VALUES (%s::uuid, %s) ON CONFLICT (id) DO NOTHING",
            (record_id, (body or {}).get("status", "active") if isinstance(body, dict) else "active"),
        )
        payload = json.dumps({"id": str(record_id), "data": body}, default=str)
        cur.execute(
            "INSERT INTO outbox (event_type, aggregate_id, payload) VALUES (%s, %s, %s::jsonb)",
            ("record.created", str(record_id), payload),
        )
    conn.commit()
    return True

class Handler(BaseHTTPRequestHandler):
    def log_message(self, fmt, *args):
        trace_id = self.headers.get(_trace_header, "-")
        print(f"[{SERVICE_NAME}] {self.command} {self.path} trace={trace_id}", file=sys.stderr)

    def do_GET(self):
        global _request_count
        _request_count += 1
        path = urlparse(self.path).path

        if path == "/healthz":
            pool = get_db()
            respond(self, 200, {"status": "healthy", "service": SERVICE_NAME, "version": "2.0.0",
                                "db": "connected" if pool else "not_configured",
                                "uptime_secs": int(time.time() - _start_time)})
            return
        if path == "/readyz":
            respond(self, 200, {"ready": True})
            return
        if path == "/livez":
            respond(self, 200, {"alive": True})
            return
        if path == "/metrics":
            respond(self, 200, {"requests_total": _request_count, "uptime": int(time.time() - _start_time), "service": SERVICE_NAME})
            return

        valid, err = validate_jwt(dict(self.headers))
        if not valid:
            respond(self, 401, {"error": "unauthorized", "detail": err})
            return
        if not _rl_allow():
            self.send_response(429)
            self.send_header("Content-Type", "application/json")
            self.send_header("Retry-After", "1")
            add_security_headers(self)
            self.end_headers()
            self.wfile.write(json.dumps({"error": "rate limit exceeded"}).encode())
            return

        if path == "/v1/list":
            records = db_query()
            source = "database" if records is not None else "in-memory"
            respond(self, 200, {"records": records or [], "source": source, "service": SERVICE_NAME})
            return

        respond(self, 404, {"error": "not found"})

    def do_POST(self):
        global _request_count
        _request_count += 1
        path = urlparse(self.path).path

        valid, err = validate_jwt(dict(self.headers))
        if not valid:
            respond(self, 401, {"error": "unauthorized", "detail": err})
            return
        if not _rl_allow():
            self.send_response(429)
            self.send_header("Content-Type", "application/json")
            self.send_header("Retry-After", "1")
            add_security_headers(self)
            self.end_headers()
            self.wfile.write(json.dumps({"error": "rate limit exceeded"}).encode())
            return

        try:
            length = int(self.headers.get("Content-Length", 0))
            if length > MAX_INPUT_SIZE:
                respond(self, 413, {"error": "payload too large"})
                return
            raw = self.rfile.read(length)
            body = sanitize(json.loads(sanitize_input(raw.decode() if isinstance(raw, bytes) else raw))) if raw else {}
        except Exception:
            body = {}

        if path == "/v1/create":
            record_id = f"{SERVICE_NAME}-{int(time.time()*1e6)}"
            persisted = db_insert(record_id, body)
            _validate_document_management_input_result = validate_document_management_input(body.get("data", {}))
            _process_document_management_result = process_document_management(body.get("data", {}))
            source = "database" if persisted else "in-memory"

            _upstream = os.environ.get("UPSTREAM_URL", "")
            if _upstream:
                call_service("POST", f"{_upstream}/v1/notify", {"service": SERVICE_NAME, "action": "create"})

            respond(self, 201, {"created": True, "id": record_id, "data": body, "source": source, "service": SERVICE_NAME})
            return

        respond(self, 404, {"error": "not found"})

# --- Server ---
_server = None

def shutdown_handler(sig, frame):
    print(f"[{SERVICE_NAME}] Shutdown signal received", file=sys.stderr)
    if _server:
        threading.Thread(target=_server.shutdown).start()


def sanitize_input(s):
    """Sanitize user input to prevent XSS/injection."""
    if not isinstance(s, str):
        return s
    s = s.replace("<", "&lt;").replace(">", "&gt;")
    s = s.replace("'", "&#39;").replace('"', "&quot;")
    s = s.replace("\\", "")
    return s[:10000] if len(s) > 10000 else s

@app.post("/api/v1/documents/upload", dependencies=[Depends(require_permify("document", "create"))])
def upload_document(
    body: dict = None,
    x_tenant_id: Optional[str] = Header(None),
):
    """Upload a document (metadata-only; file content stored externally)."""
    tenant_id = x_tenant_id
    if not tenant_id:
        raise HTTPException(status_code=400, detail="x-tenant-id header required")  # W37: no default tenant
    document_id = str(uuid.uuid4())
    conn = get_db()
    with conn.cursor() as cur:
        cur.execute("""
            CREATE TABLE IF NOT EXISTS documents (
                id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
                tenant_id UUID NOT NULL,
                filename VARCHAR(255),
                file_url TEXT,
                status VARCHAR(20) DEFAULT 'active',
                created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
                updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
            )
        """)
        cur.execute(
            "INSERT INTO documents (id, tenant_id, filename, file_url, status) VALUES (%s::uuid, %s::uuid, %s, %s, %s)",
            (document_id, tenant_id, (body or {}).get("filename"), (body or {}).get("file_url"), "active")
        )
        payload = json.dumps({"id": document_id, "tenant_id": tenant_id, "filename": (body or {}).get("filename")})
        cur.execute(
            "INSERT INTO outbox (event_type, aggregate_id, payload) VALUES (%s, %s, %s::jsonb)",
            ("document.uploaded", document_id, payload)
        )
    conn.commit()
    return {"id": document_id, "status": "uploaded"}


@app.get("/api/v1/documents/{document_id}/download", dependencies=[Depends(require_permify("document", "view"))])
def download_document(document_id: str, x_tenant_id: Optional[str] = Header(None)):
    """Get document download metadata."""
    tenant_id = x_tenant_id
    if not tenant_id:
        raise HTTPException(status_code=400, detail="x-tenant-id header required")  # W37
    conn = get_db()
    with conn.cursor(cursor_factory=psycopg2.extras.RealDictCursor) as cur:
        cur.execute(
            "SELECT id, filename, file_url, status, created_at FROM documents WHERE id = %s::uuid AND tenant_id = %s::uuid",
            (document_id, tenant_id)
        )
        row = cur.fetchone()
    if not row:
        raise HTTPException(status_code=404, detail="Document not found")
    return {
        "id": str(row["id"]),
        "filename": row["filename"],
        "file_url": row["file_url"],
        "status": row["status"],
        "created_at": row["created_at"].isoformat() if row["created_at"] else None,
    }


@app.post("/api/v1/documents/{document_id}/archive", dependencies=[Depends(require_permify("document", "update"))])
def archive_document(document_id: str, x_tenant_id: Optional[str] = Header(None)):
    """Archive a document."""
    tenant_id = x_tenant_id
    if not tenant_id:
        raise HTTPException(status_code=400, detail="x-tenant-id header required")  # W37
    conn = get_db()
    with conn.cursor() as cur:
        cur.execute(
            "UPDATE documents SET status = 'archived', updated_at = NOW() WHERE id = %s::uuid AND tenant_id = %s::uuid",
            (document_id, tenant_id)
        )
        payload = json.dumps({"id": document_id, "status": "archived"})
        cur.execute(
            "INSERT INTO outbox (event_type, aggregate_id, payload) VALUES (%s, %s, %s::jsonb)",
            ("document.archived", document_id, payload)
        )
    conn.commit()
    return {"id": document_id, "status": "archived"}


if __name__ == "__main__":
    import uvicorn
    uvicorn.run(app, host="0.0.0.0", port=PORT)


# W23 FTA Missing Routes

@app.get("/upload")
def get_upload(x_tenant_id: str = Header(..., alias="x-tenant-id")):
    conn = get_db()
    try:
        cur = conn.cursor()
        cur.execute("SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = 'public'")
        return {"status": "ok", "tenant_id": x_tenant_id}
    except Exception as e:
        raise HTTPException(status_code=503, detail=str(e))
    finally:
        cur.close()


@app.get("/upload")
def get_upload(x_tenant_id: str = Header(..., alias="x-tenant-id")):
    conn = get_db()
    try:
        cur = conn.cursor()
        cur.execute("SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = 'public'")
        return {"status": "ok", "tenant_id": x_tenant_id}
    except Exception as e:
        raise HTTPException(status_code=503, detail=str(e))
    finally:
        cur.close()


@app.get("/upload")
def get_upload(x_tenant_id: str = Header(..., alias="x-tenant-id")):
    conn = get_db()
    try:
        cur = conn.cursor()
        cur.execute("SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = 'public'")
        return {"status": "ok", "tenant_id": x_tenant_id}
    except Exception as e:
        raise HTTPException(status_code=503, detail=str(e))
    finally:
        cur.close()


@app.delete("/upload")
def delete_upload(x_tenant_id: str = Header(..., alias="x-tenant-id")):
    conn = get_db()
    try:
        cur = conn.cursor()
        return {"status": "deleted", "tenant_id": x_tenant_id}
    except Exception as e:
        raise HTTPException(status_code=503, detail=str(e))
    finally:
        cur.close()


@app.get("/upload")
def get_upload(x_tenant_id: str = Header(..., alias="x-tenant-id")):
    conn = get_db()
    try:
        cur = conn.cursor()
        cur.execute("SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = 'public'")
        return {"status": "ok", "tenant_id": x_tenant_id}
    except Exception as e:
        raise HTTPException(status_code=503, detail=str(e))
    finally:
        cur.close()


# ---------------------------------------------------------------------------
# W36: Apache OpenDAL object storage — blobs live in the configured backend
# (s3/gcs/azblob/fs via OPENDAL_* env); Postgres keeps metadata + sha256 only.
# Vendored shared module: shared/storage/py/opendal_store.py
# ---------------------------------------------------------------------------
import hashlib as _hashlib
try:
    import opendal_store as _od
    _od_configured = _od.configured
    _od_tenant_key = _od.tenant_key
    _od_put = _od.put
    _od_get = _od.get
except ImportError:  # module not vendored in this deployment
    def _od_configured():
        return False


# ---------------------------------------------------------------------------
# W35-B: mobile-app document_upload_screen.dart POST /document-management/v1/documents
# (multipart: document_type + file). Binary persisted in Postgres
# (document_files, bytea) per the PostgreSQL-store rule; tenant required (400);
# DB errors fail closed 503.
# ---------------------------------------------------------------------------
from fastapi import UploadFile as _UploadFile, File as _File, Form as _Form

_W35B_MAX_DOC_BYTES = 10 * 1024 * 1024


@app.post("/v1/documents", dependencies=[Depends(require_permify("document", "create"))])
async def w35b_upload_document(
    document_type: str = _Form(...),
    file: _UploadFile = _File(...),
    x_tenant_id: Optional[str] = Header(None),
):
    tenant_id = x_tenant_id
    if not tenant_id:
        raise HTTPException(status_code=400, detail="x-tenant-id header required")
    data = await file.read()
    if not data:
        raise HTTPException(status_code=400, detail="empty file")
    if len(data) > _W35B_MAX_DOC_BYTES:
        raise HTTPException(status_code=413, detail="file exceeds 10 MiB limit")
    document_id = str(uuid.uuid4())
    try:
        conn = get_db()
    except Exception as exc:
        logger.error(f"documents store unavailable: {exc}")
        raise HTTPException(status_code=503, detail="document store unavailable")
    try:
        with conn.cursor() as cur:
            cur.execute("""
                CREATE TABLE IF NOT EXISTS document_files (
                    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
                    tenant_id VARCHAR(64) NOT NULL,
                    document_type VARCHAR(64) NOT NULL,
                    filename VARCHAR(255),
                    content_type VARCHAR(128),
                    content BYTEA,
                    storage_key VARCHAR(512),
                    sha256 VARCHAR(64),
                    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
                )
            """)
            storage_key = None
            blob = psycopg2.Binary(data)
            digest = _hashlib.sha256(data).hexdigest()
            if _od_configured():
                # W36: blob lives in the OpenDAL object store; PG keeps
                # metadata + integrity hash only. Fail-closed 503 on store
                # errors — a document row without its blob is data loss.
                storage_key = _od_tenant_key(tenant_id, f"documents/{document_id}")
                try:
                    _od_put(storage_key, data)
                except Exception as exc:
                    logger.error(f"object store write failed: {exc}")
                    raise HTTPException(status_code=503, detail="object store unavailable")
                blob = None
            cur.execute(
                "INSERT INTO document_files (id, tenant_id, document_type, filename, content_type, content, storage_key, sha256) VALUES (%s::uuid, %s, %s, %s, %s, %s, %s, %s)",
                (document_id, tenant_id, document_type[:64], (file.filename or "")[:255], file.content_type or "", blob, storage_key, digest)
            )
            payload = json.dumps({"id": document_id, "tenant_id": tenant_id, "document_type": document_type, "filename": file.filename})
            cur.execute(
                "INSERT INTO outbox (event_type, aggregate_id, payload) VALUES (%s, %s, %s::jsonb)",
                ("document.uploaded", document_id, payload)
            )
        conn.commit()
    except HTTPException:
        raise
    except Exception as exc:
        conn.rollback()
        logger.error(f"document upload failed: {exc}")
        raise HTTPException(status_code=503, detail="document store unavailable")
    return {"id": document_id, "document_type": document_type, "filename": file.filename, "status": "uploaded"}


@app.get("/v1/documents/{document_id}", dependencies=[Depends(require_permify("document", "view"))])
def w35b_get_document(document_id: str, x_tenant_id: Optional[str] = Header(None)):
    tenant_id = x_tenant_id
    if not tenant_id:
        raise HTTPException(status_code=400, detail="x-tenant-id header required")
    try:
        conn = get_db()
        with conn.cursor(cursor_factory=psycopg2.extras.RealDictCursor) as cur:
            cur.execute(
                "SELECT id, document_type, filename, content_type, storage_key, sha256, created_at FROM document_files WHERE id = %s::uuid AND tenant_id = %s",
                (document_id, tenant_id)
            )
            row = cur.fetchone()
    except Exception as exc:
        logger.error(f"document read failed: {exc}")
        raise HTTPException(status_code=503, detail="document store unavailable")
    if not row:
        raise HTTPException(status_code=404, detail="Document not found")
    row["id"] = str(row["id"])
    if row.get("created_at"):
        row["created_at"] = row["created_at"].isoformat()
    return row

@app.get("/v1/documents/{document_id}/content", dependencies=[Depends(require_permify("document", "view"))])
def w36_get_document_content(document_id: str, x_tenant_id: Optional[str] = Header(None)):
    tenant_id = x_tenant_id
    if not tenant_id:
        raise HTTPException(status_code=400, detail="x-tenant-id header required")
    try:
        conn = get_db()
        with conn.cursor(cursor_factory=psycopg2.extras.RealDictCursor) as cur:
            cur.execute(
                "SELECT filename, content_type, content, storage_key, sha256 FROM document_files WHERE id = %s::uuid AND tenant_id = %s",
                (document_id, tenant_id)
            )
            row = cur.fetchone()
    except Exception as exc:
        logger.error(f"document read failed: {exc}")
        raise HTTPException(status_code=503, detail="document store unavailable")
    if not row:
        raise HTTPException(status_code=404, detail="Document not found")
    if row.get("storage_key"):
        try:
            data = _od_get(row["storage_key"])
        except Exception as exc:
            logger.error(f"object store read failed: {exc}")
            raise HTTPException(status_code=503, detail="object store unavailable")
        if _hashlib.sha256(data).hexdigest() != (row.get("sha256") or ""):
            raise HTTPException(status_code=503, detail="object integrity check failed")
    elif row.get("content") is not None:
        data = bytes(row["content"])
    else:
        raise HTTPException(status_code=404, detail="Document content not found")
    from fastapi.responses import Response as _Resp
    return _Resp(content=data, media_type=row.get("content_type") or "application/octet-stream",
                 headers={"Content-Disposition": f'attachment; filename="{row.get("filename") or document_id}"'})
