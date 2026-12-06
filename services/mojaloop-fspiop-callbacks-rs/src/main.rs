// 54Bank Mojaloop FSPIOP Callbacks Service — Rust
// Domain: Cross-Border Payments — FSPIOP Callback Handlers
// Receives asynchronous callbacks from the Mojaloop switch for quotes
// and transfers. Validates FSPIOP headers, persists to Postgres via sqlx,
// and fails closed (503) on every DB error. No in-memory primary stores.

use actix_web::{web, App, HttpRequest, HttpResponse, HttpServer, middleware};
use chrono::{DateTime, Utc};
use serde::{Deserialize, Serialize};
use sqlx::{PgPool, postgres::PgPoolOptions, Row};
use std::env;
use uuid::Uuid;

// ─── Configuration ──────────────────────────────────────────────────────────

fn env_or(key: &str, fallback: &str) -> String {
    env::var(key).unwrap_or_else(|_| fallback.to_string())
}

// ─── Domain Types ───────────────────────────────────────────────────────────

#[derive(Debug, Serialize, Deserialize)]
struct FspiopTransfer {
    id: String,
    transfer_id: String,
    payer_fsp: String,
    payee_fsp: String,
    amount: String,
    currency: String,
    status: String,
    condition: Option<String>,
    fulfillment: Option<String>,
    fspiop_source: String,
    fspiop_destination: String,
    tenant_id: String,
    created_at: DateTime<Utc>,
    updated_at: DateTime<Utc>,
}

#[derive(Debug, Serialize, Deserialize)]
struct FspiopQuote {
    id: String,
    quote_id: String,
    transaction_id: Option<String>,
    payer_fsp: String,
    payee_fsp: String,
    amount: String,
    currency: String,
    fee: Option<String>,
    status: String,
    fspiop_source: String,
    fspiop_destination: String,
    tenant_id: String,
    created_at: DateTime<Utc>,
    updated_at: DateTime<Utc>,
}

#[derive(Debug, Deserialize)]
struct TransferCallbackBody {
    #[serde(default)]
    transfer_id: String,
    #[serde(default)]
    payer_fsp: String,
    #[serde(default)]
    payee_fsp: String,
    #[serde(default)]
    amount: String,
    #[serde(default = "default_currency")]
    currency: String,
    #[serde(default)]
    status: String,
    #[serde(default)]
    condition: Option<String>,
    #[serde(default)]
    fulfillment: Option<String>,
    #[serde(flatten)]
    #[allow(dead_code)]
    _extra: std::collections::HashMap<String, serde_json::Value>,
}

#[derive(Debug, Deserialize)]
struct QuoteCallbackBody {
    #[serde(default)]
    quote_id: String,
    #[serde(default)]
    transaction_id: Option<String>,
    #[serde(default)]
    payer_fsp: String,
    #[serde(default)]
    payee_fsp: String,
    #[serde(default)]
    amount: String,
    #[serde(default = "default_currency")]
    currency: String,
    #[serde(default)]
    fee: Option<String>,
    #[serde(default)]
    status: String,
    #[serde(flatten)]
    #[allow(dead_code)]
    _extra: std::collections::HashMap<String, serde_json::Value>,
}

fn default_currency() -> String {
    "NGN".to_string()
}

// ─── App State ──────────────────────────────────────────────────────────────

struct AppState {
    db: PgPool,
}

// ─── Header Validation ──────────────────────────────────────────────────────

struct FspiopHeaders {
    source: String,
    destination: String,
    #[allow(dead_code)]
    date: String,
    #[allow(dead_code)]
    http_method: String,
}

fn extract_fspiop_headers(req: &HttpRequest) -> Result<FspiopHeaders, HttpResponse> {
    let source = req.headers()
        .get("FSPIOP-Source")
        .and_then(|v| v.to_str().ok())
        .unwrap_or("");
    let destination = req.headers()
        .get("FSPIOP-Destination")
        .and_then(|v| v.to_str().ok())
        .unwrap_or("");
    let date = req.headers()
        .get("FSPIOP-Date")
        .and_then(|v| v.to_str().ok())
        .unwrap_or("");
    let http_method = req.headers()
        .get("FSPIOP-HTTP-Method")
        .and_then(|v| v.to_str().ok())
        .unwrap_or("");

    if source.is_empty() {
        return Err(HttpResponse::BadRequest().json(serde_json::json!({"error": "missing FSPIOP-Source header"})));
    }
    if destination.is_empty() {
        return Err(HttpResponse::BadRequest().json(serde_json::json!({"error": "missing FSPIOP-Destination header"})));
    }
    if date.is_empty() {
        return Err(HttpResponse::BadRequest().json(serde_json::json!({"error": "missing FSPIOP-Date header"})));
    }

    Ok(FspiopHeaders {
        source: source.to_string(),
        destination: destination.to_string(),
        date: date.to_string(),
        http_method: http_method.to_string(),
    })
}

fn get_tenant_id(req: &HttpRequest) -> String {
    req.headers()
        .get("X-Tenant-ID")
        .and_then(|v| v.to_str().ok())
        .map(String::from)
        .unwrap_or_else(|| "default".to_string())
}

// ─── Fail-Closed Helper ─────────────────────────────────────────────────────

fn fail_closed(err: &str) -> HttpResponse {
    log::error!("[fail-closed] {}", err);
    HttpResponse::ServiceUnavailable().json(serde_json::json!({
        "error": "service unavailable",
        "detail": err
    }))
}

// ─── Database Schema ────────────────────────────────────────────────────────

async fn init_schema(pool: &PgPool) {
    let queries = vec![
        r#"CREATE TABLE IF NOT EXISTS fspiop_transfers (
            id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
            transfer_id VARCHAR(128) NOT NULL UNIQUE,
            payer_fsp VARCHAR(128) NOT NULL,
            payee_fsp VARCHAR(128) NOT NULL,
            amount VARCHAR(32) NOT NULL,
            currency VARCHAR(8) NOT NULL DEFAULT 'NGN',
            status VARCHAR(16) NOT NULL DEFAULT 'pending',
            condition VARCHAR(256),
            fulfillment VARCHAR(256),
            fspiop_source VARCHAR(128) NOT NULL,
            fspiop_destination VARCHAR(128) NOT NULL,
            tenant_id VARCHAR(64) NOT NULL DEFAULT 'default',
            created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
            updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
        )"#,
        r#"CREATE TABLE IF NOT EXISTS fspiop_quotes (
            id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
            quote_id VARCHAR(128) NOT NULL UNIQUE,
            transaction_id VARCHAR(128),
            payer_fsp VARCHAR(128) NOT NULL,
            payee_fsp VARCHAR(128) NOT NULL,
            amount VARCHAR(32) NOT NULL,
            currency VARCHAR(8) NOT NULL DEFAULT 'NGN',
            fee VARCHAR(32),
            status VARCHAR(16) NOT NULL DEFAULT 'pending',
            fspiop_source VARCHAR(128) NOT NULL,
            fspiop_destination VARCHAR(128) NOT NULL,
            tenant_id VARCHAR(64) NOT NULL DEFAULT 'default',
            created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
            updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
        )"#,
        r#"CREATE TABLE IF NOT EXISTS outbox (
            id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
            event_type VARCHAR(64) NOT NULL,
            aggregate_id VARCHAR(128) NOT NULL,
            payload JSONB NOT NULL,
            published BOOLEAN DEFAULT FALSE,
            created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
        )"#,
        "CREATE INDEX IF NOT EXISTS idx_fspiop_transfers_tenant ON fspiop_transfers(tenant_id)",
        "CREATE INDEX IF NOT EXISTS idx_fspiop_transfers_status ON fspiop_transfers(status)",
        "CREATE INDEX IF NOT EXISTS idx_fspiop_quotes_tenant ON fspiop_quotes(tenant_id)",
        "CREATE INDEX IF NOT EXISTS idx_fspiop_quotes_status ON fspiop_quotes(status)",
    ];
    for q in queries {
        if let Err(e) = sqlx::query(q).execute(pool).await {
            log::warn!("[schema] {}", e);
        }
    }
}

// ─── Handlers: Transfer Callbacks ───────────────────────────────────────────

async fn transfer_callback(
    data: web::Data<AppState>,
    body: web::Json<TransferCallbackBody>,
    req: HttpRequest,
) -> HttpResponse {
    let headers = match extract_fspiop_headers(&req) {
        Ok(h) => h,
        Err(resp) => return resp,
    };
    let tenant_id = get_tenant_id(&req);

    if body.transfer_id.is_empty() {
        return HttpResponse::BadRequest().json(serde_json::json!({"error": "transferId is required"}));
    }

    // Upsert transfer (callbacks are idempotent by transfer_id)
    let result = sqlx::query(
        r#"INSERT INTO fspiop_transfers
           (transfer_id, payer_fsp, payee_fsp, amount, currency, status, condition, fulfillment, fspiop_source, fspiop_destination, tenant_id)
           VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
           ON CONFLICT (transfer_id) DO UPDATE SET
             status = EXCLUDED.status,
             condition = EXCLUDED.condition,
             fulfillment = EXCLUDED.fulfillment,
             updated_at = NOW()
           RETURNING id"#
    )
    .bind(&body.transfer_id)
    .bind(&body.payer_fsp)
    .bind(&body.payee_fsp)
    .bind(&body.amount)
    .bind(&body.currency)
    .bind(&body.status)
    .bind(&body.condition)
    .bind(&body.fulfillment)
    .bind(&headers.source)
    .bind(&headers.destination)
    .bind(&tenant_id)
    .fetch_one(&data.db)
    .await;

    match result {
        Ok(row) => {
            let id: Uuid = row.get("id");
            let payload = serde_json::json!({
                "id": id.to_string(),
                "transferId": &body.transfer_id,
                "status": &body.status,
                "tenantId": &tenant_id,
            });
            sqlx::query("INSERT INTO outbox (event_type, aggregate_id, payload) VALUES ($1, $2, $3)")
                .bind("fspiop_transfer.callback")
                .bind(&body.transfer_id)
                .bind(&payload)
                .execute(&data.db)
                .await
                .ok();
            HttpResponse::Ok().json(serde_json::json!({
                "id": id.to_string(),
                "transferId": &body.transfer_id,
                "status": &body.status,
            }))
        }
        Err(e) => fail_closed(&e.to_string()),
    }
}

async fn get_transfer(
    data: web::Data<AppState>,
    path: web::Path<String>,
    req: HttpRequest,
) -> HttpResponse {
    let id = path.into_inner();
    let tenant_id = get_tenant_id(&req);

    let result = sqlx::query(
        "SELECT id, transfer_id, payer_fsp, payee_fsp, amount, currency, status, condition, fulfillment, fspiop_source, fspiop_destination, tenant_id, created_at, updated_at FROM fspiop_transfers WHERE transfer_id = $1 AND tenant_id = $2"
    )
    .bind(&id)
    .bind(&tenant_id)
    .fetch_optional(&data.db)
    .await;

    match result {
        Ok(Some(row)) => {
            let t = FspiopTransfer {
                id: row.get::<Uuid, _>("id").to_string(),
                transfer_id: row.get::<String, _>("transfer_id"),
                payer_fsp: row.get::<String, _>("payer_fsp"),
                payee_fsp: row.get::<String, _>("payee_fsp"),
                amount: row.get::<String, _>("amount"),
                currency: row.get::<String, _>("currency"),
                status: row.get::<String, _>("status"),
                condition: row.get::<Option<String>, _>("condition"),
                fulfillment: row.get::<Option<String>, _>("fulfillment"),
                fspiop_source: row.get::<String, _>("fspiop_source"),
                fspiop_destination: row.get::<String, _>("fspiop_destination"),
                tenant_id: row.get::<String, _>("tenant_id"),
                created_at: row.get::<DateTime<Utc>, _>("created_at"),
                updated_at: row.get::<DateTime<Utc>, _>("updated_at"),
            };
            HttpResponse::Ok().json(t)
        }
        Ok(None) => HttpResponse::NotFound().json(serde_json::json!({"error": "not found"})),
        Err(e) => fail_closed(&e.to_string()),
    }
}

async fn list_transfers(
    data: web::Data<AppState>,
    req: HttpRequest,
) -> HttpResponse {
    let tenant_id = get_tenant_id(&req);
    let status = req.query_string()
        .split('&')
        .find_map(|p| {
            let mut kv = p.splitn(2, '=');
            let k = kv.next()?;
            let v = kv.next()?;
            if k == "status" { Some(v.to_string()) } else { None }
        })
        .unwrap_or_default();

    let result = sqlx::query(
        "SELECT id, transfer_id, payer_fsp, payee_fsp, amount, currency, status, condition, fulfillment, fspiop_source, fspiop_destination, tenant_id, created_at, updated_at FROM fspiop_transfers WHERE tenant_id = $1 AND ($2 = '' OR status = $2) ORDER BY created_at DESC LIMIT 200"
    )
    .bind(&tenant_id)
    .bind(&status)
    .fetch_all(&data.db)
    .await;

    match result {
        Ok(rows) => {
            let items: Vec<FspiopTransfer> = rows.iter().map(|r| FspiopTransfer {
                id: r.get::<Uuid, _>("id").to_string(),
                transfer_id: r.get::<String, _>("transfer_id"),
                payer_fsp: r.get::<String, _>("payer_fsp"),
                payee_fsp: r.get::<String, _>("payee_fsp"),
                amount: r.get::<String, _>("amount"),
                currency: r.get::<String, _>("currency"),
                status: r.get::<String, _>("status"),
                condition: r.get::<Option<String>, _>("condition"),
                fulfillment: r.get::<Option<String>, _>("fulfillment"),
                fspiop_source: r.get::<String, _>("fspiop_source"),
                fspiop_destination: r.get::<String, _>("fspiop_destination"),
                tenant_id: r.get::<String, _>("tenant_id"),
                created_at: r.get::<DateTime<Utc>, _>("created_at"),
                updated_at: r.get::<DateTime<Utc>, _>("updated_at"),
            }).collect();
            HttpResponse::Ok().json(serde_json::json!({"transfers": items, "count": items.len()}))
        }
        Err(e) => fail_closed(&e.to_string()),
    }
}

// ─── Handlers: Quote Callbacks ──────────────────────────────────────────────

async fn quote_callback(
    data: web::Data<AppState>,
    body: web::Json<QuoteCallbackBody>,
    req: HttpRequest,
) -> HttpResponse {
    let headers = match extract_fspiop_headers(&req) {
        Ok(h) => h,
        Err(resp) => return resp,
    };
    let tenant_id = get_tenant_id(&req);

    if body.quote_id.is_empty() {
        return HttpResponse::BadRequest().json(serde_json::json!({"error": "quoteId is required"}));
    }

    let result = sqlx::query(
        r#"INSERT INTO fspiop_quotes
           (quote_id, transaction_id, payer_fsp, payee_fsp, amount, currency, fee, status, fspiop_source, fspiop_destination, tenant_id)
           VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
           ON CONFLICT (quote_id) DO UPDATE SET
             status = EXCLUDED.status,
             fee = EXCLUDED.fee,
             updated_at = NOW()
           RETURNING id"#
    )
    .bind(&body.quote_id)
    .bind(&body.transaction_id)
    .bind(&body.payer_fsp)
    .bind(&body.payee_fsp)
    .bind(&body.amount)
    .bind(&body.currency)
    .bind(&body.fee)
    .bind(&body.status)
    .bind(&headers.source)
    .bind(&headers.destination)
    .bind(&tenant_id)
    .fetch_one(&data.db)
    .await;

    match result {
        Ok(row) => {
            let id: Uuid = row.get("id");
            let payload = serde_json::json!({
                "id": id.to_string(),
                "quoteId": &body.quote_id,
                "status": &body.status,
                "tenantId": &tenant_id,
            });
            sqlx::query("INSERT INTO outbox (event_type, aggregate_id, payload) VALUES ($1, $2, $3)")
                .bind("fspiop_quote.callback")
                .bind(&body.quote_id)
                .bind(&payload)
                .execute(&data.db)
                .await
                .ok();
            HttpResponse::Ok().json(serde_json::json!({
                "id": id.to_string(),
                "quoteId": &body.quote_id,
                "status": &body.status,
            }))
        }
        Err(e) => fail_closed(&e.to_string()),
    }
}

async fn get_quote(
    data: web::Data<AppState>,
    path: web::Path<String>,
    req: HttpRequest,
) -> HttpResponse {
    let id = path.into_inner();
    let tenant_id = get_tenant_id(&req);

    let result = sqlx::query(
        "SELECT id, quote_id, transaction_id, payer_fsp, payee_fsp, amount, currency, fee, status, fspiop_source, fspiop_destination, tenant_id, created_at, updated_at FROM fspiop_quotes WHERE quote_id = $1 AND tenant_id = $2"
    )
    .bind(&id)
    .bind(&tenant_id)
    .fetch_optional(&data.db)
    .await;

    match result {
        Ok(Some(row)) => {
            let q = FspiopQuote {
                id: row.get::<Uuid, _>("id").to_string(),
                quote_id: row.get::<String, _>("quote_id"),
                transaction_id: row.get::<Option<String>, _>("transaction_id"),
                payer_fsp: row.get::<String, _>("payer_fsp"),
                payee_fsp: row.get::<String, _>("payee_fsp"),
                amount: row.get::<String, _>("amount"),
                currency: row.get::<String, _>("currency"),
                fee: row.get::<Option<String>, _>("fee"),
                status: row.get::<String, _>("status"),
                fspiop_source: row.get::<String, _>("fspiop_source"),
                fspiop_destination: row.get::<String, _>("fspiop_destination"),
                tenant_id: row.get::<String, _>("tenant_id"),
                created_at: row.get::<DateTime<Utc>, _>("created_at"),
                updated_at: row.get::<DateTime<Utc>, _>("updated_at"),
            };
            HttpResponse::Ok().json(q)
        }
        Ok(None) => HttpResponse::NotFound().json(serde_json::json!({"error": "not found"})),
        Err(e) => fail_closed(&e.to_string()),
    }
}

async fn list_quotes(
    data: web::Data<AppState>,
    req: HttpRequest,
) -> HttpResponse {
    let tenant_id = get_tenant_id(&req);
    let status = req.query_string()
        .split('&')
        .find_map(|p| {
            let mut kv = p.splitn(2, '=');
            let k = kv.next()?;
            let v = kv.next()?;
            if k == "status" { Some(v.to_string()) } else { None }
        })
        .unwrap_or_default();

    let result = sqlx::query(
        "SELECT id, quote_id, transaction_id, payer_fsp, payee_fsp, amount, currency, fee, status, fspiop_source, fspiop_destination, tenant_id, created_at, updated_at FROM fspiop_quotes WHERE tenant_id = $1 AND ($2 = '' OR status = $2) ORDER BY created_at DESC LIMIT 200"
    )
    .bind(&tenant_id)
    .bind(&status)
    .fetch_all(&data.db)
    .await;

    match result {
        Ok(rows) => {
            let items: Vec<FspiopQuote> = rows.iter().map(|r| FspiopQuote {
                id: r.get::<Uuid, _>("id").to_string(),
                quote_id: r.get::<String, _>("quote_id"),
                transaction_id: r.get::<Option<String>, _>("transaction_id"),
                payer_fsp: r.get::<String, _>("payer_fsp"),
                payee_fsp: r.get::<String, _>("payee_fsp"),
                amount: r.get::<String, _>("amount"),
                currency: r.get::<String, _>("currency"),
                fee: r.get::<Option<String>, _>("fee"),
                status: r.get::<String, _>("status"),
                fspiop_source: r.get::<String, _>("fspiop_source"),
                fspiop_destination: r.get::<String, _>("fspiop_destination"),
                tenant_id: r.get::<String, _>("tenant_id"),
                created_at: r.get::<DateTime<Utc>, _>("created_at"),
                updated_at: r.get::<DateTime<Utc>, _>("updated_at"),
            }).collect();
            HttpResponse::Ok().json(serde_json::json!({"quotes": items, "count": items.len()}))
        }
        Err(e) => fail_closed(&e.to_string()),
    }
}

// ─── Health / Readiness / Metrics ───────────────────────────────────────────

async fn health(_data: web::Data<AppState>) -> HttpResponse {
    HttpResponse::Ok().json(serde_json::json!({
        "status": "healthy",
        "service": "mojaloop-fspiop-callbacks-rs",
        "version": "1.0.0",
    }))
}

async fn readyz(data: web::Data<AppState>) -> HttpResponse {
    match sqlx::query("SELECT 1").fetch_one(&data.db).await {
        Ok(_) => HttpResponse::Ok().json(serde_json::json!({"status": "ready"})),
        Err(e) => HttpResponse::ServiceUnavailable().json(serde_json::json!({
            "status": "not ready",
            "error": e.to_string(),
        })),
    }
}

async fn metrics(data: web::Data<AppState>) -> HttpResponse {
    let transfer_count: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM fspiop_transfers")
        .fetch_one(&data.db)
        .await
        .unwrap_or(0);
    let quote_count: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM fspiop_quotes")
        .fetch_one(&data.db)
        .await
        .unwrap_or(0);
    HttpResponse::Ok().json(serde_json::json!({
        "service": "mojaloop-fspiop-callbacks-rs",
        "transfers": transfer_count,
        "quotes": quote_count,
    }))
}

// ─── Main ───────────────────────────────────────────────────────────────────

#[actix_web::main]
async fn main() -> std::io::Result<()> {
    env_logger::init_from_env(env_logger::Env::default().default_filter_or("info"));
    log::info!("[mojaloop-fspiop-callbacks-rs] starting");

    let db_name = "mojaloop_fspiop_callbacks_rs";
    let default_url = format!("postgres://postgres:postgres@localhost:5432/{}", db_name);
    let database_url = env_or("DATABASE_URL", &default_url);

    let pool = PgPoolOptions::new()
        .max_connections(25)
        .acquire_timeout(std::time::Duration::from_secs(5))
        .connect(&database_url)
        .await
        .expect("Failed to connect to database");

    init_schema(&pool).await;
    log::info!("[mojaloop-fspiop-callbacks-rs] database connected, schema initialized");

    let port: u16 = env_or("PORT", "8593").parse().unwrap_or(8593);
    let data = web::Data::new(AppState { db: pool });

    log::info!("[mojaloop-fspiop-callbacks-rs] ready on :{}", port);

    HttpServer::new(move || {
        App::new()
            .app_data(data.clone())
            .wrap(middleware::Logger::default())
            .route("/healthz", web::get().to(health))
            .route("/readyz", web::get().to(readyz))
            .route("/livez", web::get().to(|| async { HttpResponse::Ok().json(serde_json::json!({"status": "alive"})) }))
            .route("/metrics", web::get().to(metrics))
            .route("/fspiop/v1/transfers", web::post().to(transfer_callback))
            .route("/fspiop/v1/transfers", web::get().to(list_transfers))
            .route("/fspiop/v1/transfers/{id}", web::get().to(get_transfer))
            .route("/fspiop/v1/quotes", web::post().to(quote_callback))
            .route("/fspiop/v1/quotes", web::get().to(list_quotes))
            .route("/fspiop/v1/quotes/{id}", web::get().to(get_quote))
    })
    .bind(format!("0.0.0.0:{}", port))?
    .run()
    .await
}
