"""
Insurance Service - Policy management, premium calculation, claims processing, underwriting
"""

from fastapi import FastAPI, Depends, Header, BackgroundTasks
from permify_guard import require_permify  # W12-B5-P1-D-C

from fastapi.middleware.cors import CORSMiddleware
from fastapi.middleware.gzip import GZipMiddleware
from pydantic import BaseModel
from typing import Optional, List, Dict
from datetime import datetime, timedelta
from enum import Enum
from decimal import Decimal
import uvicorn
import asyncpg
import os
import json
from dotenv import load_dotenv
from middlewares import RequiredHeadersMiddleware, AuditMiddleware
from adapters import PaymentServiceAdapter
from schemas import Context
from utils.errors import raise_http_exception_handler
from utils.kafka_instance import kafka_client
from utils.kafka_client import InsuranceEventTypes
from utils.coa_client import CoAClient

load_dotenv()

# Initialize CoA Client
coa_client = CoAClient()

app = FastAPI(title="54Link Insurance Service", version="1.0.0")
app.add_middleware(GZipMiddleware, minimum_size=1024)
# --- OpenTelemetry (SPEC w9 §2.5 TEMPLATE): otelkit init + tenant middleware.
# OTLP gRPC traces+metrics (default http://otel-collector:4317), W3C
# tracecontext+baggage propagation, FastAPI server spans, TenantMiddleware
# (tenant.id span attr from x-tenant-id). Honors OTEL_SDK_DISABLED; never raises.
try:
    import os as _otel_os
    import sys as _otel_sys

    _otel_sys.path.insert(
        0,
        _otel_os.path.normpath(
            _otel_os.path.join(
                _otel_os.path.dirname(__file__), "..", "..", "shared", "otel", "python"
            )
        ),
    )
    from otelkit import init_telemetry, instrument_kafka

    init_telemetry("insurance-service", app)
    instrument_kafka()
except Exception as _otel_exc:
    import logging as _otel_logging

    _otel_logging.getLogger("otel").warning("otelkit init skipped: %s", _otel_exc)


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


app.add_middleware(
    RequiredHeadersMiddleware,
    required_headers=["x-tenant-id", "x-keycloak-id"],
    exclude_prefixes=["/health", "/dapr"],
)

app.add_middleware(
    RequiredHeadersMiddleware,
    required_headers=[
        "x-tenant-id",
        "x-keycloak-id",
        "x-staff-id",
    ],
    include_prefixes=["/api/v1/administration"],
)

_CORS_ORIGINS = [o.strip() for o in os.getenv("ALLOWED_ORIGINS", "http://localhost:3000,http://localhost:8080").split(",") if o.strip()]
app.add_middleware(
    CORSMiddleware,
    allow_origins=_CORS_ORIGINS,
    allow_credentials=True,
    allow_methods=["*"],
    allow_headers=["*"],
)
app.add_middleware(AuditMiddleware)

db_pool = None


class PolicyType(str, Enum):
    LIFE = "life"
    HEALTH = "health"
    AUTO = "auto"
    HOME = "home"
    TERRORIST = "terrorist"
    FLOOD = "flood"
    BUSINESS = "business"
    TRAVEL = "travel"
    CROP = "crop"


class PolicyStatus(str, Enum):
    DRAFT = "draft"
    ACTIVE = "active"
    EXPIRED = "expired"
    CANCELLED = "cancelled"
    LAPSED = "lapsed"


class ClaimStatus(str, Enum):
    SUBMITTED = "submitted"
    UNDER_REVIEW = "under_review"
    APPROVED = "approved"
    REJECTED = "rejected"
    PAID = "paid"


class ClaimReview(BaseModel):
    decision: ClaimStatus
    approved_amount: Optional[Decimal]
    rejection_reason: Optional[str] = None


class PolicyApplication(BaseModel):
    policy_type: PolicyType
    coverage_amount: Decimal
    duration_months: int
    beneficiaries: List[Dict]
    additional_info: Optional[Dict] = None


class ClaimSubmission(BaseModel):
    policy_id: str
    claim_amount: Decimal
    incident_date: datetime
    incident_description: str
    supporting_documents: List[str]


class RecordPremiumPayment(BaseModel):
    transaction_id: str
    amount: int
    payment_date: str
    payment_method: str


@app.on_event("startup")
async def startup():
    global db_pool
    db_pool = await asyncpg.create_pool(
        host=os.getenv("DB_HOST", "postgres"),
        port=os.getenv("DB_PORT", "5432"),
        user=os.getenv("DB_USER", "postgres"),
        password=os.getenv("DB_PASSWORD", "postgres"),
        database=os.getenv("DB_NAME", "insurance_db"),
        min_size=5,
        max_size=20,
    )

    async with db_pool.acquire() as conn:
        await conn.execute(
            """
            CREATE TABLE IF NOT EXISTS insurance_policies (
                id SERIAL PRIMARY KEY,
                policy_id VARCHAR(50) UNIQUE NOT NULL,
                customer_id VARCHAR(50) NOT NULL,
                tenant_id VARCHAR(50) NOT NULL,
                policy_type VARCHAR(20) NOT NULL,
                policy_number VARCHAR(100) UNIQUE,
                coverage_amount DECIMAL(15,2) NOT NULL,
                premium_amount DECIMAL(15,2) NOT NULL,
                duration_months INT NOT NULL,
                start_date DATE,
                end_date DATE,
                status VARCHAR(20) DEFAULT 'draft',
                beneficiaries JSONB,
                additional_info JSONB,
                underwriting_score INT,
                created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
                updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
            );
            
            CREATE INDEX IF NOT EXISTS idx_policies_customer ON insurance_policies(customer_id);
            CREATE INDEX IF NOT EXISTS idx_policies_status ON insurance_policies(status);
            
            CREATE TABLE IF NOT EXISTS insurance_claims (
                id SERIAL PRIMARY KEY,
                claim_id VARCHAR(50) UNIQUE NOT NULL,
                policy_id VARCHAR(50) NOT NULL,
                tenant_id VARCHAR(50) NOT NULL,
                claim_amount DECIMAL(15,2) NOT NULL,
                approved_amount DECIMAL(15,2),
                incident_date DATE NOT NULL,
                incident_description TEXT NOT NULL,
                supporting_documents JSONB,
                status VARCHAR(20) DEFAULT 'submitted',
                reviewed_by VARCHAR(255),
                reviewed_at TIMESTAMP,
                paid_at TIMESTAMP,
                rejection_reason TEXT,
                created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
            );
            
            CREATE INDEX IF NOT EXISTS idx_claims_policy ON insurance_claims(policy_id);
            CREATE INDEX IF NOT EXISTS idx_claims_status ON insurance_claims(status);
            
            CREATE TABLE IF NOT EXISTS premium_payments (
                id SERIAL PRIMARY KEY,
                payment_id VARCHAR(50) UNIQUE NOT NULL,
                policy_id VARCHAR(50) NOT NULL,
                tenant_id VARCHAR(50) NOT NULL,
                amount DECIMAL(15,2) NOT NULL,
                payment_date DATE NOT NULL,
                payment_method VARCHAR(50),
                status VARCHAR(20) DEFAULT 'completed',
                created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
            );
            
            CREATE INDEX IF NOT EXISTS idx_payments_policy ON premium_payments(policy_id);
            
            CREATE TABLE IF NOT EXISTS underwriting_assessments (
                id SERIAL PRIMARY KEY,
                assessment_id VARCHAR(50) UNIQUE NOT NULL,
                policy_id VARCHAR(50) NOT NULL,
                tenant_id VARCHAR(50) NOT NULL,
                risk_factors JSONB,
                risk_score INT NOT NULL,
                risk_level VARCHAR(20) NOT NULL,
                premium_adjustment DECIMAL(5,2) DEFAULT 0,
                assessed_by VARCHAR(255),
                assessed_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
            );
            
            CREATE INDEX IF NOT EXISTS idx_assessments_policy ON underwriting_assessments(policy_id);
        """
        )

    print("Insurance service started successfully")


@app.on_event("shutdown")
async def shutdown():
    global db_pool
    if db_pool:
        await db_pool.close()


@app.get("/health")
async def health_check():
    return {"status": "healthy", "service": "insurance-service"}


@app.post("/api/v1/insurance/policies/apply", dependencies=[Depends(require_permify("insurance_policy", "create"))])
async def apply_for_policy(
    application: PolicyApplication,
    background_tasks: BackgroundTasks,
    db=Depends(lambda: db_pool),
    tenant_id: str = Header(..., alias="x-tenant-id"),
    keycloak_id: str = Header(..., alias="x-keycloak-id"),
):
    """Apply for insurance policy"""
    policy_id = f"POL{int(datetime.now().timestamp())}"

    # Calculate premium based on policy type and coverage
    premium_rates = {
        "life": Decimal("0.05"),  # 5% of coverage annually
        "health": Decimal("0.08"),  # 8% of coverage annually
        "auto": Decimal("0.06"),  # 6% of coverage annually
        "home": Decimal("0.04"),  # 4% of coverage annually
        "terrorist": Decimal("0.09"),  # 9% of coverage annually
        "flood": Decimal("0.03"),  # 3% of coverage annually
        "business": Decimal("0.07"),  # 7% of coverage annually
        "travel": Decimal("0.02"),  # 2% of coverage
        "crop": Decimal("0.10"),  # 10% of coverage
    }

    rate = premium_rates.get(application.policy_type.value, Decimal("0.05"))
    annual_premium = (application.coverage_amount * rate).quantize(Decimal("0.01"))
    monthly_premium = (annual_premium / 12).quantize(Decimal("0.01"))
    total_premium = (monthly_premium * application.duration_months).quantize(
        Decimal("0.01")
    )

    async with db.acquire() as conn:
        await conn.execute(
            """
            INSERT INTO insurance_policies (
                policy_id, customer_id, tenant_id, policy_type, coverage_amount,
                premium_amount, duration_months, beneficiaries, additional_info, status
            ) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, 'draft')
        """,
            policy_id,
            keycloak_id,
            tenant_id,
            application.policy_type.value,
            application.coverage_amount,
            total_premium,
            application.duration_months,
            json.dumps(application.beneficiaries),
            json.dumps(application.additional_info or {}),
        )

    # Publish Kafka event for policy application
    kafka_client.publish_policy_event(
        event_type=InsuranceEventTypes.POLICY_APPLIED,
        policy_id=policy_id,
        tenant_id=tenant_id,
        status="draft",
        metadata={
            "customer_id": keycloak_id,
            "policy_type": application.policy_type.value,
            "coverage_amount": str(application.coverage_amount),
            "premium_amount": str(total_premium),
            "duration_months": application.duration_months,
            "beneficiaries": application.beneficiaries,
            "additional_info": application.additional_info or {},
        }
    )

    # Start underwriting in background
    background_tasks.add_task(perform_underwriting, policy_id, application)

    return {
        "status": "application_received",
        "policy_id": policy_id,
        "coverage_amount": float(application.coverage_amount),
        "premium_amount": float(total_premium),
        "monthly_premium": float(monthly_premium),
        "applied_at": datetime.now(),
    }


async def perform_underwriting(policy_id: str, application: PolicyApplication):
    """Background task for underwriting assessment"""
    async with db_pool.acquire() as conn:
        # Simulate underwriting assessment
        risk_factors = []
        risk_score = 50  # Base score

        # Age-based risk (if provided)
        if application.additional_info and "age" in application.additional_info:
            age = application.additional_info["age"]
            if age > 60:
                risk_score += 20
                risk_factors.append("advanced_age")
            elif age < 25:
                risk_score += 10
                risk_factors.append("young_age")

        # Coverage amount risk
        if application.coverage_amount > 10000000:  # 10M threshold
            risk_score += 15
            risk_factors.append("high_coverage_amount")

        # Determine risk level
        if risk_score >= 70:
            risk_level = "high"
        elif risk_score >= 50:
            risk_level = "medium"
        else:
            risk_level = "low"

        # Record assessment
        assessment_id = f"UND{int(datetime.now().timestamp())}"
        await conn.execute(
            """
            INSERT INTO underwriting_assessments (
                assessment_id, policy_id, risk_factors, risk_score,
                risk_level, assessed_by
            ) VALUES ($1, $2, $3, $4, $5, 'automated_system')
        """,
            assessment_id,
            policy_id,
            json.dumps(risk_factors),
            risk_score,
            risk_level,
        )

        # Update policy
        await conn.execute(
            """
            UPDATE insurance_policies
            SET underwriting_score = $1, updated_at = CURRENT_TIMESTAMP
            WHERE policy_id = $2
        """,
            risk_score,
            policy_id,
        )


@app.get("/api/v1/insurance/policies/all", dependencies=[Depends(require_permify("insurance_policy", "view"))])
async def list_policies(
    status: Optional[PolicyStatus] = None,
    db=Depends(lambda: db_pool),
    tenant_id: str = Header(..., alias="x-tenant-id"),
):
    """List all insurance policies"""
    query = "SELECT * FROM insurance_policies WHERE tenant_id = $1"
    params = [tenant_id]

    if status:
        query += " AND status = $2"
        params.append(status.value)

    query += " ORDER BY created_at DESC"

    async with db.acquire() as conn:
        rows = await conn.fetch(query, *params)
        return {"policies": [dict(row) for row in rows], "total": len(rows)}


@app.get("/api/v1/insurance/policies/{policy_id}", dependencies=[Depends(require_permify("insurance_policy", "view"))])
async def get_policy(
    policy_id: str,
    db=Depends(lambda: db_pool),
    tenant_id: str = Header(..., alias="x-tenant-id"),
):
    """Get policy details"""
    async with db.acquire() as conn:
        row = await conn.fetchrow(
            """
            SELECT * FROM insurance_policies WHERE policy_id = $1 AND tenant_id = $2
        """,
            policy_id,
            tenant_id,
        )
        if not row:
            raise_http_exception_handler(404, "Policy not found", "INS-INS-NOT-4040")
        return dict(row)


@app.post("/api/v1/administration/insurance/policies/{policy_id}/activate", dependencies=[Depends(require_permify("insurance_policy", "manage"))])
async def activate_policy(
    policy_id: str,
    db=Depends(lambda: db_pool),
    tenant_id: str = Header(..., alias="x-tenant-id"),
):
    """Activate insurance policy after payment"""
    policy_number = f"INS{int(datetime.now().timestamp())}"
    start_date = datetime.now().date()

    async with db.acquire() as conn:
        # Get policy duration
        policy = await conn.fetchrow(
            """
            SELECT duration_months FROM insurance_policies WHERE policy_id = $1 AND tenant_id = $2
        """,
            policy_id,
            tenant_id,
        )
        if not policy:
            raise_http_exception_handler(404, "Policy not found", "INS-INS-NOT-4040")

        end_date = start_date + timedelta(days=30 * policy["duration_months"])

        # Activate policy
        await conn.execute(
            """
            UPDATE insurance_policies
            SET status = 'active', policy_number = $1, start_date = $2,
                end_date = $3, updated_at = CURRENT_TIMESTAMP
            WHERE policy_id = $4 AND tenant_id = $5
        """,
            policy_number,
            start_date,
            end_date,
            policy_id,
            tenant_id,
        )

    return {
        "status": "activated",
        "policy_id": policy_id,
        "policy_number": policy_number,
        "start_date": start_date,
        "end_date": end_date,
    }


@app.post("/api/v1/administration/insurance/policies/{policy_id}/deactivate", dependencies=[Depends(require_permify("insurance_policy", "manage"))])
async def deactivate_policy(
    policy_id: str,
    db=Depends(lambda: db_pool),
    tenant_id: str = Header(..., alias="x-tenant-id"),
):
    """Deactivate insurance policy"""
    policy_number = f"INS{int(datetime.now().timestamp())}"
    start_date = datetime.now().date()

    async with db.acquire() as conn:
        # Get policy duration
        policy = await conn.fetchrow(
            """
            SELECT duration_months FROM insurance_policies WHERE policy_id = $1 AND tenant_id = $2
        """,
            policy_id,
            tenant_id,
        )
        if not policy:
            raise_http_exception_handler(404, "Policy not found", "INS-INS-NOT-4040")

        end_date = start_date + timedelta(days=30 * policy["duration_months"])

        # Activate policy
        await conn.execute(
            """
            UPDATE insurance_policies
            SET status = 'inactive', policy_number = $1, start_date = $2,
                end_date = $3, updated_at = CURRENT_TIMESTAMP
            WHERE policy_id = $4 AND tenant_id = $5
        """,
            policy_number,
            start_date,
            end_date,
            policy_id,
            tenant_id,
        )

    return {
        "status": "deactivated",
        "policy_id": policy_id,
        "policy_number": policy_number,
        "start_date": start_date,
        "end_date": end_date,
    }


@app.get("/api/v1/insurance/policies/customer/all", dependencies=[Depends(require_permify("insurance_policy", "view"))])
async def list_customer_policies(
    status: Optional[PolicyStatus] = None,
    db=Depends(lambda: db_pool),
    tenant_id: str = Header(..., alias="x-tenant-id"),
    keycloak_id: str = Header(..., alias="x-keycloak-id"),
):
    """List customer policies"""
    query = "SELECT * FROM insurance_policies WHERE customer_id = $1 AND tenant_id = $2"
    params = [keycloak_id, tenant_id]

    if status:
        query += " AND status = $3"
        params.append(status.value)

    query += " ORDER BY created_at DESC"

    async with db.acquire() as conn:
        rows = await conn.fetch(query, *params)
        return {
            "customer_id": keycloak_id,
            "policies": [dict(row) for row in rows],
            "total": len(rows),
        }


@app.post("/api/v1/insurance/claims/submit", dependencies=[Depends(require_permify("insurance_claim", "create"))])
async def submit_claim(
    claim: ClaimSubmission,
    db=Depends(lambda: db_pool),
    tenant_id: str = Header(..., alias="x-tenant-id"),
):
    """Submit insurance claim"""
    claim_id = f"CLM{int(datetime.now().timestamp())}"

    async with db.acquire() as conn:
        # Verify policy is active
        policy = await conn.fetchrow(
            """
            SELECT status, coverage_amount FROM insurance_policies WHERE policy_id = $1 AND tenant_id = $2
        """,
            claim.policy_id,
            tenant_id,
        )

        if not policy:
            raise_http_exception_handler(404, "Policy not found", "INS-INS-NOT-4040")

        if policy["status"] != "active":
            raise_http_exception_handler(
                400, "Policy is not active", "INS-INS-BAD-4001"
            )

        if claim.claim_amount > policy["coverage_amount"]:
            raise_http_exception_handler(
                400, "Claim amount exceeds coverage amount", "INS-INS-BAD-4001"
            )

        # Submit claim
        await conn.execute(
            """
            INSERT INTO insurance_claims (
                claim_id, policy_id, claim_amount, incident_date,
                incident_description, supporting_documents, status, tenant_id
            ) VALUES ($1, $2, $3, $4, $5, $6, 'submitted', $7)
        """,
            claim_id,
            claim.policy_id,
            claim.claim_amount,
            claim.incident_date,
            claim.incident_description,
            json.dumps(claim.supporting_documents),
            tenant_id,
        )

    return {
        "status": "submitted",
        "claim_id": claim_id,
        "policy_id": claim.policy_id,
        "claim_amount": float(claim.claim_amount),
        "submitted_at": datetime.now(),
    }


@app.get("/api/v1/insurance/claims/all", dependencies=[Depends(require_permify("insurance_claim", "view"))])
async def list_all_claims(
    status: Optional[ClaimStatus] = None,
    db=Depends(lambda: db_pool),
    tenant_id: str = Header(..., alias="x-tenant-id"),
):
    """List all insurance claims"""
    query = "SELECT * FROM insurance_claims WHERE tenant_id = $1"
    params = [tenant_id]

    if status:
        query += " AND status = $2"
        params.append(status.value)

    query += " ORDER BY created_at DESC"

    async with db.acquire() as conn:
        rows = await conn.fetch(query, *params)
        return {"claims": [dict(row) for row in rows], "total": len(rows)}


@app.get("/api/v1/insurance/claims/customer/all", dependencies=[Depends(require_permify("insurance_claim", "view"))])
async def list_customer_claims(
    status: Optional[ClaimStatus] = None,
    db=Depends(lambda: db_pool),
    tenant_id: str = Header(..., alias="x-tenant-id"),
    keycloak_id: str = Header(..., alias="x-keycloak-id"),
):
    """List customer claims"""
    query = """
        SELECT ic.*
        FROM insurance_claims ic
        JOIN insurance_policies ip ON ic.policy_id = ip.policy_id
        WHERE ip.customer_id = $1 AND ic.tenant_id = $2
    """
    params = [keycloak_id, tenant_id]

    if status:
        query += " AND ic.status = $3"
        params.append(status.value)

    query += " ORDER BY ic.created_at DESC"

    async with db.acquire() as conn:
        rows = await conn.fetch(query, *params)
        return {
            "customer_id": keycloak_id,
            "claims": [dict(row) for row in rows],
            "total": len(rows),
        }


@app.get("/api/v1/insurance/claims/{claim_id}", dependencies=[Depends(require_permify("insurance_claim", "view"))])
async def get_claim(
    claim_id: str,
    db=Depends(lambda: db_pool),
    tenant_id: str = Header(..., alias="x-tenant-id"),
):
    """Get claim details"""
    async with db.acquire() as conn:
        row = await conn.fetchrow(
            """
            SELECT * FROM insurance_claims WHERE claim_id = $1 AND tenant_id = $2
        """,
            claim_id,
            tenant_id,
        )
        if not row:
            raise_http_exception_handler(404, "Claim not found", "INS-INS-NOT-4040")
        return dict(row)


@app.post("/api/v1/administration/insurance/claims/{claim_id}/review", dependencies=[Depends(require_permify("insurance_claim", "manage"))])
async def review_claim(
    claim_id: str,
    review: ClaimReview,
    db=Depends(lambda: db_pool),
    tenant_id: str = Header(..., alias="x-tenant-id"),
    staff_id: str = Header(..., alias="x-staff-id"),
):
    """Review and decide on claim"""
    async with db.acquire() as conn:
        if review.decision == ClaimStatus.APPROVED:
            if not review.approved_amount:
                raise_http_exception_handler(
                    400, "Approved amount required for approval", "INS-INS-BAD-4001"
                )

            await conn.execute(
                """
                UPDATE insurance_claims
                SET status = $1, approved_amount = $2, reviewed_by = $3,
                    reviewed_at = CURRENT_TIMESTAMP
                WHERE claim_id = $4 AND tenant_id = $5
            """,
                review.decision.value,
                review.approved_amount,
                staff_id,
                claim_id,
                tenant_id,
            )

        elif review.decision == ClaimStatus.REJECTED:
            await conn.execute(
                """
                UPDATE insurance_claims
                SET status = $1, reviewed_by = $2, rejection_reason = $3,
                    reviewed_at = CURRENT_TIMESTAMP
                WHERE claim_id = $4 AND tenant_id = $5
            """,
                review.decision.value,
                staff_id,
                review.rejection_reason,
                claim_id,
                tenant_id,
            )

        else:
            await conn.execute(
                """
                UPDATE insurance_claims
                SET status = $1, reviewed_by = $2, reviewed_at = CURRENT_TIMESTAMP
                WHERE claim_id = $3
            """,
                review.decision.value,
                staff_id,
                claim_id,
                tenant_id,
            )

    return {
        "status": "reviewed",
        "claim_id": claim_id,
        "decision": review.decision.value,
        "reviewed_by": staff_id,
        "reviewed_at": datetime.now(),
    }


@app.post("/api/v1/administration/insurance/claims/{claim_id}/pay", dependencies=[Depends(require_permify("insurance_claim", "manage"))])
async def pay_claim(
    claim_id: str,
    db=Depends(lambda: db_pool),
    tenant_id: str = Header(..., alias="x-tenant-id"),
    keycloak_id: str = Header(..., alias="x-keycloak-id"),
    ledger_id: str = Header(..., alias="x-ledger-id"),
    mint_account_id: str = Header(..., alias="x-mint-account-id"),
    staff_id: str = Header(..., alias="x-staff-id"),
):
    """Process claim payment"""

    context = Context(
        tenant_id=tenant_id,
        keycloak_id=keycloak_id,
        ledger_id=ledger_id,
        mint_account_id=mint_account_id,
    )

    async with db.acquire() as conn:
        # Get claim details
        claim = await conn.fetchrow(
            """
            SELECT * FROM insurance_claims WHERE claim_id = $1 AND tenant_id = $2
        """,
            claim_id,
            tenant_id,
        )

        if not claim:
            raise_http_exception_handler(404, "Claim not found", "INS-INS-NOT-4040")

        if claim["status"] != "approved":
            raise_http_exception_handler(400, "Claim not approved", "INS-INS-BAD-4001")

        policy = await conn.fetchrow(
            """
            SELECT * FROM insurance_policies WHERE policy_id = $1 AND tenant_id = $2
        """,
            claim["policy_id"],
            tenant_id,
        )

        if policy["status"] != "active":
            raise_http_exception_handler(
                400, "Insurance policy is not active", "INS-INS-BAD-4001"
            )

        payment_service_adapter = PaymentServiceAdapter()

        payment = payment_service_adapter.process_payment(
            recipient=policy["customer_id"],
            amount=float(claim["approved_amount"]),
            note="INSURANCE CLAIM PAYOUT",
            context=context,
        )

        print(f"Payment response: {payment}")

        if payment.get("message", "") != "success":
            raise_http_exception_handler(
                500, "Payment processing failed", "INS-INS-INT-5001"
            )

        # Mark as paid
        await conn.execute(
            """
            UPDATE insurance_claims
            SET status = 'paid', paid_at = CURRENT_TIMESTAMP
            WHERE claim_id = $1 AND tenant_id = $2
        """,
            claim_id,
            tenant_id,
        )

    return {
        "status": "paid",
        "claim_id": claim_id,
        "amount": float(claim["approved_amount"]),
        "payment_reference": payment.get("reference"),
        "paid_at": datetime.now(),
    }


@app.get("/api/v1/insurance/claims/policy/{policy_id}", dependencies=[Depends(require_permify("insurance_claim", "view"))])
async def list_policy_claims(
    policy_id: str,
    db=Depends(lambda: db_pool),
    tenant_id: str = Header(..., alias="x-tenant-id"),
):
    """List claims for a policy"""
    async with db.acquire() as conn:
        rows = await conn.fetch(
            """
            SELECT * FROM insurance_claims
            WHERE policy_id = $1
            AND tenant_id = $2
            ORDER BY created_at DESC
        """,
            policy_id,
            tenant_id,
        )

        total_claimed = sum(float(row["claim_amount"]) for row in rows)
        total_paid = sum(
            float(row["approved_amount"] or 0)
            for row in rows
            if row["status"] == "paid"
        )

        return {
            "policy_id": policy_id,
            "claims": [dict(row) for row in rows],
            "total": len(rows),
            "total_claimed": total_claimed,
            "total_paid": total_paid,
        }


@app.post("/api/v1/system/insurance/premiums/record-payment/{policy_id}", dependencies=[Depends(require_permify("insurance_policy", "manage"))])
async def pay_premium(
    policy_id: str,
    payment: RecordPremiumPayment,
    db=Depends(lambda: db_pool),
    tenant_id: str = Header(..., alias="x-tenant-id"),
):
    """Record premium payment"""

    async with db.acquire() as conn:
        await conn.execute(
            """
            INSERT INTO premium_payments (
                payment_id, policy_id, amount, payment_date, payment_method, tenant_id
            ) VALUES ($1, $2, $3, $4, $5, $6)
        """,
            payment.transaction_id,
            policy_id,
            payment.amount,
            datetime.fromisoformat(payment.payment_date),
            payment.payment_method,
            tenant_id,
        )

    return {
        "status": "success",
        "reference": payment.transaction_id,
        "policy_id": policy_id,
        "amount": payment.amount,
        "paid_at": payment.payment_date,
    }


@app.get("/api/v1/insurance/premiums/policy/{policy_id}", dependencies=[Depends(require_permify("insurance_policy", "view"))])
async def list_premium_payments(
    policy_id: str,
    db=Depends(lambda: db_pool),
    tenant_id: str = Header(..., alias="x-tenant-id"),
):
    """List premium payments for policy"""
    async with db.acquire() as conn:
        rows = await conn.fetch(
            """
            SELECT * FROM premium_payments
            WHERE policy_id = $1
            AND tenant_id = $2
            ORDER BY payment_date DESC
        """,
            policy_id,
            tenant_id,
        )

        total_paid = sum(float(row["amount"]) for row in rows)

        return {
            "policy_id": policy_id,
            "payments": [dict(row) for row in rows],
            "total": len(rows),
            "total_paid": total_paid,
        }


@app.post("/api/v1/insurance/policies/{policy_id}/renew", dependencies=[Depends(require_permify("insurance_policy", "manage"))])
async def renew_policy(
    policy_id: str,
    duration_months: int,
    db=Depends(lambda: db_pool),
    tenant_id: str = Header(..., alias="x-tenant-id"),
):
    """Renew insurance policy"""
    async with db.acquire() as conn:
        # Get current policy
        policy = await conn.fetchrow(
            """
            SELECT end_date, premium_amount, duration_months
            FROM insurance_policies WHERE policy_id = $1 AND tenant_id = $2
        """,
            policy_id,
            tenant_id,
        )

        if not policy:
            raise_http_exception_handler(404, "Policy not found", "INS-INS-NOT-4040")

        # Calculate new end date and premium
        new_end_date = policy["end_date"] + timedelta(days=30 * duration_months)
        renewal_premium = (
            policy["premium_amount"] / policy["duration_months"] * duration_months
        ).quantize(Decimal("0.01"))

        # Update policy
        await conn.execute(
            """
            UPDATE insurance_policies
            SET end_date = $1, duration_months = duration_months + $2,
                premium_amount = premium_amount + $3, updated_at = CURRENT_TIMESTAMP
            WHERE policy_id = $4 AND tenant_id = $5
        """,
            new_end_date,
            duration_months,
            renewal_premium,
            policy_id,
            tenant_id,
        )

    return {
        "status": "renewed",
        "policy_id": policy_id,
        "new_end_date": new_end_date,
        "renewal_premium": float(renewal_premium),
    }



@app.get("/premium-payments", dependencies=[Depends(require_permify("insurance_policy", "view"))])
async def get_premium_payments(
    db=Depends(lambda: db_pool),
    tenant_id: str = Header(..., alias="x-tenant-id"),
    keycloak_id: str = Header(..., alias="x-keycloak-id"),
):
    async with db.acquire() as conn:
        payments = await conn.fetch("""
            SELECT p.id, p.policy_id, p.amount, p.payment_date, p.payment_method, p.status, p.transaction_reference, p.next_payment_date
            FROM premium_payments p
            JOIN insurance_policies pol ON p.policy_id = pol.policy_id
            WHERE pol.customer_id = $1 AND pol.tenant_id = $2
            ORDER BY p.payment_date DESC
        """, keycloak_id, tenant_id)
        return {"payments": [dict(p) for p in payments], "total": len(payments)}

@app.get("/claims", dependencies=[Depends(require_permify("insurance_claim", "view"))])
async def get_claims_root(
    db=Depends(lambda: db_pool),
    tenant_id: str = Header(..., alias="x-tenant-id"),
    keycloak_id: str = Header(..., alias="x-keycloak-id"),
):
    async with db.acquire() as conn:
        claims = await conn.fetch("""
            SELECT c.* FROM insurance_claims c
            JOIN insurance_policies pol ON c.policy_id = pol.policy_id
            WHERE pol.customer_id = $1 AND pol.tenant_id = $2
            ORDER BY c.created_at DESC
        """, keycloak_id, tenant_id)
        return {"claims": [dict(c) for c in claims], "total": len(claims)}

@app.post("/claims", status_code=201, dependencies=[Depends(require_permify("insurance_claim", "create"))])
async def create_claim_root(
    payload: dict,
    db=Depends(lambda: db_pool),
    tenant_id: str = Header(..., alias="x-tenant-id"),
    keycloak_id: str = Header(..., alias="x-keycloak-id"),
):
    async with db.acquire() as conn:
        claim_id = f"CLM{int(datetime.now().timestamp())}"
        await conn.execute("""
            INSERT INTO insurance_claims (claim_id, policy_id, claim_amount, incident_date, incident_description, status, tenant_id)
            VALUES ($1, $2, $3, $4, $5, 'submitted', $6)
        """, claim_id, payload.get("policy_id"), payload.get("claim_amount", 0), payload.get("incident_date"), payload.get("incident_description"), tenant_id)
        return {"status": "created", "claim_id": claim_id}

@app.post("/api/v1/policies/{policy_id}/cancel", dependencies=[Depends(require_permify("insurance_policy", "manage"))])
async def cancel_policy(
    policy_id: str,
    db=Depends(lambda: db_pool),
    tenant_id: str = Header(..., alias="x-tenant-id"),
):
    """Cancel insurance policy."""
    async with db.acquire() as conn:
        policy = await conn.fetchrow(
            "SELECT status FROM insurance_policies WHERE policy_id = $1 AND tenant_id = $2",
            policy_id, tenant_id,
        )
        if not policy:
            raise_http_exception_handler(404, "Policy not found", "INS-INS-NOT-4040")
        if policy["status"] == "cancelled":
            raise HTTPException(status_code=409, detail="Policy already cancelled")
        await conn.execute(
            "UPDATE insurance_policies SET status = 'cancelled', updated_at = CURRENT_TIMESTAMP WHERE policy_id = $1 AND tenant_id = $2",
            policy_id, tenant_id,
        )
    return {"status": "cancelled", "policy_id": policy_id}


@app.post("/api/v1/policies/{policy_id}/endorse", dependencies=[Depends(require_permify("insurance_policy", "manage"))])
async def endorse_policy(
    policy_id: str,
    endorsement: dict,
    db=Depends(lambda: db_pool),
    tenant_id: str = Header(..., alias="x-tenant-id"),
):
    """Endorse (amend) insurance policy."""
    async with db.acquire() as conn:
        policy = await conn.fetchrow(
            "SELECT * FROM insurance_policies WHERE policy_id = $1 AND tenant_id = $2",
            policy_id, tenant_id,
        )
        if not policy:
            raise_http_exception_handler(404, "Policy not found", "INS-INS-NOT-4040")
        if policy["status"] not in ("active", "draft"):
            raise HTTPException(status_code=409, detail="Can only endorse active or draft policies")
        await conn.execute("""
            CREATE TABLE IF NOT EXISTS policy_endorsements (
                id SERIAL PRIMARY KEY,
                policy_id VARCHAR(50) NOT NULL,
                tenant_id VARCHAR(50) NOT NULL,
                endorsement_data JSONB NOT NULL,
                created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
            )
        """)
        await conn.execute(
            "INSERT INTO policy_endorsements (policy_id, tenant_id, endorsement_data) VALUES ($1, $2, $3)",
            policy_id, tenant_id, json.dumps(endorsement),
        )
    return {"status": "endorsed", "policy_id": policy_id}


if __name__ == "__main__":
    uvicorn.run("main:app", host="0.0.0.0", port=int(os.getenv("PORT", 8016)), workers=int(os.environ.get("UVICORN_WORKERS", "4")))

# ---------------------------------------------------------------------------
# W35-B: mobile-app insurance_service.dart premium-payments routes.
# GET/POST /insurance/api/v1/insurance/premium-payments (gateway strips
# /insurance). GET delegates to the same customer-scoped query as
# /premium-payments; POST records a payment with Idempotency-Key replay
# (money path), policy ownership check (404), amount validation (422).
# ---------------------------------------------------------------------------
import uuid as _uuid
from datetime import datetime as _dt, timezone as _tz


@app.get("/api/v1/insurance/premium-payments", dependencies=[Depends(require_permify("insurance_policy", "view"))])
async def w35b_list_premium_payments(
    db=Depends(lambda: db_pool),
    tenant_id: str = Header(..., alias="x-tenant-id"),
    keycloak_id: str = Header(..., alias="x-keycloak-id"),
):
    try:
        async with db.acquire() as conn:
            payments = await conn.fetch("""
                SELECT p.id, p.payment_id, p.policy_id, p.amount, p.payment_date, p.payment_method, p.status, p.transaction_reference, p.next_payment_date
                FROM premium_payments p
                JOIN insurance_policies pol ON p.policy_id = pol.policy_id
                WHERE pol.customer_id = $1 AND pol.tenant_id = $2
                ORDER BY p.payment_date DESC
            """, keycloak_id, tenant_id)
    except Exception as exc:
        raise HTTPException(status_code=503, detail="insurance store unavailable")
    out = []
    for p in payments:
        row = dict(p)
        for k, v in row.items():
            if isinstance(v, _dt):
                row[k] = v.isoformat()
        out.append(row)
    return {"payments": out, "total": len(out)}


@app.post("/api/v1/insurance/premium-payments", status_code=201, dependencies=[Depends(require_permify("insurance_policy", "update"))])
async def w35b_make_premium_payment(
    payload: dict,
    db=Depends(lambda: db_pool),
    tenant_id: str = Header(..., alias="x-tenant-id"),
    keycloak_id: str = Header(..., alias="x-keycloak-id"),
    idempotency_key: str = Header(None, alias="Idempotency-Key"),
):
    policy_id = (payload or {}).get("policy_id")
    amount = (payload or {}).get("amount")
    payment_method = (payload or {}).get("payment_method") or "unspecified"
    if not policy_id:
        raise HTTPException(status_code=422, detail="policy_id is required")
    try:
        amount = float(amount)
    except (TypeError, ValueError):
        raise HTTPException(status_code=422, detail="amount must be a number")
    if amount <= 0:
        raise HTTPException(status_code=422, detail="amount must be > 0")
    payment_id = f"PMT{_uuid.uuid4().hex[:16].upper()}"
    try:
        async with db.acquire() as conn:
            # Idempotent replay: same Idempotency-Key returns the original payment.
            if idempotency_key:
                existing = await conn.fetchrow(
                    "SELECT * FROM premium_payments WHERE tenant_id = $1 AND transaction_reference = $2",
                    tenant_id, idempotency_key,
                )
                if existing:
                    row = dict(existing)
                    for k, v in row.items():
                        if isinstance(v, _dt):
                            row[k] = v.isoformat()
                    return row
            policy = await conn.fetchrow(
                "SELECT policy_id FROM insurance_policies WHERE policy_id = $1 AND customer_id = $2 AND tenant_id = $3",
                policy_id, keycloak_id, tenant_id,
            )
            if not policy:
                raise HTTPException(status_code=404, detail="policy not found")
            now = _dt.now(_tz.utc).replace(tzinfo=None)
            await conn.execute(
                """
                INSERT INTO premium_payments (
                    payment_id, policy_id, amount, payment_date, payment_method, tenant_id, status, transaction_reference
                ) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
                """,
                payment_id, policy_id, amount, now, payment_method, tenant_id, "completed",
                idempotency_key or payment_id,
            )
    except HTTPException:
        raise
    except Exception as exc:
        raise HTTPException(status_code=503, detail="insurance store unavailable")
    return {
        "payment_id": payment_id,
        "policy_id": policy_id,
        "amount": amount,
        "payment_date": now.isoformat(),
        "payment_method": payment_method,
        "status": "completed",
        "transaction_reference": idempotency_key or payment_id,
    }
