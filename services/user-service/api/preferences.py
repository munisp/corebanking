"""W35: user preference / notification-setting / profile-picture endpoints.

The APISIX user-service route strips the leading /user prefix
(regex ^/user(?:/system)?/(.*) -> /$1), so the mobile app's
/user/preferences, /user/notifications/settings and /user/profile/picture
arrive here at the application root. This router is therefore mounted with
an empty prefix in main.py.

All handlers are tenant-scoped (x-tenant-id) and principal-scoped
(x-keycloak-id); both headers are enforced by RequiredHeadersMiddleware.
Database errors fail closed with 503 — never a silent 200/500 leak.
"""

import base64
import binascii

from fastapi import APIRouter, Depends, HTTPException, Header, UploadFile, File
from sqlalchemy.exc import SQLAlchemyError
from sqlalchemy.orm import Session

from database import get_session
from models.preferences import (
    UserPreference,
    UserNotificationSetting,
    UserProfilePicture,
)
from utils import create_logger

logger = create_logger(__name__)

preferences_router = APIRouter()

MAX_PICTURE_BYTES = 5 * 1024 * 1024  # 5 MiB
ALLOWED_PICTURE_TYPES = {"image/jpeg", "image/png", "image/webp"}


def _db_unavailable(exc: SQLAlchemyError) -> HTTPException:
    logger.error(f"preferences store failure: {exc}")
    return HTTPException(status_code=503, detail="preferences store unavailable")


@preferences_router.get("/preferences")
def get_preferences(
    db: Session = Depends(get_session),
    tenant_id: str = Header(..., alias="x-tenant-id"),
    keycloak_id: str = Header(..., alias="x-keycloak-id"),
):
    """Return the caller's preference payload ({} when never set)."""
    try:
        row = (
            db.query(UserPreference)
            .filter(
                UserPreference.tenant_id == tenant_id,
                UserPreference.keycloak_id == keycloak_id,
            )
            .first()
        )
    except SQLAlchemyError as exc:
        raise _db_unavailable(exc)
    return {"preferences": row.preferences if row else {}}


@preferences_router.put("/preferences")
def put_preferences(
    payload: dict,
    db: Session = Depends(get_session),
    tenant_id: str = Header(..., alias="x-tenant-id"),
    keycloak_id: str = Header(..., alias="x-keycloak-id"),
):
    """Replace the caller's preference payload (upsert)."""
    if not isinstance(payload, dict):
        raise HTTPException(status_code=400, detail="preferences must be a JSON object")
    try:
        row = (
            db.query(UserPreference)
            .filter(
                UserPreference.tenant_id == tenant_id,
                UserPreference.keycloak_id == keycloak_id,
            )
            .first()
        )
        if row is None:
            row = UserPreference(
                tenant_id=tenant_id, keycloak_id=keycloak_id, preferences=payload
            )
            db.add(row)
        else:
            row.preferences = payload
        db.commit()
    except SQLAlchemyError as exc:
        db.rollback()
        raise _db_unavailable(exc)
    return {"message": "success", "preferences": payload}


@preferences_router.get("/notifications/settings")
def get_notification_settings(
    db: Session = Depends(get_session),
    tenant_id: str = Header(..., alias="x-tenant-id"),
    keycloak_id: str = Header(..., alias="x-keycloak-id"),
):
    """Return the caller's notification settings (defaults when never set)."""
    try:
        row = (
            db.query(UserNotificationSetting)
            .filter(
                UserNotificationSetting.tenant_id == tenant_id,
                UserNotificationSetting.keycloak_id == keycloak_id,
            )
            .first()
        )
    except SQLAlchemyError as exc:
        raise _db_unavailable(exc)
    defaults = {"push": True, "email": True, "sms": False}
    return {"settings": row.settings if row else defaults}


@preferences_router.put("/notifications/settings")
def put_notification_settings(
    payload: dict,
    db: Session = Depends(get_session),
    tenant_id: str = Header(..., alias="x-tenant-id"),
    keycloak_id: str = Header(..., alias="x-keycloak-id"),
):
    """Replace the caller's notification settings (upsert)."""
    if not isinstance(payload, dict):
        raise HTTPException(status_code=400, detail="settings must be a JSON object")
    try:
        row = (
            db.query(UserNotificationSetting)
            .filter(
                UserNotificationSetting.tenant_id == tenant_id,
                UserNotificationSetting.keycloak_id == keycloak_id,
            )
            .first()
        )
        if row is None:
            row = UserNotificationSetting(
                tenant_id=tenant_id, keycloak_id=keycloak_id, settings=payload
            )
            db.add(row)
        else:
            row.settings = payload
        db.commit()
    except SQLAlchemyError as exc:
        db.rollback()
        raise _db_unavailable(exc)
    return {"message": "success", "settings": payload}


@preferences_router.post("/profile/picture")
async def upload_profile_picture(
    file: UploadFile = File(None),
    db: Session = Depends(get_session),
    tenant_id: str = Header(..., alias="x-tenant-id"),
    keycloak_id: str = Header(..., alias="x-keycloak-id"),
):
    """Upload/replace the caller's profile picture.

    Accepts multipart file upload; the binary is stored in Postgres so no
    external object store is required. Content type and size are validated.
    """
    if file is None:
        raise HTTPException(status_code=400, detail="picture file is required")
    content_type = (file.content_type or "").lower()
    if content_type not in ALLOWED_PICTURE_TYPES:
        raise HTTPException(
            status_code=400,
            detail=f"unsupported content type {content_type!r}; allowed: jpeg, png, webp",
        )
    data = await file.read()
    if not data:
        raise HTTPException(status_code=400, detail="empty picture")
    if len(data) > MAX_PICTURE_BYTES:
        raise HTTPException(status_code=413, detail="picture exceeds 5 MiB limit")
    try:
        row = (
            db.query(UserProfilePicture)
            .filter(
                UserProfilePicture.tenant_id == tenant_id,
                UserProfilePicture.keycloak_id == keycloak_id,
            )
            .first()
        )
        if row is None:
            row = UserProfilePicture(
                tenant_id=tenant_id,
                keycloak_id=keycloak_id,
                content_type=content_type,
                picture=data,
            )
            db.add(row)
        else:
            row.content_type = content_type
            row.picture = data
        db.commit()
        db.refresh(row)
    except SQLAlchemyError as exc:
        db.rollback()
        raise _db_unavailable(exc)
    logger.info(f"profile picture updated for principal (tenant={tenant_id})")
    return {
        "message": "success",
        "picture_id": str(row.id),
        "content_type": row.content_type,
        "size_bytes": len(data),
    }
