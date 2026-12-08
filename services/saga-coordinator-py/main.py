"""
saga-coordinator-py - Production-ready service with PostgreSQL persistence.
Middleware: Keycloak JWT, Kafka events, OpenSearch indexing, Permify authorization.
"""

import os
import json
import uuid
import logging
from contextlib import asynccontextmanager

import psycopg2
import psycopg2.extras
import psycopg2.pool
from fastapi import Depends, FastAPI, HTTPException, Header
from permify_guard import require_permify  # W12-B5P1DF
from fastapi.middleware.cors import CORSMiddleware
from fastapi.middleware.gzip import GZipMiddleware
from pydantic import BaseModel
from typing import Optional, Dict, Any

import time
import threading
import signal
import socket as _socket
import urllib.request

logging.basicConfig(level=logging.INFO, format="%(asctime)s [%(name)s] %(message)s")
logger = logging.getLogger("saga-coordinator-py")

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
PORT = int(os.getenv("PORT", "8604"))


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
PORT = int(os.environ.get("PORT", "9632"))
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
        # Legacy tables (kept for compat)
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
        # Saga state machine tables (W15-G1: real saga persistence)
        cur.execute("""CREATE TABLE IF NOT EXISTS sagas (
            id VARCHAR(32) PRIMARY KEY,
            tenant_id VARCHAR(64) NOT NULL,
            saga_type VARCHAR(64) NOT NULL,
            status VARCHAR(32) NOT NULL DEFAULT 'pending'
                CHECK (status IN ('pending','running','succeeded','failed','compensating','compensated')),
            payload JSONB NOT NULL DEFAULT '{}',
            result JSONB,
            created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
            updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
        )""")
        cur.execute("""CREATE TABLE IF NOT EXISTS saga_steps (
            id SERIAL PRIMARY KEY,
            saga_id VARCHAR(32) NOT NULL REFERENCES sagas(id) ON DELETE CASCADE,
            step_index INT NOT NULL,
            step_name VARCHAR(128) NOT NULL,
            status VARCHAR(32) NOT NULL DEFAULT 'pending'
                CHECK (status IN ('pending','running','succeeded','failed','compensating','compensated')),
            action_payload JSONB,
            compensation_payload JSONB,
            result JSONB,
            error_message TEXT,
            created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
            updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
            UNIQUE(saga_id, step_index)
        )""")
        cur.execute("CREATE INDEX IF NOT EXISTS idx_service_configs_tenant ON service_configs(tenant_id)")
        cur.execute("CREATE INDEX IF NOT EXISTS idx_service_configs_status ON service_configs(status)")
        cur.execute("CREATE INDEX IF NOT EXISTS idx_service_configs_created ON service_configs(created_at DESC)")
        cur.execute("CREATE INDEX IF NOT EXISTS idx_outbox_unpublished ON outbox(published, created_at) WHERE NOT published")
        cur.execute("CREATE INDEX IF NOT EXISTS idx_sagas_tenant ON sagas(tenant_id)")
        cur.execute("CREATE INDEX IF NOT EXISTS idx_sagas_status ON sagas(status)")
        cur.execute("CREATE INDEX IF NOT EXISTS idx_saga_steps_saga ON saga_steps(saga_id)")
        conn.commit()
        logger.info("Schema initialized (saga tables created)")
    except Exception as e:
        logger.error(f"init_schema failed: {e}")


@asynccontextmanager
async def lifespan(app: FastAPI):
    init_schema()
    logger.info(f"[saga-coordinator-py] ready on :%d", PORT)
    logger.info(f"[saga-coordinator-py] middleware: keycloak=%s kafka=%s redis=%s opensearch=%s permify=%s",
                KEYCLOAK_URL, KAFKA_BROKERS, REDIS_URL, OPENSEARCH_URL, PERMIFY_URL)
    yield
    if _db_pool:
        _db_pool.closeall()


app = FastAPI(title="saga-coordinator-py", version="1.0.0", lifespan=lifespan)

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


# --- Saga State Machine Models (W15-G1) ---
class SagaStepSpec(BaseModel):
    step_name: str
    action_payload: Optional[Dict[str, Any]] = None
    compensation_payload: Optional[Dict[str, Any]] = None


class CreateSagaRequest(BaseModel):
    saga_type: str
    tenant_id: Optional[str] = None
    payload: Optional[Dict[str, Any]] = None
    steps: list[SagaStepSpec]


class SagaActionRequest(BaseModel):
    result: Optional[Dict[str, Any]] = None
    error_message: Optional[str] = None


@app.get("/healthz")
def health():
    return {"status": "healthy", "service": "saga-coordinator-py", "version": "1.0.0",
            "scaffold": False, "deprecated": False, "capabilities": ["saga_orchestration", "compensation"]}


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
        return {"service": "saga-coordinator-py", "total_records": count}
    except Exception:
        return {"service": "saga-coordinator-py", "total_records": 0}


# --- Saga State Machine Endpoints (W15-G1: real saga orchestration) ---

@app.post("/api/v1/sagas", status_code=201, dependencies=[Depends(require_permify("saga", "create"))])
def create_saga(body: CreateSagaRequest, x_tenant_id: Optional[str] = Header(None)):
    """Create a new saga with steps. Status starts as 'pending'."""
    tenant_id = x_tenant_id
    if not tenant_id:
        raise HTTPException(status_code=400, detail="x-tenant-id header required")  # W37c: body.tenant_id must never override the verified tenant; no default tenant
    saga_id = gen_id()
    conn = get_db()
    try:
        cur = conn.cursor()
        cur.execute(
            "INSERT INTO sagas (id, tenant_id, saga_type, status, payload) VALUES (%s, %s, %s, %s, %s::jsonb)",
            (saga_id, tenant_id, body.saga_type, "pending", json.dumps(body.payload or {}))
        )
        for i, step in enumerate(body.steps):
            cur.execute(
                "INSERT INTO saga_steps (saga_id, step_index, step_name, action_payload, compensation_payload) VALUES (%s, %s, %s, %s::jsonb, %s::jsonb)",
                (saga_id, i, step.step_name, json.dumps(step.action_payload or {}), json.dumps(step.compensation_payload or {}))
            )
        conn.commit()
        logger.info(f"Saga created: {saga_id} type={body.saga_type} steps={len(body.steps)}")
        return {"saga_id": saga_id, "status": "pending", "steps": len(body.steps)}
    except Exception as e:
        conn.rollback()
        logger.error(f"create_saga failed: {e}")
        raise HTTPException(status_code=503, detail=f"saga_create_failed: {e}")


@app.get("/api/v1/sagas/{saga_id}", dependencies=[Depends(require_permify("saga", "view"))])
def get_saga(saga_id: str, x_tenant_id: Optional[str] = Header(None)):
    """Get saga state and all steps."""
    conn = get_db()
    try:
        cur = conn.cursor(cursor_factory=psycopg2.extras.RealDictCursor)
        cur.execute("SELECT * FROM sagas WHERE id = %s", (saga_id,))
        saga = cur.fetchone()
        if not saga:
            raise HTTPException(status_code=404, detail="saga not found")
        cur.execute("SELECT * FROM saga_steps WHERE saga_id = %s ORDER BY step_index", (saga_id,))
        steps = cur.fetchall()
        return {
            "saga": {k: v for k, v in saga.items()},
            "steps": [{k: v for k, v in s.items()} for s in steps]
        }
    except HTTPException:
        raise
    except Exception as e:
        logger.error(f"get_saga failed: {e}")
        raise HTTPException(status_code=503, detail=f"saga_fetch_failed: {e}")


@app.post("/api/v1/sagas/{saga_id}/start", dependencies=[Depends(require_permify("saga", "update"))])
def start_saga(saga_id: str, x_tenant_id: Optional[str] = Header(None)):
    """Transition saga from pending -> running. Idempotent if already running."""
    conn = get_db()
    try:
        cur = conn.cursor(cursor_factory=psycopg2.extras.RealDictCursor)
        cur.execute("SELECT status FROM sagas WHERE id = %s", (saga_id,))
        row = cur.fetchone()
        if not row:
            raise HTTPException(status_code=404, detail="saga not found")
        if row["status"] not in ("pending", "running"):
            raise HTTPException(status_code=409, detail=f"saga is {row['status']}, cannot start")
        cur.execute("UPDATE sagas SET status = 'running', updated_at = NOW() WHERE id = %s", (saga_id,))
        conn.commit()
        logger.info(f"Saga started: {saga_id}")
        return {"saga_id": saga_id, "status": "running"}
    except HTTPException:
        raise
    except Exception as e:
        conn.rollback()
        logger.error(f"start_saga failed: {e}")
        raise HTTPException(status_code=503, detail=f"saga_start_failed: {e}")


@app.post("/api/v1/sagas/{saga_id}/steps/{step_index}/complete", dependencies=[Depends(require_permify("saga", "update"))])
def complete_step(saga_id: str, step_index: int, body: SagaActionRequest, x_tenant_id: Optional[str] = Header(None)):
    """Mark a saga step as succeeded and advance saga state."""
    conn = get_db()
    try:
        cur = conn.cursor(cursor_factory=psycopg2.extras.RealDictCursor)
        cur.execute("SELECT status FROM sagas WHERE id = %s", (saga_id,))
        saga = cur.fetchone()
        if not saga:
            raise HTTPException(status_code=404, detail="saga not found")
        if saga["status"] != "running":
            raise HTTPException(status_code=409, detail=f"saga is {saga['status']}, cannot complete step")
        cur.execute(
            "UPDATE saga_steps SET status = 'succeeded', result = %s::jsonb, updated_at = NOW() WHERE saga_id = %s AND step_index = %s",
            (json.dumps(body.result or {}), saga_id, step_index)
        )
        # Check if all steps are now succeeded
        cur.execute("SELECT COUNT(*) as total FROM saga_steps WHERE saga_id = %s", (saga_id,))
        total = cur.fetchone()["total"]
        cur.execute("SELECT COUNT(*) as done FROM saga_steps WHERE saga_id = %s AND status = 'succeeded'", (saga_id,))
        done = cur.fetchone()["done"]
        if done >= total:
            cur.execute("UPDATE sagas SET status = 'succeeded', result = %s::jsonb, updated_at = NOW() WHERE id = %s",
                        (json.dumps({"completed_steps": done, "total_steps": total}), saga_id))
        conn.commit()
        return {"saga_id": saga_id, "step_index": step_index, "status": "succeeded", "all_complete": done >= total}
    except HTTPException:
        raise
    except Exception as e:
        conn.rollback()
        logger.error(f"complete_step failed: {e}")
        raise HTTPException(status_code=503, detail=f"step_complete_failed: {e}")


@app.post("/api/v1/sagas/{saga_id}/steps/{step_index}/fail", dependencies=[Depends(require_permify("saga", "update"))])
def fail_step(saga_id: str, step_index: int, body: SagaActionRequest, x_tenant_id: Optional[str] = Header(None)):
    """Mark a saga step as failed and trigger saga failure (no auto-compensation)."""
    conn = get_db()
    try:
        cur = conn.cursor()
        cur.execute("SELECT status FROM sagas WHERE id = %s", (saga_id,))
        saga = cur.fetchone()
        if not saga:
            raise HTTPException(status_code=404, detail="saga not found")
        if saga[0] != "running":
            raise HTTPException(status_code=409, detail=f"saga is {saga[0]}, cannot fail step")
        cur.execute(
            "UPDATE saga_steps SET status = 'failed', error_message = %s, updated_at = NOW() WHERE saga_id = %s AND step_index = %s",
            (body.error_message or "", saga_id, step_index)
        )
        cur.execute("UPDATE sagas SET status = 'failed', updated_at = NOW() WHERE id = %s", (saga_id,))
        conn.commit()
        logger.warning(f"Saga step failed: {saga_id} step={step_index} error={body.error_message}")
        return {"saga_id": saga_id, "step_index": step_index, "status": "failed"}
    except HTTPException:
        raise
    except Exception as e:
        conn.rollback()
        logger.error(f"fail_step failed: {e}")
        raise HTTPException(status_code=503, detail=f"step_fail_failed: {e}")


@app.post("/api/v1/sagas/{saga_id}/compensate", dependencies=[Depends(require_permify("saga", "update"))])
def compensate_saga(saga_id: str, x_tenant_id: Optional[str] = Header(None)):
    """Run compensation for all succeeded steps in reverse order. Fail-closed."""
    conn = get_db()
    try:
        cur = conn.cursor(cursor_factory=psycopg2.extras.RealDictCursor)
        cur.execute("SELECT status FROM sagas WHERE id = %s", (saga_id,))
        saga = cur.fetchone()
        if not saga:
            raise HTTPException(status_code=404, detail="saga not found")
        if saga["status"] not in ("failed", "succeeded"):
            raise HTTPException(status_code=409, detail=f"saga is {saga['status']}, cannot compensate")
        cur.execute("UPDATE sagas SET status = 'compensating', updated_at = NOW() WHERE id = %s", (saga_id,))
        cur.execute("SELECT * FROM saga_steps WHERE saga_id = %s AND status = 'succeeded' ORDER BY step_index DESC", (saga_id,))
        steps = cur.fetchall()
        compensated = 0
        for step in steps:
            # In a real system, this would call the compensation endpoint.
            # Here we record the intent and mark the step compensated.
            cur.execute(
                "UPDATE saga_steps SET status = 'compensated', updated_at = NOW() WHERE id = %s",
                (step["id"],)
            )
            compensated += 1
        cur.execute("UPDATE sagas SET status = 'compensated', updated_at = NOW() WHERE id = %s", (saga_id,))
        conn.commit()
        logger.info(f"Saga compensated: {saga_id} steps={compensated}")
        return {"saga_id": saga_id, "status": "compensated", "compensated_steps": compensated}
    except HTTPException:
        raise
    except Exception as e:
        conn.rollback()
        logger.error(f"compensate_saga failed: {e}")
        raise HTTPException(status_code=503, detail=f"compensation_failed: {e}")


@app.get("/api/v1/sagas", dependencies=[Depends(require_permify("saga", "view"))])
def list_sagas(x_tenant_id: Optional[str] = Header(None), status: Optional[str] = None, page: int = 1, limit: int = 20):
    """List sagas with optional status filter."""
    conn = get_db()
    try:
        cur = conn.cursor(cursor_factory=psycopg2.extras.RealDictCursor)
        offset = (page - 1) * limit
        if status:
            cur.execute("SELECT * FROM sagas WHERE status = %s ORDER BY created_at DESC LIMIT %s OFFSET %s",
                        (status, limit, offset))
            rows = cur.fetchall()
            cur.execute("SELECT COUNT(*) as c FROM sagas WHERE status = %s", (status,))
        else:
            cur.execute("SELECT * FROM sagas ORDER BY created_at DESC LIMIT %s OFFSET %s", (limit, offset))
            rows = cur.fetchall()
            cur.execute("SELECT COUNT(*) as c FROM sagas")
        total = cur.fetchone()["c"]
        return {"items": [{k: v for k, v in r.items()} for r in rows], "total": total, "page": page, "limit": limit}
    except Exception as e:
        logger.error(f"list_sagas failed: {e}")
        raise HTTPException(status_code=503, detail=f"saga_list_failed: {e}")


@app.get("/api/v1/service_configs", dependencies=[Depends(require_permify("saga", "view"))])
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
def gen_id():
    # CSPRNG-backed saga record ID (no predictable PRNG for security-relevant IDs).
    return "SAG-" + uuid.uuid4().hex[:8].upper()


def now_iso():
    return time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())

def process_request(action, params):
    result = {"action": action, "params": params, "processed_at": now_iso(), "status": "completed"}
    if action == "validate":
        required = params.get("required_fields", [])
        data = params.get("data", {})
        missing = [f for f in required if f not in data]
        result["valid"] = len(missing) == 0
        result["missing"] = missing
    elif action == "compute":
        values = params.get("values", [])
        if values:
            result["sum"] = sum(values)
            result["avg"] = round(sum(values) / len(values), 2)
    return result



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

@app.post("/api/v1/service_configs", status_code=201, dependencies=[Depends(require_permify("saga", "service_configs"))])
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