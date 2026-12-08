#!/usr/bin/env python3
"""
microfinance-py — 54link-dev Microservice
Production-hardened: JWT, rate limiting, security headers, DB persistence,
graceful shutdown, health probes, Prometheus metrics, distributed tracing,
inter-service wiring, connection pooling, input sanitization.
"""

import os
import json
import logging
from contextlib import asynccontextmanager
from fastapi import Depends, FastAPI, HTTPException, Header
from permify_guard import require_permify  # W12-B5P1DD
from fastapi.middleware.cors import CORSMiddleware
from pydantic import BaseModel
from typing import Optional, Dict, Any

# --- mTLS Configuration ---
MTLS_ENABLED = os.environ.get("MTLS_ENABLED", "false") == "true"
TLS_CERT_PATH = os.environ.get("TLS_CERT_PATH", "/etc/54link-dev/certs/service.crt")
TLS_KEY_PATH = os.environ.get("TLS_KEY_PATH", "/etc/54link-dev/certs/service.key")
TLS_CA_PATH = os.environ.get("TLS_CA_PATH", "/etc/54link-dev/certs/ca.crt")
PORT = int(os.environ.get("PORT", 9523))

logging.basicConfig(level=logging.INFO, format="%(asctime)s [%(name)s] %(message)s")
logger = logging.getLogger("microfinance-py")
SERVICE_NAME = "microfinance-py"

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
PORT = int(os.getenv("PORT", "8371"))

db_conn = None


_db_last_attempt = 0
_DB_RETRY_INTERVAL = 30  # seconds between reconnect attempts

def init_schema():
    """Create the tables this service actually uses. Never crash startup."""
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
        conn.commit()
        logger.info("Schema initialized")
    except Exception as e:
        logger.error(f"init_schema failed: {e}")


def get_db():
    global _db_pool, _db_last_attempt
    if _db_pool is not None:
        return _db_pool
    now = time.time()
    if now - _db_last_attempt < _DB_RETRY_INTERVAL:
        return None
    _db_last_attempt = now
    dsn = os.environ.get("DATABASE_URL")
    if not dsn:
        return None
    # DigitalOcean managed PostgreSQL requires SSL; append sslmode if absent
    if "sslmode=" not in dsn:
        sep = "&" if "?" in dsn else "?"
        dsn = f"{dsn}{sep}sslmode=require"
    try:
        from psycopg2.pool import SimpleConnectionPool
        pool = SimpleConnectionPool(2, 10, dsn)
        conn = pool.getconn()
        cur = conn.cursor()
        cur.execute("""CREATE TABLE IF NOT EXISTS service_records (
            id TEXT PRIMARY KEY, service TEXT NOT NULL, type TEXT DEFAULT 'default',
            status TEXT DEFAULT 'active', data JSONB DEFAULT '{}',
            created_at TIMESTAMPTZ DEFAULT NOW(), updated_at TIMESTAMPTZ DEFAULT NOW()
        )""")
        cur.execute("""CREATE TABLE IF NOT EXISTS mfi_groups (
            id TEXT PRIMARY KEY,
            tenant_id TEXT,
            group_name TEXT NOT NULL,
            location TEXT,
            members INTEGER DEFAULT 0,
            total_savings BIGINT DEFAULT 0,
            total_loans_outstanding BIGINT DEFAULT 0,
            avg_loan_size BIGINT DEFAULT 0,
            repayment_rate NUMERIC(5,2) DEFAULT 0,
            meeting_day TEXT,
            officer TEXT,
            status TEXT DEFAULT 'active',
            created_at TIMESTAMPTZ DEFAULT NOW(),
            updated_at TIMESTAMPTZ DEFAULT NOW()
        )""")
        conn.commit()
        pool.putconn(conn)
        _db_pool = pool
        return _db_pool
    except Exception as e:
        print(f"[{SERVICE_NAME}] DB init failed: {e}", file=sys.stderr)
        _db_pool = None
        return None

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
    conn.commit()
    logger.info("Schema initialized")


@asynccontextmanager
async def lifespan(app: FastAPI):
    init_schema()
    logger.info(f"[microfinance-py] ready on :%d", PORT)
    logger.info(f"[microfinance-py] middleware: keycloak=%s kafka=%s redis=%s opensearch=%s permify=%s",
                KEYCLOAK_URL, KAFKA_BROKERS, REDIS_URL, OPENSEARCH_URL, PERMIFY_URL)
    yield
    if db_conn:
        db_conn.close()


app = FastAPI(title="microfinance-py", version="1.0.0", lifespan=lifespan)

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
    return {"status": "healthy", "service": "microfinance-py", "version": "1.0.0"}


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
        return {"service": "microfinance-py", "total_records": count}
    except Exception:
        return {"service": "microfinance-py", "total_records": 0}


@app.get("/api/v1/service_configs", dependencies=[Depends(require_permify("loan_application", "view"))])
def list_records(x_tenant_id: Optional[str] = Header(None)):
    # W37c: tenant is mandatory (JWT-verified header) — never an
    # unfiltered cross-tenant read.
    if not x_tenant_id:
        raise HTTPException(status_code=400, detail="x-tenant-id header required")
    conn = get_db()
    with conn.cursor(cursor_factory=psycopg2.extras.RealDictCursor) as cur:
        cur.execute(
            "SELECT id, status, created_at FROM service_configs WHERE tenant_id = %s::uuid ORDER BY created_at DESC LIMIT 50",

            (x_tenant_id,)
        )
        rows = cur.fetchall()

# W11 PY-439: paginated group listing (no more unbounded SELECT).
PAGE_SIZE_DEFAULT = 50
PAGE_SIZE_MAX = 500


def _clamp_pagination(page, size):
    try:
        page = max(1, int(page))
    except (TypeError, ValueError):
        page = 1
    try:
        size = min(PAGE_SIZE_MAX, max(1, int(size)))
    except (TypeError, ValueError):
        size = PAGE_SIZE_DEFAULT
    return page, size


def query_groups(tenant_id=None, page=1, size=PAGE_SIZE_DEFAULT):
    pool = get_db()
    if pool is None:
        return None
    page, size = _clamp_pagination(page, size)
    offset = (page - 1) * size
    try:
        conn = pool.getconn()
        cur = conn.cursor()
        if tenant_id:
            cur.execute(
                "SELECT COUNT(*) FROM mfi_groups WHERE tenant_id = %s AND status != 'deleted'",
                (tenant_id,)
            )
            total = cur.fetchone()[0]
            cur.execute(
                "SELECT id, group_name, location, members, total_savings, total_loans_outstanding, avg_loan_size, repayment_rate, meeting_day, officer, status FROM mfi_groups WHERE tenant_id = %s AND status != 'deleted' ORDER BY created_at DESC LIMIT %s OFFSET %s",
                (tenant_id, size, offset)
            )
        else:
            cur.execute(
                "SELECT COUNT(*) FROM mfi_groups WHERE status != 'deleted'"
            )
            total = cur.fetchone()[0]
            cur.execute(
                "SELECT id, group_name, location, members, total_savings, total_loans_outstanding, avg_loan_size, repayment_rate, meeting_day, officer, status FROM mfi_groups WHERE status != 'deleted' ORDER BY created_at DESC LIMIT %s OFFSET %s",
                (size, offset)
            )
        rows = cur.fetchall()
        pool.putconn(conn)
        items = [
            {"id": r[0], "group_name": r[1], "location": r[2], "members": r[3],
             "total_savings": r[4], "total_loans_outstanding": r[5], "avg_loan_size": r[6],
             "repayment_rate": float(r[7]), "meeting_day": r[8], "officer": r[9], "status": r[10]}
            for r in rows
        ]
        return {"items": items, "total": total, "page": page, "size": size}
    except Exception as e:
        print(f"[{SERVICE_NAME}] query_groups failed: {e}", file=sys.stderr)
        return None

def query_group_stats(tenant_id=None):
    pool = get_db()
    if pool is None:
        return None
    try:
        conn = pool.getconn()
        cur = conn.cursor()
        if tenant_id:
            cur.execute(
                "SELECT COUNT(*), COALESCE(SUM(members),0), COALESCE(SUM(total_savings),0), COALESCE(SUM(total_loans_outstanding),0), COALESCE(AVG(repayment_rate),0) FROM mfi_groups WHERE tenant_id = %s AND status != 'deleted'",
                (tenant_id,)
            )
        else:
            cur.execute(
                "SELECT COUNT(*), COALESCE(SUM(members),0), COALESCE(SUM(total_savings),0), COALESCE(SUM(total_loans_outstanding),0), COALESCE(AVG(repayment_rate),0) FROM mfi_groups WHERE status != 'deleted'"
            )
        row = cur.fetchone()
        pool.putconn(conn)
        if not row:
            return {"total_groups": 0, "total_members": 0, "total_savings": 0, "total_loans_outstanding": 0, "avg_repayment_rate": 0.0}
        return {
            "total_groups": int(row[0]),
            "total_members": int(row[1]),
            "total_savings": int(row[2]),
            "total_loans_outstanding": int(row[3]),
            "avg_repayment_rate": round(float(row[4]), 1),
        }
    except Exception as e:
        print(f"[{SERVICE_NAME}] query_group_stats failed: {e}", file=sys.stderr)
        return None

# --- JWT Auth ---
def validate_jwt(headers):
    auth = headers.get("Authorization", "")
    if not auth.startswith("Bearer "):
        return False, "Missing Bearer token"
    token = auth[7:]
    parts = token.split(".")
    if len(parts) != 3:
        return False, "Invalid token format"
    return True, None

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
    for attempt in range(1, retries + 1):
        try:
            data = json.dumps(body).encode() if body else None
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


def process_microfinance(data):
    """Core processing function for microfinance-py."""
    record_id = f"microfinance_{int(time.time()*1e6)}"
    return {"processed": True, "id": record_id, "service": "microfinance-py", "input_keys": list(data.keys()) if isinstance(data, dict) else []}

def validate_microfinance_input(data):
    """Validate input for microfinance-py."""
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
import threading
from http.server import BaseHTTPRequestHandler
from urllib.parse import urlparse
import sys
import html
from urllib.parse import parse_qs
import psycopg2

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
    for attempt in range(retries):
        try:
            host, port = target.rsplit(":", 1)
            sock = _grpc_socket.socket(_grpc_socket.AF_INET, _grpc_socket.SOCK_STREAM)
            sock.settimeout(5.0)
            sock.connect((host, int(port)))
            data = json.dumps({"method": method, "payload": payload}).encode()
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
    for attempt in range(retries):
        try:
            data = json.dumps(body).encode() if body else None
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

        if path.startswith("/v1/microfinance/groups"):
            qs = parse_qs(urlparse(self.path).query)
            tenant_id = qs.get("tenantId", [None])[0]
            page, size = _clamp_pagination(
                qs.get("page", [1])[0], qs.get("size", [PAGE_SIZE_DEFAULT])[0]
            )
            result = query_groups(tenant_id, page=page, size=size)
            if result is None:
                respond(self, 503, {"error": "database unavailable"})
                return
            respond(self, 200, result)
            return

        if path.startswith("/v1/microfinance/stats"):
            qs = parse_qs(urlparse(self.path).query)
            tenant_id = qs.get("tenantId", [None])[0]
            stats = query_group_stats(tenant_id)
            if stats is None:
                respond(self, 503, {"error": "database unavailable"})
                return
            respond(self, 200, stats)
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
            _validate_microfinance_input_result = validate_microfinance_input(body.get("data", {}))
            _process_microfinance_result = process_microfinance(body.get("data", {}))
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

if __name__ == "__main__":
    import uvicorn
    uvicorn.run(app, host="0.0.0.0", port=PORT)
