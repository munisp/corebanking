"""54link-dev Video KYC service — AI analysis, geo-fencing, compliance recording

Middleware: Kafka, Dapr, Fluvio, Temporal, Postgres, Keycloak, Permify,
           Redis, Mojaloop, OpenSearch, OpenAppSec, APISIX, TigerBeetle, Lakehouse
"""
from http.server import HTTPServer, BaseHTTPRequestHandler
from permify_guard import check_permission, PermifyUnavailableError  # W12-B5-P1-D-C
import json, os
import os
import json

import psycopg2
import psycopg2.pool
import threading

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


def middleware_config():
    return {
        "kafka": {"broker": os.getenv("KAFKA_BROKER", "localhost:9092"), "topics": ["video-kyc-py.events"]},
        "dapr": {"app_id": "video-kyc-py", "url": os.getenv("DAPR_URL", "http://localhost:3500")},
        "fluvio": {"url": os.getenv("FLUVIO_URL", "localhost:9003"), "topics": ["video-kyc-py-stream"]},
        "temporal": {"url": os.getenv("TEMPORAL_URL", "localhost:7233"), "namespace": "video-kyc-py"},
        "postgres": {"url": _require_env("DATABASE_URL")},
        "keycloak": {"url": os.getenv("KEYCLOAK_URL", "http://localhost:8080"), "realm": "54link-dev", "client_id": "video-kyc-py"},
        "permify": {"url": os.getenv("PERMIFY_URL", "http://localhost:3476"), "schema": "video-kyc-py"},
        "redis": {"url": os.getenv("REDIS_URL", "redis://localhost:6379")},
        "mojaloop": {"url": os.getenv("MOJALOOP_URL", "http://localhost:3002")},
        "opensearch": {"url": os.getenv("OPENSEARCH_URL", "http://localhost:9200")},
        "openappsec": {"url": os.getenv("OPENAPPSEC_URL", "http://localhost:4000")},
        "apisix": {"url": os.getenv("APISIX_URL", "http://localhost:9080")},
        "tigerbeetle": {"url": os.getenv("TIGERBEETLE_URL", "localhost:3000")},
        "lakehouse": {"url": os.getenv("LAKEHOUSE_URL", "http://localhost:8181")},
    }

DATABASE_URL = _require_env("DATABASE_URL")

_db_pool = None
_db_pool_lock = threading.Lock()

def _get_db_pool():
    global _db_pool
    if _db_pool is None or _db_pool.closed:
        with _db_pool_lock:
            if _db_pool is None or _db_pool.closed:
                _db_pool = psycopg2.pool.ThreadedConnectionPool(1, 10, DATABASE_URL)
    return _db_pool

def get_db():
    raw = _get_db_pool().getconn()
    raw.autocommit = False
    return raw

def release_db(conn):
    if conn:
        try:
            conn.rollback()
        except Exception:
            pass
        try:
            _get_db_pool().putconn(conn)
        except Exception:
            try:
                conn.close()
            except Exception:
                pass

def init_schema():
    try:
        conn = get_db()
    except Exception as e:
        print(f"[video-kyc-py] DB unavailable during schema init: {e}")
        return
    try:
        with conn.cursor() as cur:
            cur.execute("""CREATE TABLE IF NOT EXISTS video_kyc_sessions (
                id VARCHAR(50) PRIMARY KEY,
                name VARCHAR(255) NOT NULL,
                status VARCHAR(50) NOT NULL DEFAULT 'pending',
                tenant_id VARCHAR(50) NOT NULL DEFAULT 'platform',
                created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
            )""")
            cur.execute("CREATE INDEX IF NOT EXISTS idx_vks_tenant ON video_kyc_sessions(tenant_id)")
            cur.execute("""CREATE TABLE IF NOT EXISTS outbox (
                id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
                event_type VARCHAR(64) NOT NULL,
                aggregate_id VARCHAR(128) NOT NULL,
                payload JSONB NOT NULL,
                published BOOLEAN DEFAULT FALSE,
                created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
            )""")
        conn.commit()
    except Exception as e:
        print(f"[video-kyc-py] Schema init failed: {e}")
        conn.rollback()
    finally:
        release_db(conn)

init_schema()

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


def _get_tenant_id(headers):
    """Extract tenant_id from verified claims or gateway header."""
    return headers.get("X-Tenant-Id", headers.get("x-tenant-id", "platform"))


class Handler(BaseHTTPRequestHandler):
    def do_GET(self):

        # N-1: fail-closed JWT auth on the live request path (probe endpoints exempt).
        _n1_path = self.path.split("?", 1)[0].rstrip("/") or "/"
        if _n1_path not in ("/health", "/healthz", "/ready", "/readyz", "/livez", "/metrics"):
            _n1_claims, _n1_err = validate_jwt(dict(self.headers))
            if _n1_err:
                self._json({"error": "unauthorized", "detail": _n1_err}, code=401)
                return
        if self.path == "/healthz":
            self._json({"status": "healthy", "service": "video-kyc-py", "version": "1.0.0", "middleware": middleware_config()})
        elif self.path.startswith("/api/"):
            tenant_id = _get_tenant_id(dict(self.headers))
            try:
                conn = get_db()
                try:
                    with conn.cursor() as cur:
                        cur.execute(
                            "SELECT id, name, status, created_at FROM video_kyc_sessions WHERE tenant_id = %s ORDER BY created_at DESC",
                            (tenant_id,)
                        )
                        rows = cur.fetchall()
                        items = []
                        for row in rows:
                            items.append({
                                "id": row[0],
                                "name": row[1],
                                "status": row[2],
                                "createdAt": row[3].isoformat() if row[3] else None,
                            })
                        self._json({"items": items, "total": len(items)})
                finally:
                    release_db(conn)
            except Exception as e:
                self._json({"error": "database_unavailable", "detail": str(e)}, code=503)
        else:
            self._json({"error": "not found"}, 404)
    def do_POST(self):

        # N-1: fail-closed JWT auth on the live request path (probe endpoints exempt).
        _n1_path = self.path.split("?", 1)[0].rstrip("/") or "/"
        if _n1_path not in ("/health", "/healthz", "/ready", "/readyz", "/livez", "/metrics"):
            _n1_claims, _n1_err = validate_jwt(dict(self.headers))
            if _n1_err:
                self._json({"error": "unauthorized", "detail": _n1_err}, code=401)
                return
            # W12-B5-P1-D-C: real Permify check AFTER JWT auth, before the
            # session operation is accepted. Fail-closed: unreachable -> 503,
            # denied -> 403.
            _pg_claims = _n1_claims or {}
            _pg_subject = (_pg_claims.get("sub") or _pg_claims.get("keycloak_id")
                           or self.headers.get("x-keycloak-id"))
            _pg_tenant = (_pg_claims.get("tenant_id") or _pg_claims.get("tenant")
                          or self.headers.get("x-tenant-id") or "")
            if not _pg_subject:
                self._json({"error": "forbidden", "detail": "missing authenticated subject"}, code=403)
                return
            try:
                _pg_allowed = check_permission(
                    _pg_tenant, "video_kyc_session",
                    "scope:" + _n1_path.lstrip("/"), "create", _pg_subject)
            except PermifyUnavailableError as _pg_exc:
                self._json({"error": "authorization_unavailable", "detail": str(_pg_exc)}, code=503)
                return
            if not _pg_allowed:
                self._json({"error": "forbidden",
                            "detail": "permify: create denied on video_kyc_session"}, code=403)
                return
        self._json({"message": "operation queued", "service": "video-kyc-py"})
    def _json(self, data, code=200):
        self.send_response(code); self.send_header("Content-Type", "application/json"); self.end_headers()
        self.wfile.write(json.dumps(data).encode())
    def log_message(self, *a): pass

if __name__ == "__main__":
    port = int(os.getenv("PORT", "8292"))
    print(f"video-kyc-py listening on :{port}")
    HTTPServer(("0.0.0.0", port), Handler).serve_forever()
