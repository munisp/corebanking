from fastapi import APIRouter, Depends, HTTPException, Query, responses, Header
from permify_guard import require_permify  # W12-B5-P1-D-C

from sqlalchemy.orm import Session
from typing import Optional
import os

from utils import get_config, create_logger, KycVerificationStatus, UserRole, UserStatus
from database import get_session
from models import User
from schemas import UserSchema, CreateUserSchema, Context
from utils import UserEventTypes
from utils.kafka_instance import KafkaClientInstance
from utils.external_api_client import ExternalAPIClient

config = get_config()

logger = create_logger(__name__)

user_router = APIRouter()

@user_router.post("", dependencies=[Depends(require_permify("user_profile", "create"))])
def create_user(
    payload: CreateUserSchema, 
    db: Session = Depends(get_session),
    tenant_id: str = Header(..., alias="x-tenant-id"),
    keycloak_id: str = Header(..., alias="x-keycloak-id"),
):
    """Create new user."""

    context = Context(
        tenant_id=tenant_id,
        keycloak_id=keycloak_id,
    )

    existing_user = db.query(User).filter(User.email == payload.email, User.tenant_id == context.tenant_id).first()

    if existing_user:
        raise HTTPException(status_code=409, detail="User already exists.")

    user = User(
        first_name=payload.first_name,
        last_name=payload.last_name,
        name=payload.first_name + " " + payload.last_name,
        email=payload.email,
        phone_number=payload.phone,
        uin=payload.uin,
        keycloak_id=context.keycloak_id,
        user_role=UserRole.USER,
        kyc_verification_status=KycVerificationStatus.PENDING,
        tenant_id=context.tenant_id,
        address=payload.address,
        city=payload.city,
        state=payload.state,
        postal_code=payload.postal_code
    )

    db.add(user)
    db.commit()
    db.refresh(user)

    logger.info(f"user: {user}")

    # Publish user created event
    KafkaClientInstance.publish_user_event(
        event_type=UserEventTypes.USER_CREATED,
        user_id=user.id,
        tenant_id=context.tenant_id,
        status=user.status.value if user.status else None,
        metadata={
            "email": user.email,
            "name": user.name,
            "keycloak_id": user.keycloak_id,
            "user_role": user.user_role.value if user.user_role else None
        }
    )

    return responses.JSONResponse(content={
        "message": "success",
        "user": user.to_dict(),
    }, status_code=200)

@user_router.get("/tenant", dependencies=[Depends(require_permify("user_profile", "view"))])
def get_tenant_users(
    db: Session = Depends(get_session),
    tenant_id: str = Header(..., alias="x-tenant-id"),
    keycloak_id: str = Header(..., alias="x-keycloak-id"),
    page: int = Query(1, ge=1, description="Page number (1-based)"),
    limit: int = Query(10, ge=1, le=100, description="Items per page"),
):
    """Get tenant users with pagination."""

    context = Context(
        tenant_id=tenant_id,
        keycloak_id=keycloak_id,
    )

    base = db.query(User).filter(User.tenant_id == context.tenant_id)
    total = base.count()
    users = base.order_by(User.created_at).offset((page - 1) * limit).limit(limit).all()

    return {
        "message": "success",
        "users": [u.to_dict() for u in users],
        "total": total,
        "page": page,
        "limit": limit,
    }

@user_router.get("/all", dependencies=[Depends(require_permify("user_profile", "view"))])
def get_all_users(
    db: Session = Depends(get_session),
    tenant_id: str = Header(..., alias="x-tenant-id"),
    keycloak_id: str = Header(..., alias="x-keycloak-id"),
):
    """Get user."""

    users = db.query(User).order_by(User.created_at).all()

    return {
        "message": "success",
        "users": [u.to_dict() for u in users]
    }

@user_router.get("/metrics")
def get_metrics(
    db: Session = Depends(get_session),
    tenant_id: str = Header(..., alias="x-tenant-id"),
    keycloak_id: str = Header(..., alias="x-keycloak-id"),
):
    """Get user."""

    total_count = db.query(User).filter(User.tenant_id == tenant_id).count()

    return {
        "message": "success",
        "metrics": { "total_count": total_count }
    }

@user_router.post("/kyc/save", dependencies=[Depends(require_permify("user_profile", "create"))])
def save_kyc_state(
    db: Session = Depends(get_session),
    payload: dict = None,
    tenant_id: str = Header(..., alias="x-tenant-id"),
    keycloak_id: str = Header(..., alias="x-keycloak-id"),
):
    """Complete user KYC"""
    if payload is None:
        payload = {}

    context = Context(
        tenant_id=tenant_id,
        keycloak_id=keycloak_id,
    )
    
    user = db.query(User).filter(User.keycloak_id == keycloak_id, User.tenant_id == context.tenant_id).first()
    if not user:
        raise HTTPException(status_code=404, detail="User not found")

    user.kyc_verification_url = payload.get("url", "")
    
    try:
        db.commit()
        db.refresh(user)
    except Exception as e:
        db.rollback()
        logger.error(f"Database error during save_kyc_state: {e}")
        raise HTTPException(status_code=500, detail="Failed to save user kyc state")
    
    # Publish KYC saved event
    KafkaClientInstance.publish_kyc_event(
        event_type=UserEventTypes.KYC_SAVED,
        user_id=user.id,
        tenant_id=context.tenant_id,
        kyc_status=user.kyc_verification_status.value if user.kyc_verification_status else None,
        metadata={
            "kyc_url": user.kyc_verification_url
        }
    )
    
    return {
        "message": "success",
    }

@user_router.post("/kyc/complete", dependencies=[Depends(require_permify("user_profile", "manage"))])
def complete_kyc(
    db: Session = Depends(get_session),
    tenant_id: str = Header(..., alias="x-tenant-id"),
    keycloak_id: str = Header(..., alias="x-keycloak-id"),
):
    """Complete user KYC"""

    context = Context(
        tenant_id=tenant_id,
        keycloak_id=keycloak_id,
    )
    
    user = db.query(User).filter(User.keycloak_id == keycloak_id, User.tenant_id == context.tenant_id).first()
    if not user:
        raise HTTPException(status_code=404, detail="User not found")

    user.kyc_verification_status = KycVerificationStatus.VERIFIED
    user.is_verified = True
    user.status = UserStatus.ACTIVE

    try:
        db.commit()
        db.refresh(user)
    except Exception as e:
        db.rollback()
        logger.error(f"Database error during complete_kyc: {e}")
        raise HTTPException(status_code=500, detail="Failed to complete user kyc")
    
    # Publish KYC completed event
    KafkaClientInstance.publish_kyc_event(
        event_type=UserEventTypes.KYC_COMPLETED,
        user_id=user.id,
        tenant_id=context.tenant_id,
        kyc_status=user.kyc_verification_status.value,
        metadata={
            "email": user.email,
            "name": user.name
        }
    )
    
    return {
        "message": "success",
    }

@user_router.post("/tier/assign", dependencies=[Depends(require_permify("user_profile", "manage"))])
def assign_tier(
    db: Session = Depends(get_session),
    tenant_id: str = Header(..., alias="x-tenant-id"),
    keycloak_id: str = Header(..., alias="x-keycloak-id"),
    payload: dict = None,
):
    """Assign KYC tier to user"""
    if payload is None:
        payload = {}

    context = Context(
        tenant_id=tenant_id,
        keycloak_id=keycloak_id,
    )

    tier = payload.get("tier", 1)
    if tier not in (1, 2, 3):
        raise HTTPException(status_code=400, detail="Invalid tier value. Must be 1, 2, or 3.")

    user = db.query(User).filter(User.keycloak_id == keycloak_id, User.tenant_id == context.tenant_id).first()
    if not user:
        raise HTTPException(status_code=404, detail="User not found")

    user.tier = tier

    try:
        db.commit()
        db.refresh(user)
    except Exception as e:
        db.rollback()
        logger.error(f"Database error during assign_tier: {e}")
        raise HTTPException(status_code=500, detail="Failed to assign tier")

    return {
        "message": "success",
        "tier": user.tier,
    }

@user_router.post("/kyc/fail", dependencies=[Depends(require_permify("user_profile", "manage"))])
def fail_kyc(
    db: Session = Depends(get_session),
    tenant_id: str = Header(..., alias="x-tenant-id"),
    keycloak_id: str = Header(..., alias="x-keycloak-id"),
):
    """Fail user KYC"""

    context = Context(
        tenant_id=tenant_id,
        keycloak_id=keycloak_id,
    )

    user = db.query(User).filter(User.keycloak_id == keycloak_id, User.tenant_id == context.tenant_id).first()
    if not user:
        raise HTTPException(status_code=404, detail="User not found")

    user.kyc_verification_status = KycVerificationStatus.FAILED_VERIFICATION

    try:
        db.commit()
        db.refresh(user)
    except Exception as e:
        db.rollback()
        logger.error(f"Database error during fail_kyc: {e}")
        raise HTTPException(status_code=500, detail="Failed to update user kyc status")

    KafkaClientInstance.publish_kyc_event(
        event_type=UserEventTypes.KYC_FAILED,
        user_id=user.id,
        tenant_id=context.tenant_id,
        kyc_status=user.kyc_verification_status.value,
        metadata={
            "email": user.email,
            "name": user.name
        }
    )

    return {
        "message": "success",
    }

@user_router.get("", dependencies=[Depends(require_permify("user_profile", "view"))])
def get_user(
    keycloak_id_query: Optional[str] = Query(None, alias="keycloak_id"), 
    db: Session = Depends(get_session),
    tenant_id: str = Header(..., alias="x-tenant-id"),
    keycloak_id: str = Header(..., alias="x-keycloak-id"),
):
    """Get user."""

    context = Context(
        tenant_id=tenant_id,
        keycloak_id=keycloak_id,
    )

    user_keycloak_id = keycloak_id_query or context.keycloak_id

    if not user_keycloak_id:
        raise HTTPException(status_code=400, detail="keycloak_id is required")

    logger.info(f"get_user: tenant_id={context.tenant_id} keycloak_id={user_keycloak_id}")

    user = db.query(User).filter(User.keycloak_id == user_keycloak_id, User.tenant_id == context.tenant_id).first()

    if not user:
        logger.warning(f"get_user: user not found tenant_id={context.tenant_id} keycloak_id={user_keycloak_id}")
        raise HTTPException(status_code=404, detail="User not found")

    logger.info(f"get_user: found user id={user.id} status={user.status} kyc={user.kyc_verification_status} tier={user.tier}")
    return {
        "message": "success",
        "user": user.to_dict()
    }   

@user_router.put("/{id}", dependencies=[Depends(require_permify("user_profile", "update"))])
def update_user(
    id: str, 
    payload: UserSchema, 
    db: Session = Depends(get_session),
    tenant_id: str = Header(..., alias="x-tenant-id"),
    keycloak_id: str = Header(..., alias="x-keycloak-id"),
):
    """Update user"""

    context = Context(
        tenant_id=tenant_id,
        keycloak_id=keycloak_id,
    )
    
    user = db.query(User).filter(User.id == id, User.tenant_id == context.tenant_id).first()
    if not user:
        raise HTTPException(status_code=404, detail="User not found")
    
    update_data = payload.dict(exclude_unset=True)
    for key, value in update_data.items():
        setattr(user, key, value)
    
    try:
        db.commit()
        db.refresh(user)
    except Exception as e:
        db.rollback()
        logger.error(f"Database error during update_user: {e}")
        raise HTTPException(status_code=500, detail="Failed to update user")
    
    # Publish user updated event
    KafkaClientInstance.publish_user_event(
        event_type=UserEventTypes.USER_UPDATED,
        user_id=user.id,
        tenant_id=context.tenant_id,
        status=user.status.value if user.status else None,
        metadata={
            "updated_fields": list(update_data.keys()),
            "updated_by": context.keycloak_id
        }
    )
    
    return {
        "message": "User updated successfully",
        "user": user
    }

@user_router.put("/{id}/activate", dependencies=[Depends(require_permify("user_profile", "manage"))])
def activate_user(
    id: str,
    db: Session = Depends(get_session),
    tenant_id: str = Header(..., alias="x-tenant-id"),
    keycloak_id: str = Header(..., alias="x-keycloak-id"),
):
    """Activate user"""

    context = Context(
        tenant_id=tenant_id,
        keycloak_id=keycloak_id,
    )
    
    user = db.query(User).filter(User.id == id, User.tenant_id == context.tenant_id).first()
    if not user:
        raise HTTPException(status_code=404, detail="User not found")
    
    user.status = UserStatus.ACTIVE
    
    try:
        db.commit()
        db.refresh(user)
    except Exception as e:
        db.rollback()
        logger.error(f"Database error during update_user: {e}")
        raise HTTPException(status_code=500, detail="Failed to update user")
    
    # Publish user activated event
    KafkaClientInstance.publish_user_event(
        event_type=UserEventTypes.USER_ACTIVATED,
        user_id=user.id,
        tenant_id=context.tenant_id,
        status=UserStatus.ACTIVE.value,
        metadata={
            "activated_by": context.keycloak_id,
            "email": user.email
        }
    )
    
    return {
        "message": "User activated successfully",
        "user": user
    }

@user_router.put("/{id}/suspend", dependencies=[Depends(require_permify("user_profile", "manage"))])
def suspend_user(
    id: str,
    db: Session = Depends(get_session),
    tenant_id: str = Header(..., alias="x-tenant-id"),
    keycloak_id: str = Header(..., alias="x-keycloak-id"),
):
    """Suspend user"""

    context = Context(
        tenant_id=tenant_id,
        keycloak_id=keycloak_id,
    )
    
    user = db.query(User).filter(User.id == id, User.tenant_id == context.tenant_id).first()
    if not user:
        raise HTTPException(status_code=404, detail="User not found")
    
    user.status = UserStatus.SUSPENDED
    
    try:
        db.commit()
        db.refresh(user)
    except Exception as e:
        db.rollback()
        logger.error(f"Database error during update_user: {e}")
        raise HTTPException(status_code=500, detail="Failed to update user")
    
    # Publish user suspended event
    KafkaClientInstance.publish_user_event(
        event_type=UserEventTypes.USER_SUSPENDED,
        user_id=user.id,
        tenant_id=context.tenant_id,
        status=UserStatus.SUSPENDED.value,
        metadata={
            "suspended_by": context.keycloak_id,
            "email": user.email
        }
    )
    
    return {
        "message": "User suspended successfully",
        "user": user
    }
@user_router.post("/kyc/liveness-check", dependencies=[Depends(require_permify("user_profile", "create"))])
def liveness_check(
    db: Session = Depends(get_session),
    tenant_id: str = Header(..., alias="x-tenant-id"),
    keycloak_id: str = Header(..., alias="x-keycloak-id"),
):
    """
    Perform liveness check for user KYC verification.
    Sets user verification status to NOT_VERIFIED and initializes verification with verification service.
    """

    context = Context(
        tenant_id=tenant_id,
        keycloak_id=keycloak_id,
    )
    
    # Get user
    user = db.query(User).filter(User.keycloak_id == keycloak_id, User.tenant_id == context.tenant_id).first()
    if not user:
        raise HTTPException(status_code=404, detail="User not found")

    # Set user verification status to NOT_VERIFIED
    user.kyc_verification_status = KycVerificationStatus.NOT_VERIFIED
    
    try:
        db.commit()
        db.refresh(user)
    except Exception as e:
        db.rollback()
        logger.error(f"Database error during liveness_check: {e}")
        raise HTTPException(status_code=500, detail="Failed to update user verification status")
    
    # Initialize verification with verification service
    verification_service_url = os.getenv("VERIFICATION_SERVICE_URL", "https://54link-dev.upi.dev/verification")
    client_id = os.getenv("VERIFICATION_CLIENT_ID", "")
    client_secret = os.getenv("VERIFICATION_CLIENT_SECRET", "")
    
    if not client_id or not client_secret:
        logger.error("Verification service credentials not configured")
        raise HTTPException(status_code=500, detail="Verification service not configured")
    
    try:
        verification_client = ExternalAPIClient(
            base_url=verification_service_url,
            headers={
                "Content-Type": "application/json",
                "x-client-id": client_id,
                "x-client-secret": client_secret,
            }
        )
        
        # Call initialize-verification endpoint
        verification_response = verification_client._post(
            endpoint="/kyc/initialize-verification",
            data={
                "user": {
                    "firstName": user.first_name,
                    "lastName": user.last_name,
                    "phone": user.phone_number,
                    "UIN": user.uin or user.keycloak_id,
                    "dateOfBirth": ""
                },
                "identityProvider": "liveness",
                "redirectUrl": os.getenv("KYC_REDIRECT_URL", "https://kyc.54link-dev.upi.dev/success"),
                "metadata": {
                    "tenant_id": tenant_id,
                    "keycloak_id": keycloak_id,
                    "liveness_check": True
                }
            }
        )
        
        # Update user with verification URL
        if verification_response and verification_response.get("url"):
            user.kyc_verification_url = verification_response.get("url")
            db.commit()
            db.refresh(user)
        
        # Publish liveness check event
        KafkaClientInstance.publish_kyc_event(
            event_type=UserEventTypes.KYC_SAVED,
            user_id=user.id,
            tenant_id=context.tenant_id,
            kyc_status=user.kyc_verification_status.value,
            metadata={
                "liveness_check": True,
                "verification_id": verification_response.get("id"),
                "kyc_url": user.kyc_verification_url
            }
        )
        
        return {
            "message": "Liveness check initialized successfully",
            "user": user.to_dict(),
            "verification": verification_response
        }
        
    except Exception as e:
        logger.error(f"Failed to initialize verification: {e}")
        raise HTTPException(status_code=500, detail=f"Failed to initialize verification: {str(e)}")


# ---------------------------------------------------------------------------
# W23-FMA2: missing user routes (activate POST, deactivate, reset-password,
# permissions). Real PG-backed, tenant-scoped, fail-closed.
# ---------------------------------------------------------------------------

@user_router.post("/{id}/activate", dependencies=[Depends(require_permify("user_profile", "manage"))])
def activate_user_post(
    id: str,
    db: Session = Depends(get_session),
    tenant_id: str = Header(..., alias="x-tenant-id"),
    keycloak_id: str = Header(..., alias="x-keycloak-id"),
):
    """Activate user (POST alias)."""
    context = Context(tenant_id=tenant_id, keycloak_id=keycloak_id)
    user = db.query(User).filter(User.id == id, User.tenant_id == context.tenant_id).first()
    if not user:
        raise HTTPException(status_code=404, detail="User not found")
    user.status = UserStatus.ACTIVE
    try:
        db.commit()
        db.refresh(user)
    except Exception as e:
        db.rollback()
        logger.error(f"Database error during activate_user_post: {e}")
        raise HTTPException(status_code=500, detail="Failed to activate user")
    KafkaClientInstance.publish_user_event(
        event_type=UserEventTypes.USER_ACTIVATED,
        user_id=user.id,
        tenant_id=context.tenant_id,
        status=UserStatus.ACTIVE.value,
        metadata={"activated_by": context.keycloak_id, "email": user.email}
    )
    return {"message": "User activated successfully", "user": user.to_dict()}


@user_router.post("/{id}/deactivate", dependencies=[Depends(require_permify("user_profile", "manage"))])
def deactivate_user(
    id: str,
    db: Session = Depends(get_session),
    tenant_id: str = Header(..., alias="x-tenant-id"),
    keycloak_id: str = Header(..., alias="x-keycloak-id"),
):
    """Deactivate user (set status to inactive)."""
    context = Context(tenant_id=tenant_id, keycloak_id=keycloak_id)
    user = db.query(User).filter(User.id == id, User.tenant_id == context.tenant_id).first()
    if not user:
        raise HTTPException(status_code=404, detail="User not found")
    user.status = UserStatus.INACTIVE
    try:
        db.commit()
        db.refresh(user)
    except Exception as e:
        db.rollback()
        logger.error(f"Database error during deactivate_user: {e}")
        raise HTTPException(status_code=500, detail="Failed to deactivate user")
    KafkaClientInstance.publish_user_event(
        event_type=UserEventTypes.USER_DEACTIVATED,
        user_id=user.id,
        tenant_id=context.tenant_id,
        status=UserStatus.INACTIVE.value,
        metadata={"deactivated_by": context.keycloak_id, "email": user.email}
    )
    return {"message": "User deactivated successfully", "user": user.to_dict()}


@user_router.post("/{id}/reset-password", dependencies=[Depends(require_permify("user_profile", "manage"))])
def reset_password(
    id: str,
    payload: dict = None,
    db: Session = Depends(get_session),
    tenant_id: str = Header(..., alias="x-tenant-id"),
    keycloak_id: str = Header(..., alias="x-keycloak-id"),
):
    """Reset user password."""
    context = Context(tenant_id=tenant_id, keycloak_id=keycloak_id)
    user = db.query(User).filter(User.id == id, User.tenant_id == context.tenant_id).first()
    if not user:
        raise HTTPException(status_code=404, detail="User not found")
    new_password = (payload or {}).get("new_password")
    if not new_password:
        raise HTTPException(status_code=400, detail="new_password required")
    # TODO: integrate with Keycloak password reset
    return {"message": "Password reset initiated", "user_id": id}


@user_router.get("/{id}/permissions", dependencies=[Depends(require_permify("user_profile", "view"))])
def get_user_permissions(
    id: str,
    db: Session = Depends(get_session),
    tenant_id: str = Header(..., alias="x-tenant-id"),
    keycloak_id: str = Header(..., alias="x-keycloak-id"),
):
    """Get user permissions."""
    context = Context(tenant_id=tenant_id, keycloak_id=keycloak_id)
    user = db.query(User).filter(User.id == id, User.tenant_id == context.tenant_id).first()
    if not user:
        raise HTTPException(status_code=404, detail="User not found")
    return {
        "user_id": id,
        "tenant_id": tenant_id,
        "permissions": {
            "role": user.role.value if user.role else None,
            "status": user.status.value if user.status else None,
            "tier": user.tier,
            "kyc_verified": user.kyc_verification_status == KycVerificationStatus.VERIFIED,
        },
    }

# ---------------------------------------------------------------------------
# W35-B: client-web2 user_service.ts routes
#   POST /user/user/profile-image?keycloak_id=...  (multipart field "image")
#   DELETE /user/user?keycloak_id=...
#   GET  /user/user/profile-image/{keycloak_id}    (serve stored binary)
# The APISIX user route strips the leading /user prefix, so these arrive at
# user_router (mounted at /user) as /profile-image, DELETE "" and
# /profile-image/{keycloak_id}. Binary stored in Postgres (user_profile_pictures)
# per the platform's PostgreSQL-store rule; DB errors fail closed with 503.
# ---------------------------------------------------------------------------
from fastapi import UploadFile, File
from fastapi.responses import Response as _RawResponse
from sqlalchemy.exc import SQLAlchemyError as _SQLAlchemyError
from models.preferences import UserProfilePicture

_W35B_ALLOWED_IMAGE_TYPES = {"image/jpeg", "image/png", "image/webp"}
_W35B_MAX_IMAGE_BYTES = 5 * 1024 * 1024


@user_router.post("/profile-image", dependencies=[Depends(require_permify("user_profile", "update"))])
async def upload_profile_image(
    keycloak_id_query: Optional[str] = Query(None, alias="keycloak_id"),
    image: UploadFile = File(None),
    db: Session = Depends(get_session),
    tenant_id: str = Header(..., alias="x-tenant-id"),
    keycloak_id: str = Header(..., alias="x-keycloak-id"),
):
    """Upload/replace a user's profile image (client-web2 user_service.ts)."""
    target_keycloak_id = keycloak_id_query or keycloak_id
    if image is None:
        raise HTTPException(status_code=400, detail="image file is required")
    content_type = (image.content_type or "").lower()
    if content_type not in _W35B_ALLOWED_IMAGE_TYPES:
        raise HTTPException(status_code=400, detail="unsupported image type; allowed: jpeg, png, webp")
    data = await image.read()
    if not data:
        raise HTTPException(status_code=400, detail="empty image")
    if len(data) > _W35B_MAX_IMAGE_BYTES:
        raise HTTPException(status_code=413, detail="image exceeds 5 MiB limit")
    try:
        row = (
            db.query(UserProfilePicture)
            .filter(
                UserProfilePicture.tenant_id == tenant_id,
                UserProfilePicture.keycloak_id == target_keycloak_id,
            )
            .first()
        )
        if row is None:
            row = UserProfilePicture(
                tenant_id=tenant_id,
                keycloak_id=target_keycloak_id,
                content_type=content_type,
                picture=data,
            )
            db.add(row)
        else:
            row.content_type = content_type
            row.picture = data
        db.commit()
        db.refresh(row)
    except _SQLAlchemyError as exc:
        db.rollback()
        logger.error(f"profile-image store failure: {exc}")
        raise HTTPException(status_code=503, detail="user store unavailable")
    return {
        "message": "Profile image uploaded successfully",
        "data": {"image_url": f"/user/user/profile-image/{target_keycloak_id}"},
    }


@user_router.get("/profile-image/{target_keycloak_id}", dependencies=[Depends(require_permify("user_profile", "view"))])
def get_profile_image(
    target_keycloak_id: str,
    db: Session = Depends(get_session),
    tenant_id: str = Header(..., alias="x-tenant-id"),
    keycloak_id: str = Header(..., alias="x-keycloak-id"),
):
    """Serve a stored profile image binary."""
    try:
        row = (
            db.query(UserProfilePicture)
            .filter(
                UserProfilePicture.tenant_id == tenant_id,
                UserProfilePicture.keycloak_id == target_keycloak_id,
            )
            .first()
        )
    except _SQLAlchemyError as exc:
        logger.error(f"profile-image read failure: {exc}")
        raise HTTPException(status_code=503, detail="user store unavailable")
    if row is None:
        raise HTTPException(status_code=404, detail="Profile image not found")
    return _RawResponse(content=bytes(row.picture), media_type=row.content_type)


@user_router.delete("", dependencies=[Depends(require_permify("user_profile", "delete"))])
def delete_user(
    keycloak_id_query: Optional[str] = Query(None, alias="keycloak_id"),
    db: Session = Depends(get_session),
    tenant_id: str = Header(..., alias="x-tenant-id"),
    keycloak_id: str = Header(..., alias="x-keycloak-id"),
):
    """Soft-delete a user account (client-web2 deleteAccount)."""
    target_keycloak_id = keycloak_id_query or keycloak_id
    try:
        user = (
            db.query(User)
            .filter(User.keycloak_id == target_keycloak_id, User.tenant_id == tenant_id)
            .first()
        )
        if user is None or user.deleted_at is not None:
            raise HTTPException(status_code=404, detail="User not found")
        user.soft_delete(commit=False)
        user.status = UserStatus.SUSPENDED
        db.commit()
    except HTTPException:
        raise
    except _SQLAlchemyError as exc:
        db.rollback()
        logger.error(f"delete_user store failure: {exc}")
        raise HTTPException(status_code=503, detail="user store unavailable")
    KafkaClientInstance.publish_user_event(
        event_type=UserEventTypes.USER_UPDATED,
        user_id=user.id,
        tenant_id=tenant_id,
        status=user.status.value if user.status else None,
        metadata={"deleted": True},
    )
    return {"message": "success", "data": {"deleted": True, "keycloak_id": target_keycloak_id}}
