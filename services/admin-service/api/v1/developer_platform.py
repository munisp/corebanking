from fastapi import APIRouter, Body, Depends, HTTPException, Query, Header
from sqlalchemy.orm import Session
from database import get_session
from models import DeveloperPlatformRecord
from permify_guard import require_permify
from utils import create_logger
import json
import uuid
from datetime import datetime

logger = create_logger(__name__)
developer_platform_router = APIRouter()


def _get_or_create_record(db: Session, tenant_id: str, record_type: str, record_key: str, default_data: dict):
    rec = db.query(DeveloperPlatformRecord).filter_by(
        tenant_id=tenant_id, record_type=record_type, record_key=record_key
    ).first()
    if not rec:
        rec = DeveloperPlatformRecord(
            id=str(uuid.uuid4()),
            tenant_id=tenant_id,
            record_type=record_type,
            record_key=record_key,
            data_json=json.dumps(default_data),
        )
        db.add(rec)
        db.commit()
        db.refresh(rec)
    return rec


def _update_record(db: Session, rec: DeveloperPlatformRecord, data: dict):
    rec.data_json = json.dumps(data)
    rec.updated_at = datetime.utcnow()
    db.commit()
    db.refresh(rec)
    return rec


# ===== Developers =====
@developer_platform_router.get("/developers", dependencies=[Depends(require_permify("admin_account", "view"))])
def list_developers(
    db: Session = Depends(get_session),
    tenant_id: str = Header(..., alias="x-tenant-id"),
    page: int = Query(1, ge=1),
    limit: int = Query(10, ge=1, le=100),
):
    recs = db.query(DeveloperPlatformRecord).filter_by(tenant_id=tenant_id, record_type="developer").all()
    items = [json.loads(r.data_json) for r in recs]
    return {"developers": items[(page-1)*limit:page*limit], "total": len(items), "page": page, "limit": limit}


@developer_platform_router.get("/developers/{developer_id}", dependencies=[Depends(require_permify("admin_account", "view"))])
def get_developer(developer_id: str, db: Session = Depends(get_session), tenant_id: str = Header(..., alias="x-tenant-id")):
    rec = db.query(DeveloperPlatformRecord).filter_by(tenant_id=tenant_id, record_type="developer", record_key=developer_id).first()
    if not rec:
        raise HTTPException(status_code=404, detail="Developer not found")
    return json.loads(rec.data_json)


@developer_platform_router.post("/developers/{developer_id}/suspend", dependencies=[Depends(require_permify("admin_account", "manage"))])
def suspend_developer(developer_id: str, db: Session = Depends(get_session), tenant_id: str = Header(..., alias="x-tenant-id")):
    rec = db.query(DeveloperPlatformRecord).filter_by(tenant_id=tenant_id, record_type="developer", record_key=developer_id).first()
    if not rec:
        raise HTTPException(status_code=404, detail="Developer not found")
    data = json.loads(rec.data_json)
    data["status"] = "suspended"
    _update_record(db, rec, data)
    return {"message": "success"}


@developer_platform_router.post("/developers/{developer_id}/reactivate", dependencies=[Depends(require_permify("admin_account", "manage"))])
def reactivate_developer(developer_id: str, db: Session = Depends(get_session), tenant_id: str = Header(..., alias="x-tenant-id")):
    rec = db.query(DeveloperPlatformRecord).filter_by(tenant_id=tenant_id, record_type="developer", record_key=developer_id).first()
    if not rec:
        raise HTTPException(status_code=404, detail="Developer not found")
    data = json.loads(rec.data_json)
    data["status"] = "active"
    _update_record(db, rec, data)
    return {"message": "success"}


@developer_platform_router.put("/developers/{developer_id}/tier", dependencies=[Depends(require_permify("admin_account", "manage"))])
def update_developer_tier(developer_id: str, body: dict = Body(...), db: Session = Depends(get_session), tenant_id: str = Header(..., alias="x-tenant-id")):
    rec = db.query(DeveloperPlatformRecord).filter_by(tenant_id=tenant_id, record_type="developer", record_key=developer_id).first()
    if not rec:
        raise HTTPException(status_code=404, detail="Developer not found")
    data = json.loads(rec.data_json)
    data.update(body)
    _update_record(db, rec, data)
    return {"message": "success"}


# ===== Organizations =====
@developer_platform_router.get("/organizations", dependencies=[Depends(require_permify("admin_account", "view"))])
def list_organizations(
    db: Session = Depends(get_session),
    tenant_id: str = Header(..., alias="x-tenant-id"),
    page: int = Query(1, ge=1),
    limit: int = Query(10, ge=1, le=100),
):
    recs = db.query(DeveloperPlatformRecord).filter_by(tenant_id=tenant_id, record_type="organization").all()
    items = [json.loads(r.data_json) for r in recs]
    return {"organizations": items[(page-1)*limit:page*limit], "total": len(items), "page": page, "limit": limit}


@developer_platform_router.get("/organizations/{org_id}/full", dependencies=[Depends(require_permify("admin_account", "view"))])
def get_organization_full(org_id: str, db: Session = Depends(get_session), tenant_id: str = Header(..., alias="x-tenant-id")):
    rec = db.query(DeveloperPlatformRecord).filter_by(tenant_id=tenant_id, record_type="organization", record_key=org_id).first()
    if not rec:
        raise HTTPException(status_code=404, detail="Organization not found")
    return json.loads(rec.data_json)


@developer_platform_router.put("/organizations/{org_id}/status", dependencies=[Depends(require_permify("admin_account", "manage"))])
def update_organization_status(org_id: str, body: dict = Body(...), db: Session = Depends(get_session), tenant_id: str = Header(..., alias="x-tenant-id")):
    rec = db.query(DeveloperPlatformRecord).filter_by(tenant_id=tenant_id, record_type="organization", record_key=org_id).first()
    if not rec:
        raise HTTPException(status_code=404, detail="Organization not found")
    data = json.loads(rec.data_json)
    data.update(body)
    _update_record(db, rec, data)
    return {"message": "success"}


# ===== KYB =====
@developer_platform_router.get("/kyb/pending", dependencies=[Depends(require_permify("admin_account", "view"))])
def list_pending_kyb(db: Session = Depends(get_session), tenant_id: str = Header(..., alias="x-tenant-id")):
    recs = db.query(DeveloperPlatformRecord).filter_by(tenant_id=tenant_id, record_type="kyb").all()
    items = [json.loads(r.data_json) for r in recs]
    return {"applications": items, "total": len(items), "average_review_time_days": 0}


@developer_platform_router.get("/kyb/{org_id}/review", dependencies=[Depends(require_permify("admin_account", "view"))])
def review_kyb(org_id: str, db: Session = Depends(get_session), tenant_id: str = Header(..., alias="x-tenant-id")):
    rec = db.query(DeveloperPlatformRecord).filter_by(tenant_id=tenant_id, record_type="kyb", record_key=org_id).first()
    if not rec:
        raise HTTPException(status_code=404, detail="KYB application not found")
    return json.loads(rec.data_json)


@developer_platform_router.post("/kyb/{org_id}/approve", dependencies=[Depends(require_permify("admin_account", "manage"))])
def approve_kyb(org_id: str, body: dict = Body(...), db: Session = Depends(get_session), tenant_id: str = Header(..., alias="x-tenant-id")):
    rec = db.query(DeveloperPlatformRecord).filter_by(tenant_id=tenant_id, record_type="kyb", record_key=org_id).first()
    if not rec:
        raise HTTPException(status_code=404, detail="KYB application not found")
    data = json.loads(rec.data_json)
    data["status"] = "approved"
    data.update(body)
    _update_record(db, rec, data)
    return {"message": "success"}


@developer_platform_router.post("/kyb/{org_id}/reject", dependencies=[Depends(require_permify("admin_account", "manage"))])
def reject_kyb(org_id: str, body: dict = Body(...), db: Session = Depends(get_session), tenant_id: str = Header(..., alias="x-tenant-id")):
    rec = db.query(DeveloperPlatformRecord).filter_by(tenant_id=tenant_id, record_type="kyb", record_key=org_id).first()
    if not rec:
        raise HTTPException(status_code=404, detail="KYB application not found")
    data = json.loads(rec.data_json)
    data["status"] = "rejected"
    data.update(body)
    _update_record(db, rec, data)
    return {"message": "success"}


@developer_platform_router.post("/kyb/{org_id}/request-documents", dependencies=[Depends(require_permify("admin_account", "manage"))])
def request_kyb_documents(org_id: str, body: dict = Body(...), db: Session = Depends(get_session), tenant_id: str = Header(..., alias="x-tenant-id")):
    rec = db.query(DeveloperPlatformRecord).filter_by(tenant_id=tenant_id, record_type="kyb", record_key=org_id).first()
    if not rec:
        raise HTTPException(status_code=404, detail="KYB application not found")
    data = json.loads(rec.data_json)
    data.update(body)
    _update_record(db, rec, data)
    return {"message": "success"}


# ===== Apps =====
@developer_platform_router.get("/apps/pending-review", dependencies=[Depends(require_permify("admin_account", "view"))])
def list_apps_pending_review(db: Session = Depends(get_session), tenant_id: str = Header(..., alias="x-tenant-id")):
    recs = db.query(DeveloperPlatformRecord).filter_by(tenant_id=tenant_id, record_type="app").all()
    items = [json.loads(r.data_json) for r in recs]
    return {"apps": items, "total": len(items), "average_review_time_days": 0}


@developer_platform_router.get("/apps/{app_id}/review", dependencies=[Depends(require_permify("admin_account", "view"))])
def get_app_review(app_id: str, db: Session = Depends(get_session), tenant_id: str = Header(..., alias="x-tenant-id")):
    rec = db.query(DeveloperPlatformRecord).filter_by(tenant_id=tenant_id, record_type="app", record_key=app_id).first()
    if not rec:
        raise HTTPException(status_code=404, detail="App not found")
    return json.loads(rec.data_json)


@developer_platform_router.post("/apps/{app_id}/approve", dependencies=[Depends(require_permify("admin_account", "manage"))])
def approve_app(app_id: str, body: dict = Body(...), db: Session = Depends(get_session), tenant_id: str = Header(..., alias="x-tenant-id")):
    rec = db.query(DeveloperPlatformRecord).filter_by(tenant_id=tenant_id, record_type="app", record_key=app_id).first()
    if not rec:
        raise HTTPException(status_code=404, detail="App not found")
    data = json.loads(rec.data_json)
    data["status"] = "approved"
    data.update(body)
    _update_record(db, rec, data)
    return {"message": "success"}


@developer_platform_router.post("/apps/{app_id}/reject", dependencies=[Depends(require_permify("admin_account", "manage"))])
def reject_app(app_id: str, body: dict = Body(...), db: Session = Depends(get_session), tenant_id: str = Header(..., alias="x-tenant-id")):
    rec = db.query(DeveloperPlatformRecord).filter_by(tenant_id=tenant_id, record_type="app", record_key=app_id).first()
    if not rec:
        raise HTTPException(status_code=404, detail="App not found")
    data = json.loads(rec.data_json)
    data["status"] = "rejected"
    data.update(body)
    _update_record(db, rec, data)
    return {"message": "success"}


@developer_platform_router.post("/apps/{app_id}/request-changes", dependencies=[Depends(require_permify("admin_account", "manage"))])
def request_app_changes(app_id: str, body: dict = Body(...), db: Session = Depends(get_session), tenant_id: str = Header(..., alias="x-tenant-id")):
    rec = db.query(DeveloperPlatformRecord).filter_by(tenant_id=tenant_id, record_type="app", record_key=app_id).first()
    if not rec:
        raise HTTPException(status_code=404, detail="App not found")
    data = json.loads(rec.data_json)
    data.update(body)
    _update_record(db, rec, data)
    return {"message": "success"}


@developer_platform_router.post("/apps/{app_id}/feature", dependencies=[Depends(require_permify("admin_account", "manage"))])
def feature_app(app_id: str, body: dict = Body(...), db: Session = Depends(get_session), tenant_id: str = Header(..., alias="x-tenant-id")):
    rec = db.query(DeveloperPlatformRecord).filter_by(tenant_id=tenant_id, record_type="app", record_key=app_id).first()
    if not rec:
        raise HTTPException(status_code=404, detail="App not found")
    data = json.loads(rec.data_json)
    data.update(body)
    _update_record(db, rec, data)
    return {"message": "success"}


@developer_platform_router.post("/apps/{app_id}/unpublish", dependencies=[Depends(require_permify("admin_account", "manage"))])
def unpublish_app(app_id: str, body: dict = Body(...), db: Session = Depends(get_session), tenant_id: str = Header(..., alias="x-tenant-id")):
    rec = db.query(DeveloperPlatformRecord).filter_by(tenant_id=tenant_id, record_type="app", record_key=app_id).first()
    if not rec:
        raise HTTPException(status_code=404, detail="App not found")
    data = json.loads(rec.data_json)
    data["status"] = "unpublished"
    data.update(body)
    _update_record(db, rec, data)
    return {"message": "success"}


# ===== Security Scans =====
@developer_platform_router.get("/security/scans", dependencies=[Depends(require_permify("admin_account", "view"))])
def list_security_scans(
    db: Session = Depends(get_session),
    tenant_id: str = Header(..., alias="x-tenant-id"),
):
    recs = db.query(DeveloperPlatformRecord).filter_by(tenant_id=tenant_id, record_type="security_scan").all()
    items = [json.loads(r.data_json) for r in recs]
    return {"scans": items, "total": len(items)}


@developer_platform_router.post("/security/scans", dependencies=[Depends(require_permify("admin_account", "manage"))])
def initiate_scan(body: dict = Body(...), db: Session = Depends(get_session), tenant_id: str = Header(..., alias="x-tenant-id")):
    scan_id = str(uuid.uuid4())
    rec = DeveloperPlatformRecord(
        id=scan_id,
        tenant_id=tenant_id,
        record_type="security_scan",
        record_key=scan_id,
        data_json=json.dumps({"scan_id": scan_id, **body, "status": "pending", "created_at": datetime.utcnow().isoformat()}),
    )
    db.add(rec)
    db.commit()
    return {"message": "success", "scan_id": scan_id}


@developer_platform_router.get("/security/scans/{scan_id}", dependencies=[Depends(require_permify("admin_account", "view"))])
def get_scan_details(scan_id: str, db: Session = Depends(get_session), tenant_id: str = Header(..., alias="x-tenant-id")):
    rec = db.query(DeveloperPlatformRecord).filter_by(tenant_id=tenant_id, record_type="security_scan", record_key=scan_id).first()
    if not rec:
        raise HTTPException(status_code=404, detail="Scan not found")
    return json.loads(rec.data_json)


@developer_platform_router.put("/security/vulnerabilities/{vuln_id}", dependencies=[Depends(require_permify("admin_account", "manage"))])
def update_vulnerability(vuln_id: str, body: dict = Body(...), db: Session = Depends(get_session), tenant_id: str = Header(..., alias="x-tenant-id")):
    rec = db.query(DeveloperPlatformRecord).filter_by(tenant_id=tenant_id, record_type="vulnerability", record_key=vuln_id).first()
    if not rec:
        raise HTTPException(status_code=404, detail="Vulnerability not found")
    data = json.loads(rec.data_json)
    data.update(body)
    _update_record(db, rec, data)
    return {"message": "success"}


# ===== Marketplace =====
@developer_platform_router.get("/marketplace/stats", dependencies=[Depends(require_permify("admin_account", "view"))])
def get_marketplace_stats(db: Session = Depends(get_session), tenant_id: str = Header(..., alias="x-tenant-id")):
    rec = _get_or_create_record(db, tenant_id, "marketplace_stats", "global", {
        "total_apps": 0, "published_apps": 0, "pending_review": 0, "featured_apps": 0,
        "total_installations": 0, "active_installations": 0, "total_developers": 0,
        "active_developers": 0, "categories": [], "top_apps": [],
        "revenue": {"monthly_gmv": 0, "platform_fees": 0, "growth_percentage": 0}
    })
    return json.loads(rec.data_json)


@developer_platform_router.put("/marketplace/categories", dependencies=[Depends(require_permify("admin_account", "manage"))])
def update_app_categories(body: dict = Body(...), db: Session = Depends(get_session), tenant_id: str = Header(..., alias="x-tenant-id")):
    rec = _get_or_create_record(db, tenant_id, "marketplace_categories", "global", {"categories": []})
    data = json.loads(rec.data_json)
    data.update(body)
    _update_record(db, rec, data)
    return {"message": "success"}


@developer_platform_router.post("/marketplace/featured", dependencies=[Depends(require_permify("admin_account", "manage"))])
def manage_featured_apps(body: dict = Body(...), db: Session = Depends(get_session), tenant_id: str = Header(..., alias="x-tenant-id")):
    rec = _get_or_create_record(db, tenant_id, "marketplace_featured", "global", {"featured_apps": []})
    data = json.loads(rec.data_json)
    data.update(body)
    _update_record(db, rec, data)
    return {"message": "success"}


@developer_platform_router.get("/marketplace/reviews/flagged", dependencies=[Depends(require_permify("admin_account", "view"))])
def get_flagged_reviews(db: Session = Depends(get_session), tenant_id: str = Header(..., alias="x-tenant-id")):
    recs = db.query(DeveloperPlatformRecord).filter_by(tenant_id=tenant_id, record_type="review").all()
    items = [json.loads(r.data_json) for r in recs]
    return {"reviews": items, "total": len(items)}


@developer_platform_router.delete("/marketplace/reviews/{review_id}", dependencies=[Depends(require_permify("admin_account", "manage"))])
def remove_review(review_id: str, db: Session = Depends(get_session), tenant_id: str = Header(..., alias="x-tenant-id")):
    rec = db.query(DeveloperPlatformRecord).filter_by(tenant_id=tenant_id, record_type="review", record_key=review_id).first()
    if not rec:
        raise HTTPException(status_code=404, detail="Review not found")
    db.delete(rec)
    db.commit()
    return {"message": "success"}


# ===== Fee Configuration =====
@developer_platform_router.get("/fees/configs/active", dependencies=[Depends(require_permify("admin_account", "view"))])
def get_active_fee_config(db: Session = Depends(get_session), tenant_id: str = Header(..., alias="x-tenant-id")):
    rec = _get_or_create_record(db, tenant_id, "fee_config", "active", {
        "id": "default", "name": "Default", "base_platform_fee": 0,
        "tier_fees": {}, "transaction_fees": {"enabled": False, "fee_model": "flat", "tiered_fees": []},
        "volume_discounts": [], "effective_from": datetime.utcnow().isoformat(), "is_active": True
    })
    return json.loads(rec.data_json)


@developer_platform_router.post("/fees/configs", dependencies=[Depends(require_permify("admin_account", "manage"))])
def create_fee_config(body: dict = Body(...), db: Session = Depends(get_session), tenant_id: str = Header(..., alias="x-tenant-id")):
    config_id = str(uuid.uuid4())
    rec = DeveloperPlatformRecord(
        id=config_id,
        tenant_id=tenant_id,
        record_type="fee_config",
        record_key=config_id,
        data_json=json.dumps({"id": config_id, **body, "created_at": datetime.utcnow().isoformat()}),
    )
    db.add(rec)
    db.commit()
    return {"message": "success", "id": config_id}


@developer_platform_router.post("/fees/configs/{config_id}/activate", dependencies=[Depends(require_permify("admin_account", "manage"))])
def activate_fee_config(config_id: str, body: dict = Body(...), db: Session = Depends(get_session), tenant_id: str = Header(..., alias="x-tenant-id")):
    rec = db.query(DeveloperPlatformRecord).filter_by(tenant_id=tenant_id, record_type="fee_config", record_key=config_id).first()
    if not rec:
        raise HTTPException(status_code=404, detail="Config not found")
    data = json.loads(rec.data_json)
    data["is_active"] = True
    data.update(body)
    _update_record(db, rec, data)
    return {"message": "success"}


@developer_platform_router.post("/fees/assignments", dependencies=[Depends(require_permify("admin_account", "manage"))])
def assign_custom_fee(body: dict = Body(...), db: Session = Depends(get_session), tenant_id: str = Header(..., alias="x-tenant-id")):
    assignment_id = str(uuid.uuid4())
    rec = DeveloperPlatformRecord(
        id=assignment_id,
        tenant_id=tenant_id,
        record_type="fee_assignment",
        record_key=assignment_id,
        data_json=json.dumps({"id": assignment_id, **body, "created_at": datetime.utcnow().isoformat()}),
    )
    db.add(rec)
    db.commit()
    return {"message": "success", "id": assignment_id}


@developer_platform_router.get("/fees/reports/revenue", dependencies=[Depends(require_permify("admin_account", "view"))])
def get_revenue_report(
    db: Session = Depends(get_session),
    tenant_id: str = Header(..., alias="x-tenant-id"),
    period: str = Query("month"),
):
    rec = _get_or_create_record(db, tenant_id, "revenue_report", period, {
        "period": period, "total_gmv": 0, "total_platform_fees": 0,
        "total_transaction_fees": 0, "total_volume_discounts": 0, "net_revenue": 0,
        "breakdown_by_tier": [], "top_revenue_apps": []
    })
    return json.loads(rec.data_json)


# ===== Analytics =====
@developer_platform_router.get("/analytics/overview", dependencies=[Depends(require_permify("admin_account", "view"))])
def get_platform_overview(
    db: Session = Depends(get_session),
    tenant_id: str = Header(..., alias="x-tenant-id"),
    period: str = Query("today"),
):
    rec = _get_or_create_record(db, tenant_id, "analytics_overview", period, {
        "period": period, "date_range": {"start": "", "end": ""},
        "metrics": {"total_api_calls": 0, "successful_calls": 0, "failed_calls": 0,
                    "average_latency_ms": 0, "uptime_percentage": 100, "active_developers": 0,
                    "new_developers": 0, "active_apps": 0, "new_apps": 0,
                    "total_installations": 0, "new_installations": 0, "gmv": 0, "platform_revenue": 0},
        "growth": {"api_calls": 0, "developers": 0, "apps": 0, "revenue": 0},
        "top_performers": {"most_popular_apps": [], "highest_revenue_apps": [], "most_active_developers": []}
    })
    return json.loads(rec.data_json)


@developer_platform_router.get("/analytics/api-usage", dependencies=[Depends(require_permify("admin_account", "view"))])
def get_api_usage_analytics(db: Session = Depends(get_session), tenant_id: str = Header(..., alias="x-tenant-id")):
    rec = _get_or_create_record(db, tenant_id, "api_usage", "global", {
        "total_requests": 0, "by_environment": {"production": 0, "sandbox": 0},
        "by_status_code": {"2xx": 0, "4xx": 0, "5xx": 0},
        "by_endpoint": [], "peak_usage": {"timestamp": "", "requests_per_minute": 0}
    })
    return json.loads(rec.data_json)


@developer_platform_router.get("/analytics/developer-growth", dependencies=[Depends(require_permify("admin_account", "view"))])
def get_developer_growth_metrics(db: Session = Depends(get_session), tenant_id: str = Header(..., alias="x-tenant-id")):
    rec = _get_or_create_record(db, tenant_id, "developer_growth", "global", {
        "timeline": [], "retention": {"30_day": 0, "60_day": 0, "90_day": 0},
        "activation_funnel": {"registered": 0, "kyb_submitted": 0, "kyb_verified": 0, "app_submitted": 0, "app_published": 0}
    })
    return json.loads(rec.data_json)


# ===== Tenant Installations =====
@developer_platform_router.get("/tenants/installations", dependencies=[Depends(require_permify("admin_account", "view"))])
def list_tenant_installations(
    db: Session = Depends(get_session),
    tenant_id: str = Header(..., alias="x-tenant-id"),
):
    recs = db.query(DeveloperPlatformRecord).filter_by(tenant_id=tenant_id, record_type="installation").all()
    items = [json.loads(r.data_json) for r in recs]
    return {"installations": items, "total": len(items)}


@developer_platform_router.post("/tenants/installations/{installation_id}/suspend", dependencies=[Depends(require_permify("admin_account", "manage"))])
def suspend_tenant_installation(installation_id: str, body: dict = Body(...), db: Session = Depends(get_session), tenant_id: str = Header(..., alias="x-tenant-id")):
    rec = db.query(DeveloperPlatformRecord).filter_by(tenant_id=tenant_id, record_type="installation", record_key=installation_id).first()
    if not rec:
        raise HTTPException(status_code=404, detail="Installation not found")
    data = json.loads(rec.data_json)
    data["status"] = "suspended"
    data.update(body)
    _update_record(db, rec, data)
    return {"message": "success"}


@developer_platform_router.get("/tenants/installations/{installation_id}", dependencies=[Depends(require_permify("admin_account", "view"))])
def get_installation_details(installation_id: str, db: Session = Depends(get_session), tenant_id: str = Header(..., alias="x-tenant-id")):
    rec = db.query(DeveloperPlatformRecord).filter_by(tenant_id=tenant_id, record_type="installation", record_key=installation_id).first()
    if not rec:
        raise HTTPException(status_code=404, detail="Installation not found")
    return json.loads(rec.data_json)


# ===== System Configuration =====
@developer_platform_router.put("/config/platform", dependencies=[Depends(require_permify("admin_account", "manage"))])
def update_platform_settings(body: dict = Body(...), db: Session = Depends(get_session), tenant_id: str = Header(..., alias="x-tenant-id")):
    rec = _get_or_create_record(db, tenant_id, "platform_settings", "global", {
        "app_review_enabled": True, "auto_approval_for_updates": False,
        "require_kyb_for_production": True, "default_rate_limit": 1000,
        "max_apps_per_developer": 10, "sandbox_data_retention_days": 30,
        "enable_featured_apps": True, "marketplace_enabled": True
    })
    data = json.loads(rec.data_json)
    data.update(body)
    _update_record(db, rec, data)
    return {"message": "success"}


@developer_platform_router.get("/system/health", dependencies=[Depends(require_permify("admin_account", "view"))])
def get_system_health(db: Session = Depends(get_session), tenant_id: str = Header(..., alias="x-tenant-id")):
    rec = _get_or_create_record(db, tenant_id, "system_health", "global", {
        "status": "healthy",
        "services": {"database": "healthy", "redis": "healthy", "apisix": "healthy", "storage": "healthy"},
        "metrics": {"uptime_seconds": 0, "cpu_usage_percent": 0, "memory_usage_percent": 0, "disk_usage_percent": 0},
        "last_deployment": datetime.utcnow().isoformat()
    })
    return json.loads(rec.data_json)


# ===== Audit Logs =====
@developer_platform_router.get("/audit/logs", dependencies=[Depends(require_permify("admin_account", "view"))])
def get_audit_logs(
    db: Session = Depends(get_session),
    tenant_id: str = Header(..., alias="x-tenant-id"),
    page: int = Query(1, ge=1),
    limit: int = Query(10, ge=1, le=100),
):
    recs = db.query(DeveloperPlatformRecord).filter_by(tenant_id=tenant_id, record_type="audit_log").order_by(DeveloperPlatformRecord.created_at.desc()).all()
    items = [json.loads(r.data_json) for r in recs]
    return {"logs": items[(page-1)*limit:page*limit], "total": len(items), "page": page, "limit": limit}


# ===== Emergency & Bulk Operations =====
@developer_platform_router.post("/emergency/suspend-app", dependencies=[Depends(require_permify("admin_account", "manage"))])
def emergency_suspend_app(body: dict = Body(...), db: Session = Depends(get_session), tenant_id: str = Header(..., alias="x-tenant-id")):
    app_id = body.get("app_id")
    rec = db.query(DeveloperPlatformRecord).filter_by(tenant_id=tenant_id, record_type="app", record_key=app_id).first()
    if rec:
        data = json.loads(rec.data_json)
        data["status"] = "suspended"
        _update_record(db, rec, data)
    return {"message": "success"}


@developer_platform_router.post("/bulk/suspend-developers", dependencies=[Depends(require_permify("admin_account", "manage"))])
def bulk_suspend_developers(body: dict = Body(...), db: Session = Depends(get_session), tenant_id: str = Header(..., alias="x-tenant-id")):
    developer_ids = body.get("developer_ids", [])
    for dev_id in developer_ids:
        rec = db.query(DeveloperPlatformRecord).filter_by(tenant_id=tenant_id, record_type="developer", record_key=dev_id).first()
        if rec:
            data = json.loads(rec.data_json)
            data["status"] = "suspended"
            _update_record(db, rec, data)
    return {"message": "success", "suspended_count": len(developer_ids)}
