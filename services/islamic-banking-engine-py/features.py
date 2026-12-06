"""
Islamic Banking Engine Features (W16-I1)
Features 7-9: Zakat Calculator, Sharia Compliance Screening, AAOIFI Accounting Report
"""

import os
import json
import uuid
import logging
from datetime import datetime, date, timedelta
from decimal import Decimal, ROUND_HALF_UP
from typing import Optional, Dict, Any, List

import psycopg2
import psycopg2.extras
from fastapi import HTTPException, Header
from pydantic import BaseModel

from main import app, get_db, _schema_ready, logger, SERVICE_NAME

# ============================================================
# SCHEMA INITIALIZATION (called from main.init_schema)
# ============================================================

def init_feature_tables(conn):
    with conn.cursor() as cur:
        # Feature 7: Zakat
        cur.execute("""CREATE TABLE IF NOT EXISTS zakat_nisab_thresholds (
            id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
            tenant_id UUID NOT NULL,
            asset_type VARCHAR(50) NOT NULL,
            threshold_amount DECIMAL(15,2) NOT NULL,
            currency VARCHAR(3) NOT NULL DEFAULT 'NGN',
            effective_date DATE NOT NULL,
            created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
        )""")
        cur.execute("""CREATE TABLE IF NOT EXISTS zakat_eligible_balances (
            id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
            tenant_id UUID NOT NULL,
            account_id VARCHAR(128) NOT NULL,
            account_type VARCHAR(50) NOT NULL,
            balance_amount DECIMAL(15,2) NOT NULL,
            valuation_date DATE NOT NULL,
            is_eligible BOOLEAN NOT NULL DEFAULT TRUE,
            created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
        )""")
        cur.execute("""CREATE TABLE IF NOT EXISTS zakat_reports (
            id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
            tenant_id UUID NOT NULL,
            report_period_start DATE NOT NULL,
            report_period_end DATE NOT NULL,
            total_eligible_amount DECIMAL(15,2) NOT NULL,
            nisab_threshold DECIMAL(15,2) NOT NULL,
            zakat_rate DECIMAL(5,4) NOT NULL DEFAULT 0.0250,
            zakat_due DECIMAL(15,2) NOT NULL,
            status VARCHAR(50) NOT NULL DEFAULT 'draft',
            created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
        )""")
        cur.execute("CREATE INDEX IF NOT EXISTS idx_zakat_balances_tenant ON zakat_eligible_balances(tenant_id, valuation_date)")
        cur.execute("CREATE INDEX IF NOT EXISTS idx_zakat_reports_tenant ON zakat_reports(tenant_id, report_period_end)")

        # Feature 8: Sharia Compliance Screening
        cur.execute("""CREATE TABLE IF NOT EXISTS sharia_screening_rules (
            id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
            tenant_id UUID NOT NULL,
            rule_name VARCHAR(255) NOT NULL,
            rule_type VARCHAR(50) NOT NULL,
            sector_code VARCHAR(50),
            max_interest_ratio DECIMAL(5,4),
            max_debt_ratio DECIMAL(5,4),
            is_active BOOLEAN NOT NULL DEFAULT TRUE,
            created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
        )""")
        cur.execute("""CREATE TABLE IF NOT EXISTS counterparty_screenings (
            id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
            tenant_id UUID NOT NULL,
            counterparty_name VARCHAR(255) NOT NULL,
            counterparty_id VARCHAR(128) NOT NULL,
            sector VARCHAR(100) NOT NULL,
            interest_income_ratio DECIMAL(5,4),
            total_debt_ratio DECIMAL(5,4),
            screening_result VARCHAR(50) NOT NULL,
            failed_rules JSONB,
            screened_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
            created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
        )""")
        cur.execute("CREATE INDEX IF NOT EXISTS idx_screenings_tenant ON counterparty_screenings(tenant_id, counterparty_id)")

        # Feature 9: AAOIFI Accounting
        cur.execute("""CREATE TABLE IF NOT EXISTS aaoifi_accounting_entries (
            id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
            tenant_id UUID NOT NULL,
            contract_type VARCHAR(50) NOT NULL,
            contract_id VARCHAR(128) NOT NULL,
            entry_type VARCHAR(50) NOT NULL,
            amount DECIMAL(15,2) NOT NULL,
            period_start DATE NOT NULL,
            period_end DATE NOT NULL,
            created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
        )""")
        cur.execute("CREATE INDEX IF NOT EXISTS idx_aaoifi_tenant ON aaoifi_accounting_entries(tenant_id, contract_type, period_end)")
    conn.commit()
    logger.info("Feature tables initialized")


# ============================================================
# FEATURE 7: ZAKAT CALCULATOR
# ============================================================

class ZakatNisabThresholdCreate(BaseModel):
    asset_type: str
    threshold_amount: float
    currency: str = "NGN"
    effective_date: str

class ZakatEligibleBalanceCreate(BaseModel):
    account_id: str
    account_type: str
    balance_amount: float
    valuation_date: str
    is_eligible: bool = True

class ZakatCalculateRequest(BaseModel):
    period_end: Optional[str] = None
    nisab_threshold: Optional[float] = None

@app.post("/api/v1/zakat/nisab", status_code=201)
def create_nisab_threshold(body: ZakatNisabThresholdCreate, x_tenant_id: Optional[str] = Header(None)):
    tenant_id = x_tenant_id or "00000000-0000-0000-0000-000000000000"
    record_id = str(uuid.uuid4())
    conn = get_db()
    try:
        with conn.cursor() as cur:
            cur.execute(
                "INSERT INTO zakat_nisab_thresholds (id, tenant_id, asset_type, threshold_amount, currency, effective_date) VALUES (%s::uuid, %s::uuid, %s, %s, %s, %s)",
                (record_id, tenant_id, body.asset_type, body.threshold_amount, body.currency, body.effective_date)
            )
        conn.commit()
        return {"id": record_id, "status": "created"}
    except Exception as e:
        conn.rollback()
        raise HTTPException(status_code=503, detail=f"database error: {e}")

@app.get("/api/v1/zakat/nisab")
def list_nisab_thresholds(x_tenant_id: Optional[str] = Header(None)):
    tenant_id = x_tenant_id or "00000000-0000-0000-0000-000000000000"
    conn = get_db()
    with conn.cursor(cursor_factory=psycopg2.extras.RealDictCursor) as cur:
        cur.execute(
            "SELECT id, asset_type, threshold_amount, currency, effective_date, created_at FROM zakat_nisab_thresholds WHERE tenant_id = %s::uuid ORDER BY effective_date DESC LIMIT 50",
            (tenant_id,)
        )
        rows = cur.fetchall()
    return {"data": [{"id": str(r["id"]), "asset_type": r["asset_type"], "threshold_amount": float(r["threshold_amount"]), "currency": r["currency"], "effective_date": str(r["effective_date"]), "created_at": r["created_at"].isoformat()} for r in rows]}

@app.post("/api/v1/zakat/balances", status_code=201)
def create_eligible_balance(body: ZakatEligibleBalanceCreate, x_tenant_id: Optional[str] = Header(None)):
    tenant_id = x_tenant_id or "00000000-0000-0000-0000-000000000000"
    record_id = str(uuid.uuid4())
    conn = get_db()
    try:
        with conn.cursor() as cur:
            cur.execute(
                "INSERT INTO zakat_eligible_balances (id, tenant_id, account_id, account_type, balance_amount, valuation_date, is_eligible) VALUES (%s::uuid, %s::uuid, %s, %s, %s, %s, %s)",
                (record_id, tenant_id, body.account_id, body.account_type, body.balance_amount, body.valuation_date, body.is_eligible)
            )
        conn.commit()
        return {"id": record_id, "status": "created"}
    except Exception as e:
        conn.rollback()
        raise HTTPException(status_code=503, detail=f"database error: {e}")

@app.post("/api/v1/zakat/calculate", status_code=201)
def calculate_zakat(body: ZakatCalculateRequest, x_tenant_id: Optional[str] = Header(None)):
    tenant_id = x_tenant_id or "00000000-0000-0000-0000-000000000000"
    period_end = body.period_end or str(date.today())
    conn = get_db()
    try:
        with conn.cursor() as cur:
            # Get total eligible balance
            cur.execute(
                "SELECT COALESCE(SUM(balance_amount), 0) FROM zakat_eligible_balances WHERE tenant_id = %s::uuid AND valuation_date <= %s AND is_eligible = TRUE",
                (tenant_id, period_end)
            )
            total_eligible = float(cur.fetchone()[0])
            # Get nisab threshold
            nisab = body.nisab_threshold
            if nisab is None:
                cur.execute(
                    "SELECT threshold_amount FROM zakat_nisab_thresholds WHERE tenant_id = %s::uuid AND effective_date <= %s ORDER BY effective_date DESC LIMIT 1",
                    (tenant_id, period_end)
                )
                row = cur.fetchone()
                nisab = float(row[0]) if row else 0.0
            # Decimal-safe zakat computation
            total_kobo = int(total_eligible * 100)
            nisab_kobo = int(nisab * 100)
            zakat_due = 0.0
            if total_kobo >= nisab_kobo:
                zakat_kobo = total_kobo * 250 / 10000  # 2.5%
                zakat_due = float(zakat_kobo) / 100.0
            report_id = str(uuid.uuid4())
            cur.execute(
                "INSERT INTO zakat_reports (id, tenant_id, report_period_start, report_period_end, total_eligible_amount, nisab_threshold, zakat_due, status) VALUES (%s::uuid, %s::uuid, %s, %s, %s, %s, %s, %s)",
                (report_id, tenant_id, date.today().replace(day=1), period_end, total_eligible, nisab, zakat_due, "finalized")
            )
        conn.commit()
        return {"id": report_id, "total_eligible": total_eligible, "nisab_threshold": nisab, "zakat_due": zakat_due, "status": "finalized"}
    except Exception as e:
        conn.rollback()
        raise HTTPException(status_code=503, detail=f"database error: {e}")

@app.get("/api/v1/zakat/reports")
def list_zakat_reports(x_tenant_id: Optional[str] = Header(None)):
    tenant_id = x_tenant_id or "00000000-0000-0000-0000-000000000000"
    conn = get_db()
    with conn.cursor(cursor_factory=psycopg2.extras.RealDictCursor) as cur:
        cur.execute(
            "SELECT id, report_period_start, report_period_end, total_eligible_amount, nisab_threshold, zakat_rate, zakat_due, status, created_at FROM zakat_reports WHERE tenant_id = %s::uuid ORDER BY created_at DESC LIMIT 50",
            (tenant_id,)
        )
        rows = cur.fetchall()
    return {"data": [{"id": str(r["id"]), "period_start": str(r["report_period_start"]), "period_end": str(r["report_period_end"]), "total_eligible": float(r["total_eligible_amount"]), "nisab": float(r["nisab_threshold"]), "zakat_due": float(r["zakat_due"]), "status": r["status"], "created_at": r["created_at"].isoformat()} for r in rows]}

@app.get("/api/v1/zakat/reports/{report_id}")
def get_zakat_report(report_id: str, x_tenant_id: str = Header(...)):
    conn = get_db()
    with conn.cursor(cursor_factory=psycopg2.extras.RealDictCursor) as cur:
        cur.execute("SELECT * FROM zakat_reports WHERE id = %s::uuid AND tenant_id = %s::uuid", (report_id, x_tenant_id))
        row = cur.fetchone()
    if not row:
        raise HTTPException(status_code=404, detail="not found")
    return {"id": str(row["id"]), "tenant_id": str(row["tenant_id"]), "period_start": str(row["report_period_start"]), "period_end": str(row["report_period_end"]), "total_eligible": float(row["total_eligible_amount"]), "nisab": float(row["nisab_threshold"]), "zakat_due": float(row["zakat_due"]), "status": row["status"]}


# ============================================================
# FEATURE 8: SHARIA COMPLIANCE SCREENING
# ============================================================

class ShariaRuleCreate(BaseModel):
    rule_name: str
    rule_type: str
    sector_code: Optional[str] = None
    max_interest_ratio: Optional[float] = None
    max_debt_ratio: Optional[float] = None

class CounterpartyScreenRequest(BaseModel):
    counterparty_name: str
    counterparty_id: str
    sector: str
    interest_income_ratio: Optional[float] = None
    total_debt_ratio: Optional[float] = None

@app.post("/api/v1/sharia/rules", status_code=201)
def create_sharia_rule(body: ShariaRuleCreate, x_tenant_id: Optional[str] = Header(None)):
    tenant_id = x_tenant_id or "00000000-0000-0000-0000-000000000000"
    record_id = str(uuid.uuid4())
    conn = get_db()
    try:
        with conn.cursor() as cur:
            cur.execute(
                "INSERT INTO sharia_screening_rules (id, tenant_id, rule_name, rule_type, sector_code, max_interest_ratio, max_debt_ratio) VALUES (%s::uuid, %s::uuid, %s, %s, %s, %s, %s)",
                (record_id, tenant_id, body.rule_name, body.rule_type, body.sector_code, body.max_interest_ratio, body.max_debt_ratio)
            )
        conn.commit()
        return {"id": record_id, "status": "created"}
    except Exception as e:
        conn.rollback()
        raise HTTPException(status_code=503, detail=f"database error: {e}")

@app.get("/api/v1/sharia/rules")
def list_sharia_rules(x_tenant_id: Optional[str] = Header(None)):
    tenant_id = x_tenant_id or "00000000-0000-0000-0000-000000000000"
    conn = get_db()
    with conn.cursor(cursor_factory=psycopg2.extras.RealDictCursor) as cur:
        cur.execute(
            "SELECT id, rule_name, rule_type, sector_code, max_interest_ratio, max_debt_ratio, is_active, created_at FROM sharia_screening_rules WHERE tenant_id = %s::uuid AND is_active = TRUE ORDER BY created_at DESC",
            (tenant_id,)
        )
        rows = cur.fetchall()
    return {"data": [{"id": str(r["id"]), "rule_name": r["rule_name"], "rule_type": r["rule_type"], "sector_code": r["sector_code"], "max_interest_ratio": float(r["max_interest_ratio"]) if r["max_interest_ratio"] else None, "max_debt_ratio": float(r["max_debt_ratio"]) if r["max_debt_ratio"] else None, "is_active": r["is_active"]} for r in rows]}

@app.post("/api/v1/sharia/screen", status_code=201)
def screen_counterparty(body: CounterpartyScreenRequest, x_tenant_id: Optional[str] = Header(None)):
    tenant_id = x_tenant_id or "00000000-0000-0000-0000-000000000000"
    conn = get_db()
    try:
        with conn.cursor(cursor_factory=psycopg2.extras.RealDictCursor) as cur:
            cur.execute(
                "SELECT * FROM sharia_screening_rules WHERE tenant_id = %s::uuid AND is_active = TRUE",
                (tenant_id,)
            )
            rules = cur.fetchall()
        failed_rules = []
        result = "compliant"
        for rule in rules:
            rule_type = rule["rule_type"]
            if rule_type == "prohibited_sector" and rule["sector_code"] and body.sector == rule["sector_code"]:
                failed_rules.append({"rule_id": str(rule["id"]), "rule_name": rule["rule_name"], "reason": "prohibited sector"})
                result = "non_compliant"
            elif rule_type == "interest_ratio" and rule["max_interest_ratio"] is not None and body.interest_income_ratio is not None:
                if body.interest_income_ratio > float(rule["max_interest_ratio"]):
                    failed_rules.append({"rule_id": str(rule["id"]), "rule_name": rule["rule_name"], "reason": f"interest ratio {body.interest_income_ratio} exceeds max {float(rule['max_interest_ratio'])}",})
                    result = "non_compliant"
            elif rule_type == "debt_ratio" and rule["max_debt_ratio"] is not None and body.total_debt_ratio is not None:
                if body.total_debt_ratio > float(rule["max_debt_ratio"]):
                    failed_rules.append({"rule_id": str(rule["id"]), "rule_name": rule["rule_name"], "reason": f"debt ratio {body.total_debt_ratio} exceeds max {float(rule['max_debt_ratio'])}",})
                    result = "non_compliant"
        screening_id = str(uuid.uuid4())
        with conn.cursor() as cur:
            cur.execute(
                "INSERT INTO counterparty_screenings (id, tenant_id, counterparty_name, counterparty_id, sector, interest_income_ratio, total_debt_ratio, screening_result, failed_rules) VALUES (%s::uuid, %s::uuid, %s, %s, %s, %s, %s, %s, %s::jsonb)",
                (screening_id, tenant_id, body.counterparty_name, body.counterparty_id, body.sector, body.interest_income_ratio, body.total_debt_ratio, result, json.dumps(failed_rules))
            )
        conn.commit()
        return {"id": screening_id, "counterparty_id": body.counterparty_id, "result": result, "failed_rules": failed_rules}
    except Exception as e:
        conn.rollback()
        raise HTTPException(status_code=503, detail=f"database error: {e}")

@app.get("/api/v1/sharia/screen/{screening_id}")
def get_screening_result(screening_id: str, x_tenant_id: str = Header(...)):
    conn = get_db()
    with conn.cursor(cursor_factory=psycopg2.extras.RealDictCursor) as cur:
        cur.execute("SELECT * FROM counterparty_screenings WHERE id = %s::uuid AND tenant_id = %s::uuid", (screening_id, x_tenant_id))
        row = cur.fetchone()
    if not row:
        raise HTTPException(status_code=404, detail="not found")
    return {
        "id": str(row["id"]),
        "counterparty_name": row["counterparty_name"],
        "counterparty_id": row["counterparty_id"],
        "sector": row["sector"],
        "interest_income_ratio": float(row["interest_income_ratio"]) if row["interest_income_ratio"] else None,
        "total_debt_ratio": float(row["total_debt_ratio"]) if row["total_debt_ratio"] else None,
        "result": row["screening_result"],
        "failed_rules": row["failed_rules"],
        "screened_at": row["screened_at"].isoformat()
    }


# ============================================================
# FEATURE 9: AAOIFI ACCOUNTING REPORT
# ============================================================

class AAOIFIReportRequest(BaseModel):
    period_start: str
    period_end: str

@app.post("/api/v1/aaoifi/report", status_code=201)
def generate_aaoifi_report(body: AAOIFIReportRequest, x_tenant_id: Optional[str] = Header(None)):
    tenant_id = x_tenant_id or "00000000-0000-0000-0000-000000000000"
    conn = get_db()
    try:
        # Compute P&L breakdown per contract type from aaoifi_accounting_entries
        with conn.cursor(cursor_factory=psycopg2.extras.RealDictCursor) as cur:
            cur.execute(
                """SELECT contract_type, entry_type, SUM(amount) as total
                   FROM aaoifi_accounting_entries
                   WHERE tenant_id = %s::uuid AND period_start >= %s AND period_end <= %s
                   GROUP BY contract_type, entry_type
                   ORDER BY contract_type, entry_type""",
                (tenant_id, body.period_start, body.period_end)
            )
            rows = cur.fetchall()
        breakdown = {}
        for r in rows:
            ct = r["contract_type"]
            if ct not in breakdown:
                breakdown[ct] = {}
            breakdown[ct][r["entry_type"]] = float(r["total"])
        report_id = str(uuid.uuid4())
        return {"id": report_id, "tenant_id": tenant_id, "period_start": body.period_start, "period_end": body.period_end, "breakdown": breakdown}
    except Exception as e:
        raise HTTPException(status_code=503, detail=f"database error: {e}")

@app.get("/api/v1/aaoifi/report")
def get_aaoifi_report(x_tenant_id: Optional[str] = Header(None), period_start: Optional[str] = None, period_end: Optional[str] = None):
    tenant_id = x_tenant_id or "00000000-0000-0000-0000-000000000000"
    if not period_start or not period_end:
        raise HTTPException(status_code=400, detail="period_start and period_end required")
    conn = get_db()
    with conn.cursor(cursor_factory=psycopg2.extras.RealDictCursor) as cur:
        cur.execute(
            """SELECT contract_type, entry_type, SUM(amount) as total
               FROM aaoifi_accounting_entries
               WHERE tenant_id = %s::uuid AND period_start >= %s AND period_end <= %s
               GROUP BY contract_type, entry_type
               ORDER BY contract_type, entry_type""",
            (tenant_id, period_start, period_end)
        )
        rows = cur.fetchall()
    breakdown = {}
    for r in rows:
        ct = r["contract_type"]
        if ct not in breakdown:
            breakdown[ct] = {}
        breakdown[ct][r["entry_type"]] = float(r["total"])
    return {"tenant_id": tenant_id, "period_start": period_start, "period_end": period_end, "breakdown": breakdown}

@app.post("/api/v1/aaoifi/entries", status_code=201)
def create_aaoifi_entry(body: Dict[str, Any], x_tenant_id: Optional[str] = Header(None)):
    tenant_id = x_tenant_id or "00000000-0000-0000-0000-000000000000"
    record_id = str(uuid.uuid4())
    conn = get_db()
    try:
        with conn.cursor() as cur:
            cur.execute(
                "INSERT INTO aaoifi_accounting_entries (id, tenant_id, contract_type, contract_id, entry_type, amount, period_start, period_end) VALUES (%s::uuid, %s::uuid, %s, %s, %s, %s, %s, %s)",
                (record_id, tenant_id, body.get("contract_type"), body.get("contract_id"), body.get("entry_type"), body.get("amount"), body.get("period_start"), body.get("period_end"))
            )
        conn.commit()
        return {"id": record_id, "status": "created"}
    except Exception as e:
        conn.rollback()
        raise HTTPException(status_code=503, detail=f"database error: {e}")
