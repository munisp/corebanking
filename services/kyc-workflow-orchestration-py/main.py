"""
kyc-workflow-orchestration-py — KYC pipeline orchestration with PostgreSQL persistence.

Pipeline stages:
  document_upload → verification → screening → decision

Port: 8137

Required environment variables:
  DATABASE_URL — PostgreSQL DSN
"""

import json
import logging
import os
import socket
import struct
import threading
import time
import uuid
from datetime import datetime, timezone
from http.server import BaseHTTPRequestHandler, HTTPServer
from urllib.parse import urlparse
from urllib.request import Request, urlopen

import psycopg2

logging.basicConfig(level=logging.INFO, format="%(asctime)s [%(name)s] %(message)s")
logger = logging.getLogger("kyc-workflow-orchestration-py")

SERVICE_NAME = "kyc-workflow-orchestration-py"
DATABASE_URL = os.environ.get("DATABASE_URL", "postgres://postgres:postgres@localhost:5432/kyc_workflow_orchestration_py")
PORT = int(os.environ.get("PORT", "8137"))

VIDEO_KYC_URL = os.environ.get("VIDEO_KYC_URL", "http://video-kyc-py:8292")
KYC_SCREENING_URL = os.environ.get("KYC_SCREENING_URL", "http://kyc-aml-screening-py:9522")

# ── Observability ──
_request_count = 0
_error_count = 0
_start_time = time.time()
_metrics_lock = threading.Lock()


def inc_requests():
    global _request_count
    with _metrics_lock:
        _request_count += 1


def inc_errors():
    global _error_count
    with _metrics_lock:
        _error_count += 1


# ── Database ──
_db_conn = None


def get_db():
    global _db_conn
    if _db_conn is None or _db_conn.closed:
        _db_conn = psycopg2.connect(DATABASE_URL)
        _db_conn.autocommit = True
    return _db_conn


def ensure_schema():
    conn = get_db()
    with conn.cursor() as cur:
        cur.execute("""
            CREATE TABLE IF NOT EXISTS kyc_cases (
                id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
                tenant_id TEXT NOT NULL,
                customer_id TEXT NOT NULL,
                status TEXT NOT NULL DEFAULT 'document_upload'
                    CHECK (status IN ('document_upload','verification','screening','decision','approved','rejected')),
                current_stage TEXT NOT NULL DEFAULT 'document_upload',
                document_type TEXT,
                document_number TEXT,
                verified_name TEXT,
                risk_score INT DEFAULT 0,
                risk_level TEXT DEFAULT 'low',
                pep_check BOOLEAN DEFAULT FALSE,
                sanctions_check BOOLEAN DEFAULT FALSE,
                adverse_media_check BOOLEAN DEFAULT FALSE,
                decision_reason TEXT,
                reviewer_id TEXT,
                reviewed_at TIMESTAMPTZ,
                created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
                updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
            )
        """)
        cur.execute("""
            CREATE TABLE IF NOT EXISTS kyc_stage_events (
                id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
                case_id UUID NOT NULL REFERENCES kyc_cases(id) ON DELETE CASCADE,
                tenant_id TEXT NOT NULL,
                stage TEXT NOT NULL,
                event_type TEXT NOT NULL,
                actor_id TEXT,
                details TEXT,
                external_service TEXT,
                external_response TEXT,
                created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
            )
        """)
        cur.execute("CREATE INDEX IF NOT EXISTS idx_cases_tenant ON kyc_cases(tenant_id, status)")
        cur.execute("CREATE INDEX IF NOT EXISTS idx_cases_customer ON kyc_cases(tenant_id, customer_id)")
        cur.execute("CREATE INDEX IF NOT EXISTS idx_events_case ON kyc_stage_events(case_id, created_at)")
    logger.info("Schema initialized")


# ── Inter-service HTTP client ──

def call_service(method, url, body=None, timeout=15):
    data = json.dumps(body).encode() if body else None
    req = Request(url, data=data, method=method)
    req.add_header("Content-Type", "application/json")
    try:
        with urlopen(req, timeout=timeout) as resp:
            return json.loads(resp.read().decode())
    except Exception as e:
        logger.warning(f"[inter-service] {method} {url} failed: {e}")
        return None


def call_video_kyc(image_data, session_id):
    return call_service("POST", f"{VIDEO_KYC_URL}/v1/video-kyc/check", {
        "image": image_data, "session_id": session_id,
    })


def call_screening(name, dob, nationality):
    return call_service("POST", f"{KYC_SCREENING_URL}/v1/screen", {
        "entity_name": name, "dob": dob, "nationality": nationality,
    })


# ── Helpers ──

def tenant_id(headers):
    t = headers.get("X-Tenant-ID", "")
    return t if t else "default"


def fail_closed(handler_self, err):
    logger.error(f"DB error (fail-closed): {err}")
    handler_self.respond(503, {"error": "service_unavailable", "detail": str(err)})


# ── Handler ──

class Handler(BaseHTTPRequestHandler):
    def log_message(self, format, *args):
        logger.info(f"{self.command} {self.path} {args[0] if args else ''}")

    def respond(self, code, data):
        if code >= 400:
            inc_errors()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("X-Trace-Id", f"{int(time.time()*1000)}-{os.getpid()}")
        self.end_headers()
        self.wfile.write(json.dumps(data, default=str).encode())

    def _read_body(self):
        length = int(self.headers.get("Content-Length", 0))
        if length > 0:
            return json.loads(self.rfile.read(length).decode("utf-8", "replace"))
        return {}

    def do_GET(self):
        trace_id = f"{int(time.time()*1000)}-{os.getpid()}"
        logger.info(f"[{SERVICE_NAME}] {self.command} {self.path} trace={trace_id}")
        inc_requests()
        path = urlparse(self.path).path
        tid = tenant_id(dict(self.headers))

        if path == "/healthz":
            try:
                db = get_db()
                with db.cursor() as cur:
                    cur.execute("SELECT 1")
                pg = "connected"
            except Exception:
                pg = "unavailable"
            self.respond(200, {
                "status": "healthy", "service": SERVICE_NAME, "version": "1.0.0",
                "db": pg, "uptime_secs": round(time.time() - _start_time),
            })
            return
        if path == "/readyz":
            try:
                db = get_db()
                with db.cursor() as cur:
                    cur.execute("SELECT 1")
                self.respond(200, {"status": "ready"})
            except Exception as e:
                self.respond(503, {"status": "not ready", "error": str(e)})
            return
        if path == "/livez":
            self.respond(200, {"status": "alive"})
            return
        if path == "/metrics":
            body = (
                f'# HELP requests_total Total requests\n'
                f'# TYPE requests_total counter\n'
                f'requests_total{{service="{SERVICE_NAME}"}} {_request_count}\n'
                f'# HELP errors_total Total errors\n'
                f'# TYPE errors_total counter\n'
                f'errors_total{{service="{SERVICE_NAME}"}} {_error_count}\n'
            )
            self.send_response(200)
            self.send_header("Content-Type", "text/plain")
            self.end_headers()
            self.wfile.write(body.encode())
            return

        if path.startswith("/v1/cases/"):
            parts = path[len("/v1/cases/"):].split("/")
            case_id = parts[0]
            if len(parts) > 1 and parts[1] == "events":
                self._get_case_events(case_id, tid)
                return
            self._get_case(case_id, tid)
            return

        if path == "/v1/cases":
            self._list_cases(tid)
            return

        self.respond(404, {"error": "not_found", "path": path})

    def do_POST(self):
        trace_id = f"{int(time.time()*1000)}-{os.getpid()}"
        logger.info(f"[{SERVICE_NAME}] {self.command} {self.path} trace={trace_id}")
        inc_requests()
        path = urlparse(self.path).path
        tid = tenant_id(dict(self.headers))
        body = self._read_body()

        if path == "/v1/cases":
            self._create_case(body, tid)
        elif path == "/v1/cases/upload":
            self._upload_documents(body, tid)
        elif path == "/v1/cases/verify":
            self._run_verification(body, tid)
        elif path == "/v1/cases/screen":
            self._run_screening(body, tid)
        elif path == "/v1/cases/decide":
            self._make_decision(body, tid)
        else:
            self.respond(404, {"error": "not_found", "path": path})

    # ── Case operations ──

    def _create_case(self, body, tid):
        customer_id = body.get("customerId", "")
        if not customer_id:
            self.respond(400, {"error": "customerId required"})
            return
        doc_type = body.get("documentType", "")
        doc_number = body.get("documentNumber", "")
        try:
            db = get_db()
            with db.cursor() as cur:
                cur.execute("""
                    INSERT INTO kyc_cases (tenant_id, customer_id, document_type, document_number, status, current_stage)
                    VALUES (%s, %s, %s, %s, 'document_upload', 'document_upload')
                    RETURNING id, created_at
                """, (tid, customer_id, doc_type, doc_number))
                row = cur.fetchone()
                case_id, created_at = row[0], row[1]
                cur.execute("""
                    INSERT INTO kyc_stage_events (case_id, tenant_id, stage, event_type, details)
                    VALUES (%s, %s, 'document_upload', 'case_created', 'KYC case created')
                """, (case_id, tid))
            self.respond(201, {"id": str(case_id), "customerId": customer_id, "status": "document_upload", "createdAt": created_at.isoformat()})
        except Exception as e:
            fail_closed(self, e)

    def _get_case(self, case_id, tid):
        try:
            db = get_db()
            with db.cursor() as cur:
                cur.execute("""
                    SELECT id, customer_id, status, current_stage, document_type, document_number,
                           verified_name, risk_score, risk_level, pep_check, sanctions_check,
                           adverse_media_check, decision_reason, reviewer_id, reviewed_at, created_at, updated_at
                    FROM kyc_cases
                    WHERE id = %s AND tenant_id = %s
                """, (case_id, tid))
                row = cur.fetchone()
            if not row:
                self.respond(404, {"error": "case not found"})
                return
            self.respond(200, {
                "id": str(row[0]), "customerId": row[1], "status": row[2], "currentStage": row[3],
                "documentType": row[4], "documentNumber": row[5], "verifiedName": row[6],
                "riskScore": row[7], "riskLevel": row[8], "pepCheck": row[9],
                "sanctionsCheck": row[10], "adverseMediaCheck": row[11],
                "decisionReason": row[12], "reviewerId": row[13],
                "reviewedAt": row[14].isoformat() if row[14] else None,
                "createdAt": row[15].isoformat(), "updatedAt": row[16].isoformat(),
            })
        except Exception as e:
            fail_closed(self, e)

    def _list_cases(self, tid):
        try:
            db = get_db()
            with db.cursor() as cur:
                cur.execute("""
                    SELECT id, customer_id, status, current_stage, created_at
                    FROM kyc_cases
                    WHERE tenant_id = %s
                    ORDER BY created_at DESC
                    LIMIT 100
                """, (tid,))
                rows = cur.fetchall()
            cases = []
            for row in rows:
                cases.append({
                    "id": str(row[0]), "customerId": row[1], "status": row[2],
                    "currentStage": row[3], "createdAt": row[4].isoformat(),
                })
            self.respond(200, {"cases": cases, "total": len(cases)})
        except Exception as e:
            fail_closed(self, e)

    def _get_case_events(self, case_id, tid):
        try:
            db = get_db()
            with db.cursor() as cur:
                cur.execute("""
                    SELECT stage, event_type, actor_id, details, external_service, external_response, created_at
                    FROM kyc_stage_events
                    WHERE case_id = %s AND tenant_id = %s
                    ORDER BY created_at ASC
                """, (case_id, tid))
                rows = cur.fetchall()
            events = []
            for row in rows:
                events.append({
                    "stage": row[0], "eventType": row[1], "actorId": row[2],
                    "details": row[3], "externalService": row[4],
                    "externalResponse": row[5], "createdAt": row[6].isoformat(),
                })
            self.respond(200, {"events": events, "total": len(events)})
        except Exception as e:
            fail_closed(self, e)

    # ── Stage transitions ──

    def _upload_documents(self, body, tid):
        case_id = body.get("caseId", "")
        doc_type = body.get("documentType", "")
        doc_number = body.get("documentNumber", "")
        if not case_id:
            self.respond(400, {"error": "caseId required"})
            return
        try:
            db = get_db()
            with db.cursor() as cur:
                cur.execute("""
                    UPDATE kyc_cases
                    SET document_type = %s, document_number = %s, updated_at = NOW()
                    WHERE id = %s AND tenant_id = %s AND status = 'document_upload'
                """, (doc_type, doc_number, case_id, tid))
                if cur.rowcount == 0:
                    self.respond(409, {"error": "case not in document_upload stage or not found"})
                    return
                cur.execute("""
                    INSERT INTO kyc_stage_events (case_id, tenant_id, stage, event_type, details)
                    VALUES (%s, %s, 'document_upload', 'documents_uploaded', %s)
                """, (case_id, tid, f"Document type: {doc_type}"))
            self.respond(200, {"caseId": case_id, "status": "document_upload", "note": "documents recorded"})
        except Exception as e:
            fail_closed(self, e)

    def _run_verification(self, body, tid):
        case_id = body.get("caseId", "")
        if not case_id:
            self.respond(400, {"error": "caseId required"})
            return
        try:
            db = get_db()
            with db.cursor() as cur:
                cur.execute("""
                    SELECT status, current_stage, customer_id, document_type, document_number
                    FROM kyc_cases
                    WHERE id = %s AND tenant_id = %s
                """, (case_id, tid))
                row = cur.fetchone()
            if not row:
                self.respond(404, {"error": "case not found"})
                return
            status, stage = row[0], row[1]
            if status != "document_upload":
                self.respond(409, {"error": f"case is in {status} stage, expected document_upload"})
                return

            # Call video-kyc service if available
            vk_resp = call_video_kyc(body.get("imageData", ""), case_id)
            vk_note = json.dumps(vk_resp) if vk_resp else "video-kyc service unavailable"

            verified_name = body.get("verifiedName", "")
            with db.cursor() as cur:
                cur.execute("""
                    UPDATE kyc_cases
                    SET status = 'verification', current_stage = 'verification',
                        verified_name = %s, updated_at = NOW()
                    WHERE id = %s AND tenant_id = %s
                """, (verified_name, case_id, tid))
                cur.execute("""
                    INSERT INTO kyc_stage_events (case_id, tenant_id, stage, event_type, details, external_service, external_response)
                    VALUES (%s, %s, 'verification', 'verification_started', %s, 'video-kyc-py', %s)
                """, (case_id, tid, f"Verified name: {verified_name}", vk_note))
            self.respond(200, {"caseId": case_id, "status": "verification", "videoKycResponse": vk_resp})
        except Exception as e:
            fail_closed(self, e)

    def _run_screening(self, body, tid):
        case_id = body.get("caseId", "")
        if not case_id:
            self.respond(400, {"error": "caseId required"})
            return
        try:
            db = get_db()
            with db.cursor() as cur:
                cur.execute("""
                    SELECT status, current_stage, verified_name, document_type
                    FROM kyc_cases
                    WHERE id = %s AND tenant_id = %s
                """, (case_id, tid))
                row = cur.fetchone()
            if not row:
                self.respond(404, {"error": "case not found"})
                return
            status, stage = row[0], row[1]
            if status != "verification":
                self.respond(409, {"error": f"case is in {status} stage, expected verification"})
                return

            # Call screening service if available
            sc_resp = call_screening(row[2] or "", body.get("dob", ""), body.get("nationality", "NGA"))
            sc_note = json.dumps(sc_resp) if sc_resp else "screening service unavailable"

            pep = sc_resp.get("pep", False) if sc_resp else False
            sanctions = sc_resp.get("sanctions", False) if sc_resp else False
            adverse = sc_resp.get("adverseMedia", False) if sc_resp else False
            risk_score = sc_resp.get("riskScore", 0) if sc_resp else 0
            risk_level = "high" if risk_score > 70 else ("medium" if risk_score > 40 else "low")

            with db.cursor() as cur:
                cur.execute("""
                    UPDATE kyc_cases
                    SET status = 'screening', current_stage = 'screening',
                        pep_check = %s, sanctions_check = %s, adverse_media_check = %s,
                        risk_score = %s, risk_level = %s, updated_at = NOW()
                    WHERE id = %s AND tenant_id = %s
                """, (pep, sanctions, adverse, risk_score, risk_level, case_id, tid))
                cur.execute("""
                    INSERT INTO kyc_stage_events (case_id, tenant_id, stage, event_type, details, external_service, external_response)
                    VALUES (%s, %s, 'screening', 'screening_completed', %s, 'kyc-aml-screening-py', %s)
                """, (case_id, tid, f"Risk: {risk_level} ({risk_score})", sc_note))
            self.respond(200, {"caseId": case_id, "status": "screening", "riskLevel": risk_level, "screeningResponse": sc_resp})
        except Exception as e:
            fail_closed(self, e)

    def _make_decision(self, body, tid):
        case_id = body.get("caseId", "")
        decision = body.get("decision", "")
        reviewer_id = body.get("reviewerId", "")
        reason = body.get("reason", "")
        if not case_id or decision not in ("approved", "rejected"):
            self.respond(400, {"error": "caseId and decision (approved|rejected) required"})
            return
        try:
            db = get_db()
            with db.cursor() as cur:
                cur.execute("""
                    SELECT status, current_stage
                    FROM kyc_cases
                    WHERE id = %s AND tenant_id = %s
                """, (case_id, tid))
                row = cur.fetchone()
            if not row:
                self.respond(404, {"error": "case not found"})
                return
            status, stage = row[0], row[1]
            if status != "screening":
                self.respond(409, {"error": f"case is in {status} stage, expected screening"})
                return

            with db.cursor() as cur:
                cur.execute("""
                    UPDATE kyc_cases
                    SET status = %s, current_stage = 'decision',
                        decision_reason = %s, reviewer_id = %s, reviewed_at = NOW(),
                        updated_at = NOW()
                    WHERE id = %s AND tenant_id = %s
                """, (decision, reason, reviewer_id, case_id, tid))
                cur.execute("""
                    INSERT INTO kyc_stage_events (case_id, tenant_id, stage, event_type, actor_id, details)
                    VALUES (%s, %s, 'decision', %s, %s, %s)
                """, (case_id, tid, f"decision_{decision}", reviewer_id, reason))
            self.respond(200, {"caseId": case_id, "status": decision, "reviewerId": reviewer_id, "reason": reason})
        except Exception as e:
            fail_closed(self, e)


# ── Graceful Shutdown ──
_server = None
_shutdown_event = threading.Event()


def shutdown_handler(signum, frame):
    logger.info("Shutdown signal received")
    _shutdown_event.set()
    if _server:
        threading.Thread(target=_server.shutdown).start()


import signal
signal.signal(signal.SIGTERM, shutdown_handler)
signal.signal(signal.SIGINT, shutdown_handler)


if __name__ == "__main__":
    ensure_schema()
    _server = HTTPServer(("0.0.0.0", PORT), Handler)
    logger.info(f"{SERVICE_NAME} listening on :{PORT}")
    _server.serve_forever()
