"""54Bank shared object-storage layer — Apache OpenDAL.

Single storage abstraction for all platform object/blob data (documents,
statements, archives, evidence bundles). The transactional ledger and all
financial records remain in PostgreSQL; OpenDAL owns BLOBS ONLY.

Backend is selected by environment (no code changes between deployments):
  OPENDAL_SCHEME            fs | s3 | gcs | azblob | memory (tests only)
  OPENDAL_FS_ROOT           root dir for fs (e.g. /var/lib/54bank/objects)
  OPENDAL_S3_BUCKET         bucket name (s3)
  OPENDAL_S3_ENDPOINT       e.g. https://minio.54bank.svc:9000 (s3)
  OPENDAL_S3_REGION         default "us-east-1" (MinIO-compatible)
  OPENDAL_S3_ACCESS_KEY_ID / OPENDAL_S3_SECRET_ACCESS_KEY
  OPENDAL_GCS_BUCKET / OPENDAL_GCS_CREDENTIAL_PATH (gcs)
  OPENDAL_AZBLOB_CONTAINER / OPENDAL_AZBLOB_ACCOUNT_NAME / OPENDAL_AZBLOB_ACCOUNT_KEY

Fail-closed contract: every backend error raises StorageUnavailable; services
MUST map it to HTTP 503 (never fall back to empty/in-memory success).
"""
from __future__ import annotations

import os
import threading


class StorageUnavailable(Exception):
    """Backend storage could not complete the operation. Map to HTTP 503."""


class ObjectNotFound(Exception):
    """Requested object does not exist. Map to HTTP 404."""


_OPERATOR = None
_LOCK = threading.Lock()


def _build_operator():
    scheme = (os.environ.get("OPENDAL_SCHEME") or "").strip().lower()
    if not scheme:
        return None
    import opendal  # lazy import: services without storage never pay for it
    if scheme == "fs":
        root = os.environ.get("OPENDAL_FS_ROOT", "/var/lib/54bank/objects")
        return opendal.Operator("fs", root=root)
    if scheme == "s3":
        bucket = os.environ.get("OPENDAL_S3_BUCKET", "")
        if not bucket:
            raise StorageUnavailable("OPENDAL_S3_BUCKET is required when OPENDAL_SCHEME=s3")
        kwargs = {
            "bucket": bucket,
            "endpoint": os.environ.get("OPENDAL_S3_ENDPOINT", ""),
            "region": os.environ.get("OPENDAL_S3_REGION", "us-east-1"),
            "access_key_id": os.environ.get("OPENDAL_S3_ACCESS_KEY_ID", ""),
            "secret_access_key": os.environ.get("OPENDAL_S3_SECRET_ACCESS_KEY", ""),
        }
        return opendal.Operator("s3", **{k: v for k, v in kwargs.items() if v})
    if scheme == "gcs":
        bucket = os.environ.get("OPENDAL_GCS_BUCKET", "")
        if not bucket:
            raise StorageUnavailable("OPENDAL_GCS_BUCKET is required when OPENDAL_SCHEME=gcs")
        kwargs = {"bucket": bucket}
        cred = os.environ.get("OPENDAL_GCS_CREDENTIAL_PATH", "")
        if cred:
            kwargs["credential_path"] = cred
        return opendal.Operator("gcs", **kwargs)
    if scheme == "azblob":
        container = os.environ.get("OPENDAL_AZBLOB_CONTAINER", "")
        if not container:
            raise StorageUnavailable("OPENDAL_AZBLOB_CONTAINER is required when OPENDAL_SCHEME=azblob")
        return opendal.Operator(
            "azblob",
            container=container,
            account_name=os.environ.get("OPENDAL_AZBLOB_ACCOUNT_NAME", ""),
            account_key=os.environ.get("OPENDAL_AZBLOB_ACCOUNT_KEY", ""),
        )
    if scheme == "memory":
        return opendal.Operator("memory")
    raise StorageUnavailable(f"unsupported OPENDAL_SCHEME: {scheme}")


def configured() -> bool:
    """True when OPENDAL_SCHEME is set (storage layer active for this deployment)."""
    return bool((os.environ.get("OPENDAL_SCHEME") or "").strip())


def _op():
    global _OPERATOR
    if _OPERATOR is None:
        with _LOCK:
            if _OPERATOR is None:
                _OPERATOR = _build_operator()
    if _OPERATOR is None:
        raise StorageUnavailable("OPENDAL_SCHEME is not set")
    return _OPERATOR


def tenant_key(tenant_id: str, name: str) -> str:
    """Canonical tenant-prefixed object key; blocks path traversal."""
    if not tenant_id:
        raise ValueError("tenant_id is required for object keys")
    clean = (name or "").lstrip("/")
    if ".." in clean.split("/"):
        raise ValueError("object name must not contain '..'")
    return f"{tenant_id}/{clean}"


def put(key: str, data: bytes) -> None:
    try:
        _op().write(key, data)
    except Exception as e:  # opendal raises its own error hierarchy
        raise StorageUnavailable(f"object write failed: {e}") from e


def get(key: str) -> bytes:
    try:
        return _op().read(key)
    except Exception as e:
        if "NotFound" in type(e).__name__ or "NotFound" in str(e):
            raise ObjectNotFound(key) from e
        raise StorageUnavailable(f"object read failed: {e}") from e


def stat(key: str):
    try:
        return _op().stat(key)
    except Exception as e:
        if "NotFound" in type(e).__name__ or "NotFound" in str(e):
            raise ObjectNotFound(key) from e
        raise StorageUnavailable(f"object stat failed: {e}") from e


def exists(key: str) -> bool:
    try:
        stat(key)
        return True
    except ObjectNotFound:
        return False


def delete(key: str) -> None:
    try:
        _op().delete(key)
    except Exception as e:
        raise StorageUnavailable(f"object delete failed: {e}") from e
