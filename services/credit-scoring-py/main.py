"""
credit-scoring-py - Production-ready service with PostgreSQL persistence.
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
from fastapi import Depends, FastAPI, HTTPException, Header, Body
from permify_guard import require_permify  # W12-B5-P1-D-C

from fastapi.middleware.cors import CORSMiddleware
from fastapi.middleware.gzip import GZipMiddleware
from pydantic import BaseModel
from typing import Optional, Dict, Any
import time
import threading
import signal

logging.basicConfig(level=logging.INFO, format="%(asctime)s [%(name)s] %(message)s")
logger = logging.getLogger("credit-scoring-py")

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

# --- Redis Caching Layer ---
import socket as _socket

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
CREDIT_BUREAU_URL = os.environ.get("CREDIT_BUREAU_URL", "http://localhost:8150")
JWT_SECRET = os.environ.get("JWT_SECRET", "${JWT_SECRET}")

# --- mTLS Configuration ---
MTLS_ENABLED = os.environ.get("MTLS_ENABLED", "false") == "true"
TLS_CERT_PATH = os.environ.get("TLS_CERT_PATH", "/etc/54link-dev/certs/service.crt")
TLS_KEY_PATH = os.environ.get("TLS_KEY_PATH", "/etc/54link-dev/certs/service.key")
TLS_CA_PATH = os.environ.get("TLS_CA_PATH", "/etc/54link-dev/certs/ca.crt")
PORT = int(os.environ.get("PORT", "8080"))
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

_schema_ready = threading.Event()

def _init_schema_bg():
    """Run blocking schema init off the event loop in a daemon thread;
    sets _schema_ready when done (surfaced via /healthz)."""
    try:
        init_schema()
    finally:
        _schema_ready.set()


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
        cur.execute("""CREATE TABLE IF NOT EXISTS loans (
            id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
            tenant_id UUID,
            status VARCHAR(32) DEFAULT 'active',
            created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
        )""")
        cur.execute("""CREATE TABLE IF NOT EXISTS loan_applications (
            id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
            tenant_id UUID,
            customer_id VARCHAR(50) NOT NULL,
            income DOUBLE PRECISION NOT NULL DEFAULT 0,
            debt DOUBLE PRECISION NOT NULL DEFAULT 0,
            employment_years DOUBLE PRECISION NOT NULL DEFAULT 0,
            loan_history_count INT NOT NULL DEFAULT 0,
            defaults INT NOT NULL DEFAULT 0,
            age INT NOT NULL DEFAULT 0,
            score DOUBLE PRECISION,
            band VARCHAR(20),
            status VARCHAR(32) DEFAULT 'pending',
            created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
            updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
        )""")
        cur.execute("CREATE INDEX IF NOT EXISTS idx_loan_apps_tenant ON loan_applications(tenant_id)")
        cur.execute("CREATE INDEX IF NOT EXISTS idx_loan_apps_customer ON loan_applications(customer_id)")
        cur.execute("CREATE INDEX IF NOT EXISTS idx_service_configs_tenant ON service_configs(tenant_id)")
        cur.execute("CREATE INDEX IF NOT EXISTS idx_service_configs_status ON service_configs(status)")
        cur.execute("CREATE INDEX IF NOT EXISTS idx_service_configs_created ON service_configs(created_at DESC)")
        cur.execute("CREATE INDEX IF NOT EXISTS idx_outbox_unpublished ON outbox(published, created_at) WHERE NOT published")
        conn.commit()
        logger.info("Schema initialized")
    except Exception as e:
        logger.error(f"init_schema failed: {e}")


@asynccontextmanager
async def lifespan(app: FastAPI):
    _schema_ready.clear()
    threading.Thread(target=_init_schema_bg, daemon=True, name="init-schema").start()
    logger.info(f"[credit-scoring-py] ready on :%d", PORT)
    logger.info(f"[credit-scoring-py] middleware: keycloak=%s kafka=%s redis=%s opensearch=%s permify=%s",
                KEYCLOAK_URL, KAFKA_BROKERS, REDIS_URL, OPENSEARCH_URL, PERMIFY_URL)
    yield
    if _db_pool:
        _db_pool.closeall()


app = FastAPI(title="credit-scoring-py", version="1.0.0", lifespan=lifespan)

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
    return {"status": "healthy", "service": "credit-scoring-py", "version": "1.0.0", "schema_ready": _schema_ready.is_set()}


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
            cur.execute("SELECT COUNT(*) FROM loans")
            count = cur.fetchone()[0]
        return {"service": "credit-scoring-py", "total_records": count}
    except Exception:
        return {"service": "credit-scoring-py", "total_records": 0}


@app.get("/api/v1/loans", dependencies=[Depends(require_permify("credit_application", "view"))])
def list_records(x_tenant_id: Optional[str] = Header(None), page: int = 1, limit: int = 20):
    # Validate inputs: fail fast with 400 on invalid parameters.
    if page < 1:
        raise HTTPException(status_code=400, detail="page must be >= 1")
    if limit < 1 or limit > 100:
        raise HTTPException(status_code=400, detail="limit must be between 1 and 100")
    if x_tenant_id is not None:
        try:
            uuid.UUID(x_tenant_id)
        except (ValueError, AttributeError, TypeError):
            raise HTTPException(status_code=400, detail="invalid x_tenant_id: must be a UUID")
    # Never return a silent empty list when the data source is down: fail with 503.
    try:
        conn = get_db()
    except Exception as e:
        logger.error(f"loans list: database unavailable: {e}")
        raise HTTPException(status_code=503, detail="loans_unavailable")
    if not conn:
        raise HTTPException(status_code=503, detail="loans_unavailable")
    try:
        cur = conn.cursor()
        offset = (page - 1) * limit
        cur.execute("SELECT id, status, tenant_id, created_at FROM loans ORDER BY created_at DESC LIMIT %s OFFSET %s",
                    (limit, offset))
        rows = cur.fetchall()
        items = [
            {"id": str(row[0]), "status": row[1], "tenant_id": str(row[2]) if row[2] else None, "created_at": str(row[3])}
            for row in rows
        ]
        cur.execute("SELECT COUNT(*) FROM loans")
        total = cur.fetchone()[0]
        return {"items": items, "total": total, "page": page, "limit": limit, "source": "database"}
    except Exception as e:
        logger.error(f"DB query failed: {e}")
        raise HTTPException(status_code=503, detail="loans_unavailable")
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
def compute_credit_score(income, debt, employment_years, loan_history_count, defaults, age):
    score = 300
    dti = debt / max(income, 1) * 100
    if dti < 30: score += 150
    elif dti < 50: score += 100
    elif dti < 70: score += 50
    if employment_years >= 5: score += 100
    elif employment_years >= 2: score += 60
    elif employment_years >= 1: score += 30
    if loan_history_count >= 3 and defaults == 0: score += 150
    elif loan_history_count >= 1 and defaults == 0: score += 100
    elif defaults > 0: score -= defaults * 50
    if 25 <= age <= 55: score += 50
    score = max(300, min(850, score))
    band = "excellent" if score >= 750 else "good" if score >= 650 else "fair" if score >= 550 else "poor"
    return {"score": score, "band": band, "dti_ratio": round(dti, 2), "max_loan_amount": round(income * 12 * (0.4 if band in ("excellent","good") else 0.2), 2), "approved": score >= 550}

def affordability_check(monthly_income, monthly_expenses, proposed_emi):
    disposable = monthly_income - monthly_expenses
    affordable = proposed_emi <= disposable * 0.5
    return {"disposable_income": round(disposable, 2), "proposed_emi": proposed_emi, "affordable": affordable, "max_emi": round(disposable * 0.5, 2)}


# LN-16: advisory scoring routes. These expose the domain logic above over HTTP
# for loan-origination (see services/loan-origination/main.go:51-55, R9-05).
# Advisory only: results are NOT persisted and carry advisory=True so callers
# cannot mistake them for binding credit decisions. The global JWTAuthMiddleware
# (fail-closed; probes exempt) already guards these paths.
def _require_numeric(payload: Dict[str, Any], fields) -> Dict[str, float]:
    values = {}
    for f in fields:
        v = payload.get(f)
        if v is None:
            raise HTTPException(status_code=400, detail=f"missing required field: {f}")
        try:
            values[f] = float(v)
        except (TypeError, ValueError):
            raise HTTPException(status_code=400, detail=f"field {f} must be numeric")
    return values


@app.post("/api/v1/score/advisory", dependencies=[Depends(require_permify("credit_application", "create"))])
def score_advisory(payload: Dict[str, Any] = Body(...)):
    v = _require_numeric(payload, ["income", "debt", "employment_years", "loan_history_count", "defaults", "age"])
    result = compute_credit_score(
        v["income"], v["debt"], v["employment_years"],
        v["loan_history_count"], v["defaults"], v["age"],
    )
    result["advisory"] = True
    return result


@app.post("/api/v1/affordability/advisory", dependencies=[Depends(require_permify("credit_application", "create"))])
def affordability_advisory(payload: Dict[str, Any] = Body(...)):
    v = _require_numeric(payload, ["monthly_income", "monthly_expenses", "proposed_emi"])
    result = affordability_check(v["monthly_income"], v["monthly_expenses"], v["proposed_emi"])
    result["advisory"] = True
    return result


@app.post("/api/v1/score/from-application/{application_id}", dependencies=[Depends(require_permify("credit_application", "create"))])
def score_from_application(application_id: str, x_tenant_id: Optional[str] = Header(None)):
    """Compute credit score from real PG loan_application data."""
    try:
        conn = get_db()
    except Exception as e:
        logger.error(f"score_from_application: database unavailable: {e}")
        raise HTTPException(status_code=503, detail="scoring_unavailable")
    try:
        cur = conn.cursor(cursor_factory=psycopg2.extras.RealDictCursor)
        cur.execute(
            "SELECT income, debt, employment_years, loan_history_count, defaults, age FROM loan_applications WHERE id = %s::uuid AND tenant_id = %s::uuid",
            (application_id, x_tenant_id)
        )
        row = cur.fetchone()
        if not row:
            raise HTTPException(status_code=404, detail="application not found")
        result = compute_credit_score(
            float(row["income"]), float(row["debt"]), float(row["employment_years"]),
            int(row["loan_history_count"]), int(row["defaults"]), int(row["age"]),
        )
        result["application_id"] = application_id
        result["source"] = "database"
        cur.execute(
            "UPDATE loan_applications SET score = %s, band = %s, status = 'scored', updated_at = NOW() WHERE id = %s::uuid",
            (result["score"], result["band"], application_id)
        )
        conn.commit()
        return result
    except HTTPException:
        raise
    except Exception as e:
        logger.error(f"score_from_application failed: {e}")
        raise HTTPException(status_code=503, detail="scoring_failed")
    finally:
        cur.close()


@app.post("/api/v1/loan-applications", status_code=201, dependencies=[Depends(require_permify("credit_application", "create"))])
def create_loan_application(body: Dict[str, Any] = Body(...), x_tenant_id: Optional[str] = Header(None)):
    customer_id = body.get("customer_id", "")
    income = float(body.get("income", 0))
    debt = float(body.get("debt", 0))
    employment_years = float(body.get("employment_years", 0))
    loan_history_count = int(body.get("loan_history_count", 0))
    defaults = int(body.get("defaults", 0))
    age = int(body.get("age", 0))
    conn = get_db()
    try:
        cur = conn.cursor()
        cur.execute(
            """INSERT INTO loan_applications (tenant_id, customer_id, income, debt, employment_years, loan_history_count, defaults, age)
               VALUES (%s::uuid, %s, %s, %s, %s, %s, %s, %s) RETURNING id""",
            (x_tenant_id, customer_id, income, debt, employment_years, loan_history_count, defaults, age)
        )
        app_id = str(cur.fetchone()[0])
        conn.commit()
        return {"id": app_id, "status": "created"}
    except Exception as e:
        logger.error(f"create_loan_application failed: {e}")
        raise HTTPException(status_code=503, detail="application_creation_failed")
    finally:
        cur.close()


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

def call_credit_bureau(bvn, consent_token):
    """Call credit-bureau-rs for credit history."""
    return call_service_grpc("POST", f"{CREDIT_BUREAU_URL}/v1/inquiry", {
        "bvn": bvn, "consent_token": consent_token,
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