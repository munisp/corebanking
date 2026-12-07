from sqlalchemy import Column, String, DateTime, Text, Index
from sqlalchemy.sql import func
from database import Base


class DeveloperPlatformRecord(Base):
    __tablename__ = "developer_platform_records"

    id = Column(String(64), primary_key=True)
    tenant_id = Column(String(64), nullable=False, index=True)
    record_type = Column(String(64), nullable=False, index=True)
    record_key = Column(String(256), nullable=False)
    data_json = Column(Text, nullable=False, default="{}")
    created_at = Column(DateTime(timezone=True), server_default=func.now())
    updated_at = Column(DateTime(timezone=True), server_default=func.now(), onupdate=func.now())

    __table_args__ = (
        Index("ix_devplat_tenant_type_key", "tenant_id", "record_type", "record_key", unique=True),
    )
