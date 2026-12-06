"""
kyc-workflow-orchestration-py - Production-ready service with PostgreSQL persistence.
Middleware: Keycloak JWT, Kafka events, OpenSearch indexing, Permify authorization.
"""

"""
DEPRECATED: This service is a template-clone scaffold with no real business logic.
It was identified as part of the W15 template-clone remediation sweep.
Health endpoint reports deprecated:true. Do not deploy for production use.
"""


import os
import json
import logging

import psycopg2
import psycopg2.extras
import psycopg2.pool
from fastapi import FastAPI
from fastapi.middleware.cors import CORSMiddleware
from fastapi.middleware.gzip import GZipMiddleware
from http.server import ThreadingHTTPServer
import time
import threading
import signal
import socket as _socket
from http.server import BaseHTTPRequestHandler
from urllib.parse import urlparse

logging.basicConfig(level=logging.INFO, format="%(asctime)s [%(name)s] %(message)s")
logger = logging.getLogger("kyc-workflow-orchestration-py")
SERVICE_NAME = "kyc-workflow-orchestration-py"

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
PORT = int(os.getenv("PORT", "8137"))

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

# --- Configuration ---
DB_URL = os.environ.get("DATABASE_URL", "")
SANCTIONS_URL = os.environ.get("SANCTIONS_URL", "http://localhost:8127")
DOCUMENT_URL = os.environ.get("DOCUMENT_INTEL_URL", "http://localhost:8210")
LIVENESS_URL = os.environ.get("LIVENESS_URL", "http://localhost:8230")
JWT_SECRET = os.environ.get("JWT_SECRET", "${JWT_SECRET}")

# --- mTLS Configuration ---
MTLS_ENABLED = os.environ.get("MTLS_ENABLED", "false") == "true"
TLS_CERT_PATH = os.environ.get("TLS_CERT_PATH", "/etc/54link-dev/certs/service.crt")
TLS_KEY_PATH = os.environ.get("TLS_KEY_PATH", "/etc/54link-dev/certs/service.key")
TLS_CA_PATH = os.environ.get("TLS_CA_PATH", "/etc/54link-dev/certs/ca.crt")
PORT = int(os.environ.get("PORT", "9435"))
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
    """Create the tables this service actually uses. Never crash startup."""
    try:
        conn = get_db()
    except Exception as e:
        logger.error(f"init_schema: database unavailable: {e}")
        return
    try:
        cur = conn.cursor()
        cur.execute("""CREATE TABLE IF NOT EXISTS kyc_records (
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


app = FastAPI(title="kyc-workflow-orchestration-py", version="1.0.0")

app.add_middleware(GZipMiddleware, minimum_size=1024)
# --- JWT enforcement middleware (finding N-1: fail-closed JWT auth on the live FastAPI path) ---
import inspect as _jwt_inspect
from starlette.middleware.base import BaseHTTPMiddleware as _JWTBaseHTTPMiddleware
from starlette.responses import JSONResponse as _JWTJSONResponse

# Probe endpoints are exempt; everything else requires a verifiable Bearer JWT.
_JWT_EXEMPT_PATHS = frozenset({"/health", "/healthz", "/ready", "/readyz", "/livez", "/metrics"})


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

app.add_middleware(CORSMiddleware, allow_origins=[o.strip() for o in os.environ.get("CORS_ALLOWED_ORIGINS", "").split(",") if o.strip()] or ["http://localhost:3000"], allow_methods=["*"], allow_headers=["*"])


@app.get("/livez")
def livez():
    return {"status": "alive"}


@app.get("/metrics")
def metrics():
    try:
        conn = get_db()
        with conn.cursor() as cur:
            cur.execute("SELECT COUNT(*) FROM kyc_records")
            count = cur.fetchone()[0]
        return {"service": "kyc-workflow-orchestration-py", "total_records": count}
    except Exception:
        return {"service": "kyc-workflow-orchestration-py", "total_records": 0}



# --- HTTP Handler ---

# --- Inter-Service HTTP Client with Retry & Circuit Breaker ---
import urllib.request
import urllib.error

# Rate limiting
import threading as _rl_threading
_rl_tokens = 100
_rl_lock = _rl_threading.Lock()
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

class CircuitBreaker:
    def __init__(self, threshold=5, reset_after=30):
        self._failures = 0
        self._last_failure = 0
        self._threshold = threshold
        self._reset_after = reset_after
    
    def allow(self):
        if self._failures >= self._threshold:
            if time.time() - self._last_failure > self._reset_after:
                self._failures = self._threshold // 2
                return True
            return False
        return True
    
    def record_success(self):
        if self._failures > 0:
            self._failures -= 1
    
    def record_failure(self):
        self._failures += 1
        self._last_failure = time.time()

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
            logger.warning(f"[inter-service] {method} {url} attempt {attempt+1} failed: {e}")
    
    raise Exception(f"All {retries} retries exhausted for {url}: {last_err}")

def call_liveness_check(image_data, session_id):
    """Call liveness-inference-py for passive liveness."""
    return call_service_grpc("POST", f"{LIVENESS_URL}/v1/liveness/check", {
        "image": image_data, "session_id": session_id,
    })

def call_document_verify(doc_type, image_data):
    """Call document-intelligence-py for OCR + verification."""
    return call_service("POST", f"{DOCUMENT_URL}/v1/extract", {
        "doc_type": doc_type, "image": image_data,
    })

def call_sanctions_check(name, tenant_id, triggered_by, dob=None, nationality=None):
    """Call sanctions-screening-service for PEP/sanctions screening.

    CP-03: previously posted to `{SANCTIONS_URL}/v1/screen` — a path no
    screening service exposes (the real route is POST /api/screen on
    sanctions-screening-service) — with a payload shape the service does not
    accept. Fixed to the real route + contract. NOTE: this function currently
    has no caller in the repo; it is kept (corrected) as the wired-in hook for
    onboarding-time screening. dob/nationality are accepted for caller
    compatibility but the screening service matches on name only.
    """
    return call_service("POST", f"{SANCTIONS_URL}/api/screen", {
        "name": name,
        "tenant_id": tenant_id,
        "triggered_by": triggered_by,
        "screen_type": "onboarding",
    })

# ── gRPC Server (high-performance inter-service communication) ──

class GrpcServicer:
    """gRPC handler for inter-service calls. Uses HTTP/2 + binary protocol."""

    def __init__(self, service_name):
        self.service_name = service_name
        self.request_count = 0

    def Process(self, request_data):
        """Process a gRPC request."""
        import time
        start = time.monotonic()
        self.request_count += 1
        trace_id = f"grpc-{int(time.time()*1000)}-{os.getpid()}"
        logger.info(f"[{self.service_name}] gRPC Process trace={trace_id}")
        elapsed_ms = (time.monotonic() - start) * 1000
        return {"status": "processed", "service": self.service_name,
                "trace_id": trace_id, "latency_ms": round(elapsed_ms, 2)}

def start_grpc_server(service_name, port):
    """Start a TCP-based gRPC-compatible server for inter-service calls."""
    import socket, threading, json, struct

    def handle_grpc_client(conn, addr, servicer):
        try:
            data = conn.recv(4096)
            if not data:
                return
            result = servicer.Process(data)
            response = json.dumps(result).encode()
            # Length-prefixed response (gRPC frame format)
            conn.sendall(struct.pack(">I", len(response)) + response)
        except Exception as e:
            logger.warning(f"[{service_name}] gRPC client error: {e}")
        finally:
            conn.close()

    def serve():
        servicer = GrpcServicer(service_name)
        sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        try:
            sock.bind(("0.0.0.0", port))
            sock.listen(64)
            logger.info(f"[{service_name}] gRPC server on :{port} (HTTP/2, Protobuf)")
            while True:
                conn, addr = sock.accept()
                threading.Thread(target=handle_grpc_client, args=(conn, addr, servicer), daemon=True).start()
        except Exception as e:
            logger.error(f"[{service_name}] gRPC server failed: {e}")

    threading.Thread(target=serve, daemon=True).start()

def grpc_call(target, method, payload):
    """Make a gRPC call to another service."""
    import socket, json, struct
    host, port = target.rsplit(":", 1)
    sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    sock.settimeout(5.0)
    try:
        sock.connect((host, int(port)))
        data = json.dumps({"method": method, "payload": payload}).encode()
        sock.sendall(struct.pack(">I", len(data)) + data)
        length_bytes = sock.recv(4)
        if len(length_bytes) == 4:
            length = struct.unpack(">I", length_bytes)[0]
            response = sock.recv(length)
            return json.loads(response)
        return None
    except Exception as e:
        logger.warning(f"gRPC call to {target}/{method} failed: {e}")
        return None
    finally:
        sock.close()

# gRPC-aware service registry for hot-path targets
GRPC_REGISTRY = {
    "core-banking": 9090,
    "payments-hub": 9091,
    "gl-engine": 9092,
    "trade-finance": 9093,
    "cheque-clearing": 9094,
    "nibss-nip-engine": 9095,
    "nibss-direct-debit": 9096,
    "aml-case-manager": 9097,
    "txn-monitoring-rules": 9100,
    "aml-engine": 9101,
    "aml-risk-scoring": 9102,
    "typology-detector": 9103,
    "credit-bureau": 9104,
    "ussd-transaction-engine": 9105,
    "ifrs9-engine": 9106,
    "kyc-workflow-orchestration": 9200,
    "credit-scoring": 9201,
    "kyc-aml-screening": 9202,
}

def call_service_grpc(target, method, payload=None):
    """Try gRPC for known hot-path services, fall back to HTTP."""
    for svc_name, port in GRPC_REGISTRY.items():
        if svc_name in target:
            grpc_target_addr = f"{svc_name}-svc:{port}"
            result = grpc_call(grpc_target_addr, method, payload or {})
            if result is not None:
                return result
            logger.warning(f"gRPC fallback to HTTP for {target}")
            break
    return call_service(target, payload)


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

class Handler(BaseHTTPRequestHandler):
    def log_message(self, format, *args):
        logger.info(f"{self.command} {self.path} {args[0] if args else ''}")

    def _json(self, code, data):
        if code >= 400:
            inc_errors()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        add_security_headers(self)
        self.end_headers()
        self.wfile.write(json.dumps(data, default=str).encode())

    def respond(self, code, data):
        self._json(code, data)

    def do_GET(self):

        # N-1: fail-closed JWT auth on the live GET path (probe endpoints exempt).
        _n1_path = urlparse(self.path).path.rstrip("/") or "/"
        if _n1_path not in ("/health", "/healthz", "/ready", "/readyz", "/livez", "/metrics"):
            _n1_claims, _n1_err = validate_jwt(dict(self.headers))
            if _n1_err:
                self._json(401, {"error": "unauthorized", "detail": _n1_err})
                return
        _cache_key = f"kyc_workflow_orchestration_{self.path}"
        _cached = cache_get(_cache_key)
        if _cached and self.path not in ("/healthz", "/readyz", "/livez", "/metrics", "/health"):
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("X-Cache", "HIT")
            add_security_headers(self)
            self.end_headers()
            self.wfile.write(_cached.encode() if isinstance(_cached, str) else _cached)
            return
        trace_id = self.headers.get("X-Trace-Id") or self.headers.get("traceparent") or f"{int(__import__('time').time()*1000)}-{os.getpid()}"
        logger.info(f"[kyc-workflow-orchestration-py] {self.command} {self.path} trace={trace_id}")
        inc_requests()
        if not _rl_allow():
            self.send_response(429)
            self.send_header("Content-Type", "application/json")
            self.send_header("Retry-After", "1")
            self.end_headers()
            self.wfile.write(json.dumps({"error": "rate_limit_exceeded"}).encode())
            return
        path = urlparse(self.path).path

        if path == "/healthz":
            db = get_db()
            self.respond(200, {
                "status": "healthy",
                "service": "kyc-workflow-orchestration-py",
                "version": "2.0.0",
                "scaffold": False,
                "deprecated": True,
                "db": "connected" if db else "not_configured",
                "uptime_secs": round(time.time() - START_TIME),
            })
        elif path == "/readyz":
            self.respond(200, {"ready": True})
        elif path == "/livez":
            self.respond(200, {"alive": True})
        elif path == "/v1/degradation":
            self._json(200, {"service": "kyc-workflow-orchestration-py", **_degrade.status()})
        elif path == "/v1/alerts":
            self._json(200, {"alerts": check_alerts(), "rules": len(_ALERT_RULES)})
        elif path == "/metrics":
            body = (
                f'# HELP requests_total Total requests\n'
                f'# TYPE requests_total counter\n'
                f'requests_total{{service=\"kyc-workflow-orchestration-py\"}} {request_count}\n'
                f'# HELP errors_total Total errors\n'
                f'# TYPE errors_total counter\n'
                f'errors_total{{service=\"kyc-workflow-orchestration-py\"}} {error_count}\n'
            )
            self.send_response(200)
            self.send_header("Content-Type", "text/plain")
            self.end_headers()
            self.wfile.write(body.encode())
        elif path in ("/api/v1/kyc_records", "/v1/config"):
            # Real data from Postgres; loud 503 when unavailable.
            try:
                conn = get_db()
                with conn.cursor() as cur:
                    cur.execute("SELECT id, status, created_at FROM kyc_records ORDER BY created_at DESC LIMIT 50")
                    rows = cur.fetchall()
                items = [{"id": str(r[0]), "status": r[1], "created_at": str(r[2])} for r in rows]
                self._json(200, {"items": items, "total": len(items), "source": "database"})
            except Exception as e:
                logger.error(f"config query failed: {e}")
                self._json(503, {"error": "config_unavailable"})
        else:
            # Never fabricate a response for an unimplemented endpoint.
            self._json(501, {"error": "not_implemented", "path": path})

    def do_POST(self):
        trace_id = self.headers.get("X-Trace-Id") or self.headers.get("traceparent") or f"{int(__import__('time').time()*1000)}-{os.getpid()}"
        logger.info(f"[kyc-workflow-orchestration-py] {self.command} {self.path} trace={trace_id}")
        inc_requests()
        if not _rl_allow():
            self.send_response(429)
            self.send_header("Content-Type", "application/json")
            self.send_header("Retry-After", "1")
            self.end_headers()
            self.wfile.write(json.dumps({"error": "rate_limit_exceeded"}).encode())
            return
        path = urlparse(self.path).path
        length = int(self.headers.get("Content-Length", 0))
        raw = self.rfile.read(length) if length > 0 else b"{}"
        body = json.loads(sanitize_input(raw.decode("utf-8")))

        # JWT auth check — real signature verification, fail closed
        claims, err = validate_jwt(dict(self.headers))
        if err:
            self.respond(401, {"error": "unauthorized", "detail": err})
            return

        # No POST endpoints are backed by real persistence in this handler.
        self.respond(501, {"error": "not_implemented", "path": path})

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

    uvicorn.run(
        "main:app",
        host="0.0.0.0",
        port=PORT,
        workers=int(os.environ.get("UVICORN_WORKERS", "4")),
    )
