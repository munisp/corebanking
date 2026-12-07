import uuid

from database import Base
from .mixins import TimestampMixin

from sqlalchemy import String, UniqueConstraint
from sqlalchemy.dialects.postgresql import UUID, JSONB, LargeBinary
from sqlalchemy.orm import Mapped, mapped_column


class UserPreference(Base, TimestampMixin):
    """Per-user UI/UX preference payload (theme, language, dashboard layout).

    W35: backs GET/PUT /preferences (mobile-app user_provider.dart).
    Keyed by (tenant_id, keycloak_id) so every principal has at most one row.
    """

    __tablename__ = "user_preferences"
    __table_args__ = (
        UniqueConstraint("tenant_id", "keycloak_id", name="uq_user_preferences_principal"),
    )

    id: Mapped[uuid.UUID] = mapped_column(
        UUID(as_uuid=True), primary_key=True, default=uuid.uuid4
    )
    tenant_id: Mapped[str] = mapped_column(String, nullable=False, index=True)
    keycloak_id: Mapped[str] = mapped_column(String, nullable=False, index=True)
    preferences: Mapped[dict] = mapped_column(JSONB, nullable=False, default=dict)


class UserNotificationSetting(Base, TimestampMixin):
    """Per-user notification channel settings (push/email/sms toggles).

    W35: backs GET/PUT /notifications/settings (mobile-app user_provider.dart).
    """

    __tablename__ = "user_notification_settings"
    __table_args__ = (
        UniqueConstraint("tenant_id", "keycloak_id", name="uq_user_notification_settings_principal"),
    )

    id: Mapped[uuid.UUID] = mapped_column(
        UUID(as_uuid=True), primary_key=True, default=uuid.uuid4
    )
    tenant_id: Mapped[str] = mapped_column(String, nullable=False, index=True)
    keycloak_id: Mapped[str] = mapped_column(String, nullable=False, index=True)
    settings: Mapped[dict] = mapped_column(JSONB, nullable=False, default=dict)


class UserProfilePicture(Base, TimestampMixin):
    """Per-user profile picture binary.

    W35: backs POST /profile/picture (mobile-app user_provider.dart).
    Binary stored in Postgres (bytea) — no external object store dependency,
    consistent with the platform's PostgreSQL-store-per-language rule.
    """

    __tablename__ = "user_profile_pictures"
    __table_args__ = (
        UniqueConstraint("tenant_id", "keycloak_id", name="uq_user_profile_pictures_principal"),
    )

    id: Mapped[uuid.UUID] = mapped_column(
        UUID(as_uuid=True), primary_key=True, default=uuid.uuid4
    )
    tenant_id: Mapped[str] = mapped_column(String, nullable=False, index=True)
    keycloak_id: Mapped[str] = mapped_column(String, nullable=False, index=True)
    content_type: Mapped[str] = mapped_column(String, nullable=False)
    picture: Mapped[bytes] = mapped_column(LargeBinary, nullable=False)
