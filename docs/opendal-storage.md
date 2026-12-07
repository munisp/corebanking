# OpenDAL Object Storage (W36)

Apache OpenDAL is the platform's **object/blob storage layer**. All document,
statement, archive and evidence payloads go through one abstraction and can be
backed by S3/MinIO, GCS, Azure Blob or local filesystem with zero code changes.

## Boundary (important)

- OpenDAL owns **blobs only**. The transactional ledger, balances, and all
  financial records stay in **PostgreSQL** — object storage is not a database.
- Services keep metadata + `sha256` in Postgres; the blob lives behind a
  tenant-prefixed `storage_key` (`{tenant_id}/...`). Reads verify the hash
  before serving (integrity), and backend errors fail closed with **503**.

## Configuration (env)

| Variable | Purpose |
|---|---|
| `OPENDAL_SCHEME` | `s3` (default in doc services), `fs`, `gcs`, `azblob`, `memory` (tests) |
| `OPENDAL_S3_ENDPOINT` / `OPENDAL_S3_BUCKET` / `OPENDAL_S3_REGION` | S3/MinIO target |
| `OPENDAL_S3_ACCESS_KEY_ID` / `OPENDAL_S3_SECRET_ACCESS_KEY` | credentials |
| `OPENDAL_FS_ROOT` | root dir for `fs` (default `/var/lib/54bank/objects`) |
| `OPENDAL_GCS_BUCKET` / `OPENDAL_GCS_CREDENTIAL_PATH` | GCS |
| `OPENDAL_AZBLOB_CONTAINER` / `_ACCOUNT_NAME` / `_ACCOUNT_KEY` | Azure Blob |

Legacy `MINIO_*` env vars are honored as fallback by `document-service`, so
existing deployments keep working unchanged.

## Shared module

`shared/storage/py/opendal_store.py` — canonical implementation
(`put/get/stat/exists/delete`, `tenant_key` with traversal guard,
`StorageUnavailable` → 503, `ObjectNotFound` → 404). Python services vendor a
copy next to their `main.py` (same pattern as `permify_guard.py`).

## Integrated services (W36)

- **document-service** — `services/s3service.py` re-implemented on OpenDAL
  (same `S3Service` API; upload + new download/delete helpers; buckets are
  ops-provisioned — OpenDAL intentionally does not create buckets).
- **document-management-py** — uploads store blobs in OpenDAL when
  `OPENDAL_SCHEME` is set (fallback: PG `bytea` for legacy deployments);
  `document_files` gains `storage_key` + `sha256`; new
  `GET /v1/documents/{id}/content` streams the blob with integrity check.

## Python dependency

`opendal` (PyPI, Apache-2.0). Add to the service image:
`pip install opendal==0.47.*`

## Rollout

1. Provision the bucket/container (`mc mb 54bank-documents` or Terraform).
2. Set `OPENDAL_*` on the service deployment; keep `MINIO_*` during transition.
3. Existing PG-`bytea` documents keep working (read fallback); new uploads go
   to the object store. Optional migration: re-write old rows' blobs to
   OpenDAL and null `content`.
