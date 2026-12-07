"""Object-storage service — Apache OpenDAL backend (W36).

Keeps the historical S3Service API (upload_file / ensure_bucket / client
attribute shape) so callers are unchanged, but all object I/O now goes through
Apache OpenDAL. The store is configured by environment:

  OPENDAL_SCHEME=s3
  OPENDAL_S3_ENDPOINT      (e.g. http://minio:9000 — derived from MINIO_ENDPOINT)
  OPENDAL_S3_BUCKET        (derived from BUCKET_NAME)
  OPENDAL_S3_ACCESS_KEY_ID / OPENDAL_S3_SECRET_ACCESS_KEY (MINIO_ACCESS/SECRET)

Legacy MINIO_* env vars are honoured as the fallback source so existing
deployments keep working with zero config changes; new deployments can point
OPENDAL_* at any OpenDAL-supported backend (S3, GCS, Azure Blob, fs).

Fail-closed: backend errors raise StorageUnavailable; the API layer maps it
to HTTP 503. Bucket provisioning is an ops concern (mc/console/Terraform) —
OpenDAL intentionally does not create buckets.
"""
from typing import Optional
import os
import uuid
import threading

from minio.error import S3Error  # re-exported for callers that catch it  # noqa: F401


class StorageUnavailable(Exception):
    """Backend storage failed; API layer must return 503."""


_OPERATORS = {}
_LOCK = threading.Lock()


def _operator_for(bucket_name: str):
    import opendal  # lazy import
    if bucket_name in _OPERATORS:
        return _OPERATORS[bucket_name]
    with _LOCK:
        if bucket_name in _OPERATORS:
            return _OPERATORS[bucket_name]
        scheme = (os.environ.get("OPENDAL_SCHEME") or "s3").strip().lower()
        if scheme == "s3":
            op = opendal.Operator(
                "s3",
                bucket=bucket_name,
                endpoint=os.environ.get("OPENDAL_S3_ENDPOINT") or os.environ.get("MINIO_ENDPOINT", ""),
                region=os.environ.get("OPENDAL_S3_REGION", "us-east-1"),
                access_key_id=os.environ.get("OPENDAL_S3_ACCESS_KEY_ID") or os.environ.get("MINIO_ACCESS", ""),
                secret_access_key=os.environ.get("OPENDAL_S3_SECRET_ACCESS_KEY") or os.environ.get("MINIO_SECRET", ""),
            )
        elif scheme == "fs":
            root = os.environ.get("OPENDAL_FS_ROOT", "/var/lib/54bank/objects")
            op = opendal.Operator("fs", root=f"{root}/{bucket_name}")
        else:
            raise StorageUnavailable(f"unsupported OPENDAL_SCHEME for document-service: {scheme}")
        _OPERATORS[bucket_name] = op
        return op


class S3Service:
    """Drop-in replacement backed by Apache OpenDAL (constructor args retained
    for backward compatibility; env config takes precedence)."""

    def __init__(
        self,
        endpoint: str,
        access_key: str,
        secret_key: str,
        secure: bool = False,
    ):
        self.endpoint = endpoint
        self.access_key = access_key
        self.secret_key = secret_key
        self.secure = secure

    def ensure_bucket(self, bucket_name: str):
        """Buckets are provisioned by ops (mc/terraform/console). This validates
        reachability so a missing bucket fails fast with a clear error."""
        op = _operator_for(bucket_name)
        try:
            op.stat(".opendal-probe")
        except Exception as e:
            if "NotFound" in type(e).__name__ or "NoSuchKey" in str(e):
                return  # bucket reachable, probe key simply absent
            if "NoSuchBucket" in str(e):
                raise StorageUnavailable(
                    f"bucket '{bucket_name}' does not exist — provision it (mc mb / terraform); OpenDAL does not create buckets"
                ) from e
            raise StorageUnavailable(f"bucket '{bucket_name}' unreachable: {e}") from e

    def upload_file(
        self,
        bucket_name: str,
        file_obj,
        length: int,
        tenant_id: str,
        content_type: Optional[str] = None,
        object_name: Optional[str] = None
    ) -> str:
        """Upload object via OpenDAL and return its key (tenant-prefixed)."""
        self.ensure_bucket(bucket_name)
        if not object_name:
            object_name = tenant_id + "/" + str(uuid.uuid4())
        data = file_obj.read() if hasattr(file_obj, "read") else bytes(file_obj)
        try:
            _operator_for(bucket_name).write(object_name, data)
        except Exception as e:
            raise StorageUnavailable(f"object upload failed: {e}") from e
        return object_name

    def download_file(self, bucket_name: str, object_name: str) -> bytes:
        try:
            return _operator_for(bucket_name).read(object_name)
        except Exception as e:
            if "NotFound" in type(e).__name__ or "NoSuchKey" in str(e):
                raise FileNotFoundError(object_name) from e
            raise StorageUnavailable(f"object download failed: {e}") from e

    def delete_file(self, bucket_name: str, object_name: str) -> None:
        try:
            _operator_for(bucket_name).delete(object_name)
        except Exception as e:
            raise StorageUnavailable(f"object delete failed: {e}") from e
