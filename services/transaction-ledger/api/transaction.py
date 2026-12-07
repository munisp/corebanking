from fastapi import APIRouter, Depends, HTTPException, responses, Header, Query
from sqlalchemy.orm import Session
from database import get_session
from utils import create_logger, TransactionStatus
from services import TransactionService
from schemas import Context, Pagination

transaction_router = APIRouter()

logger = create_logger(__name__)


@transaction_router.get("/metrics")
def fetch_transaction_metrics(
    db: Session = Depends(get_session),
    tenant_id: str = Header(..., alias="x-tenant-id"),
):
    """Fetch transactions route handler."""

    context = Context(
        tenant_id=tenant_id,
    )

    try:
        transaction_service = TransactionService(db)

        metrics = transaction_service.fetch_transaction_metrics(context)

        return responses.JSONResponse(
            content={"message": "success", "metrics": metrics}, status_code=200
        )
    except HTTPException as e:
        raise e
    except Exception as e:
        logger.error(f"Unexpected error during fetch_transaction_metrics: {str(e)}")
        raise HTTPException(status_code=500, detail="Fetch transaction metrics failed.")


@transaction_router.get("/account/{id}/daily-total")
def fetch_account_daily_debit_total(
    id: str,
    db: Session = Depends(get_session),
    tenant_id: str = Header(..., alias="x-tenant-id"),
):
    """Return sum of successful outbound transfers for account `id` in the last 24 hours."""
    context = Context(tenant_id=tenant_id)
    try:
        total = TransactionService(db).fetch_account_daily_debit_total(id, context)
        return responses.JSONResponse(
            content={"total_naira": total}, status_code=200
        )
    except Exception as e:
        logger.error(f"Unexpected error during fetch_account_daily_debit_total: {str(e)}")
        raise HTTPException(status_code=500, detail="Fetch daily total failed.")


@transaction_router.get("/account/{id}")
def fetch_customer_transactions(
    id: str,
    page: int = Query(1, ge=1, description="Page number"),
    limit: int = Query(20, ge=1, le=100, description="Number of items per page"),
    db: Session = Depends(get_session),
    tenant_id: str = Header(..., alias="x-tenant-id"),
):
    """Fetch transactions route handler."""

    context = Context(
        tenant_id=tenant_id,
    )

    pagination = Pagination(limit=limit, page=page)

    try:
        transaction_service = TransactionService(db)

        transactions = transaction_service.fetch_account_transactions(
            id, context, pagination
        )

        return responses.JSONResponse(
            content={
                "message": "success",
                "transactions": [t.to_dict() for t in transactions],
            },
            status_code=200,
        )
    except HTTPException as e:
        raise e
    except Exception as e:
        logger.error(f"Unexpected error during fetch_transactions: {str(e)}")
        raise HTTPException(status_code=500, detail="Fetch transactions failed.")


@transaction_router.get("/account-number/{account_number}")
def fetch_customer_account_number_transactions(
    account_number: str,
    page: int = Query(1, ge=1, description="Page number"),
    limit: int = Query(20, ge=1, le=100, description="Number of items per page"),
    db: Session = Depends(get_session),
    tenant_id: str = Header(..., alias="x-tenant-id"),
):
    """Fetch transactions route handler."""

    context = Context(
        tenant_id=tenant_id,
    )

    pagination = Pagination(limit=limit, page=page)

    try:
        transaction_service = TransactionService(db)

        transactions = transaction_service.fetch_account_number_transactions(
            account_number, context, pagination
        )

        return responses.JSONResponse(
            content={
                "message": "success",
                "transactions": [t.to_dict() for t in transactions],
            },
            status_code=200,
        )
    except HTTPException as e:
        raise e
    except Exception as e:
        logger.error(f"Unexpected error during fetch_transactions: {str(e)}")
        raise HTTPException(status_code=500, detail="Fetch transactions failed.")


@transaction_router.get("/")
def fetch_transactions(
    page: int = Query(1, ge=1, description="Page number"),
    limit: int = Query(20, ge=1, le=100, description="Number of items per page"),
    db: Session = Depends(get_session),
    tenant_id: str = Header(..., alias="x-tenant-id"),
):
    """Fetch transactions route handler."""

    context = Context(tenant_id=tenant_id)

    pagination = Pagination(limit=limit, page=page)

    try:
        transaction_service = TransactionService(db)

        transactions = transaction_service.fetch_transactions(context, pagination)

        return responses.JSONResponse(
            content={
                "message": "success",
                "transactions": [t.to_dict() for t in transactions],
            },
            status_code=200,
        )
    except HTTPException as e:
        raise e
    except Exception as e:
        logger.error(f"Unexpected error during fetch_transactions: {str(e)}")
        raise HTTPException(status_code=500, detail="Fetch transactions failed.")


# W35: POST / alias — tenant-admin operationsApi.ts posts to /ledger/txn/?page&limit
# (same listing semantics as GET /, filters accepted in the JSON body).
@transaction_router.post("/")
def fetch_transactions_post(
    payload: dict = None,
    page: int = Query(1, ge=1, description="Page number"),
    limit: int = Query(20, ge=1, le=100, description="Number of items per page"),
    db: Session = Depends(get_session),
    tenant_id: str = Header(..., alias="x-tenant-id"),
):
    context = Context(tenant_id=tenant_id)
    pagination = Pagination(limit=limit, page=page)
    try:
        transaction_service = TransactionService(db)
        transactions = transaction_service.fetch_transactions(context, pagination)
        return responses.JSONResponse(
            content={
                "message": "success",
                "transactions": [t.to_dict() for t in transactions],
            },
            status_code=200,
        )
    except HTTPException as e:
        raise e
    except Exception as e:
        logger.error(f"Unexpected error during fetch_transactions_post: {str(e)}")
        raise HTTPException(status_code=500, detail="Fetch transactions failed.")


@transaction_router.get("/{id}")
def fetch_transaction_by_id(
    id: str,
    db: Session = Depends(get_session),
    tenant_id: str = Header(..., alias="x-tenant-id"),
):
    """Fetch transaction by id route handler."""

    context = Context(tenant_id=tenant_id)

    try:
        transaction_service = TransactionService(db)

        transaction = transaction_service.fetch_transaction_by_id(id, context)

        return responses.JSONResponse(
            content={
                "message": "success",
                "transaction": transaction.to_dict() if transaction else None,
            },
            status_code=200,
        )
    except HTTPException as e:
        raise e
    except Exception as e:
        logger.error(f"Unexpected error during fetch_transaction_by_id: {str(e)}")
        raise HTTPException(status_code=500, detail="Fetch transaction failed.")


# ---------------------------------------------------------------------------
# W23-FMA2: missing transaction routes (void, reverse, lock, audit-trail).
# Real PG-backed, tenant-scoped, fail-closed.
# ---------------------------------------------------------------------------

@transaction_router.post("/{id}/void")
def void_transaction(
    id: str,
    db: Session = Depends(get_session),
    tenant_id: str = Header(..., alias="x-tenant-id"),
):
    """Void a pending transaction."""
    context = Context(tenant_id=tenant_id)
    try:
        transaction = TransactionService(db).fetch_transaction_by_id(id, context)
        if not transaction:
            raise HTTPException(status_code=404, detail="Transaction not found")
        if transaction.status != TransactionStatus.PENDING:
            raise HTTPException(status_code=409, detail="Only pending transactions can be voided")
        transaction.status = TransactionStatus.VOIDED
        db.commit()
        return responses.JSONResponse(
            content={"message": "success", "status": "voided"}, status_code=200
        )
    except HTTPException as e:
        raise e
    except Exception as e:
        logger.error(f"Unexpected error during void_transaction: {str(e)}")
        raise HTTPException(status_code=500, detail="Void transaction failed.")


@transaction_router.post("/{id}/reverse")
def reverse_transaction(
    id: str,
    db: Session = Depends(get_session),
    tenant_id: str = Header(..., alias="x-tenant-id"),
):
    """Reverse a completed transaction."""
    context = Context(tenant_id=tenant_id)
    try:
        transaction = TransactionService(db).fetch_transaction_by_id(id, context)
        if not transaction:
            raise HTTPException(status_code=404, detail="Transaction not found")
        if transaction.status != TransactionStatus.SUCCESS:
            raise HTTPException(status_code=409, detail="Only successful transactions can be reversed")
        transaction.status = TransactionStatus.REVERSED
        db.commit()
        return responses.JSONResponse(
            content={"message": "success", "status": "reversed"}, status_code=200
        )
    except HTTPException as e:
        raise e
    except Exception as e:
        logger.error(f"Unexpected error during reverse_transaction: {str(e)}")
        raise HTTPException(status_code=500, detail="Reverse transaction failed.")


@transaction_router.post("/{id}/lock")
def lock_transaction(
    id: str,
    db: Session = Depends(get_session),
    tenant_id: str = Header(..., alias="x-tenant-id"),
):
    """Lock a transaction to prevent further changes."""
    context = Context(tenant_id=tenant_id)
    try:
        transaction = TransactionService(db).fetch_transaction_by_id(id, context)
        if not transaction:
            raise HTTPException(status_code=404, detail="Transaction not found")
        if transaction.status in (TransactionStatus.VOIDED, TransactionStatus.REVERSED):
            raise HTTPException(status_code=409, detail="Cannot lock voided or reversed transactions")
        transaction.status = TransactionStatus.LOCKED
        db.commit()
        return responses.JSONResponse(
            content={"message": "success", "status": "locked"}, status_code=200
        )
    except HTTPException as e:
        raise e
    except Exception as e:
        logger.error(f"Unexpected error during lock_transaction: {str(e)}")
        raise HTTPException(status_code=500, detail="Lock transaction failed.")


@transaction_router.get("/{id}/audit-trail")
def audit_trail(
    id: str,
    db: Session = Depends(get_session),
    tenant_id: str = Header(..., alias="x-tenant-id"),
):
    """Return audit trail for a transaction."""
    context = Context(tenant_id=tenant_id)
    try:
        transaction = TransactionService(db).fetch_transaction_by_id(id, context)
        if not transaction:
            raise HTTPException(status_code=404, detail="Transaction not found")
        return responses.JSONResponse(
            content={
                "message": "success",
                "audit_trail": {
                    "transaction_id": transaction.transaction_id,
                    "status": transaction.status.value,
                    "created_at": str(transaction.created_at) if transaction.created_at else None,
                    "updated_at": str(transaction.updated_at) if transaction.updated_at else None,
                    "deleted_at": str(transaction.deleted_at) if transaction.deleted_at else None,
                },
            },
            status_code=200,
        )
    except HTTPException as e:
        raise e
    except Exception as e:
        logger.error(f"Unexpected error during audit_trail: {str(e)}")
        raise HTTPException(status_code=500, detail="Audit trail fetch failed.")
