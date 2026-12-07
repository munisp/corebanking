use actix_web::{web, App, HttpServer, HttpResponse};
use actix_web::HttpMessage;
use serde::{Deserialize, Serialize};
use sqlx::Row;

#[derive(Clone, Serialize, Deserialize)]
struct MiddlewareConfig {
    kafka_broker: String, redis_url: String, postgres_url: String, opensearch_url: String,
    keycloak_url: String, permify_url: String, dapr_url: String, fluvio_url: String,
    temporal_url: String, mojaloop_url: String, tigerbeetle_url: String, lakehouse_url: String,
    apisix_url: String, openappsec_url: String,
}

fn mw() -> MiddlewareConfig {
    MiddlewareConfig {
        kafka_broker: std::env::var("KAFKA_BROKER").unwrap_or_else(|_| "localhost:9092".into()),
        redis_url: std::env::var("REDIS_URL").unwrap_or_else(|_| "redis://localhost:6379".into()),
        postgres_url: std::env::var("DATABASE_URL").expect("DATABASE_URL must be set - refusing to boot with default database credentials"),
        opensearch_url: std::env::var("OPENSEARCH_URL").unwrap_or_else(|_| "http://localhost:9200".into()),
        keycloak_url: std::env::var("KEYCLOAK_URL").unwrap_or_else(|_| "http://localhost:8080".into()),
        permify_url: std::env::var("PERMIFY_URL").unwrap_or_else(|_| "http://localhost:3476".into()),
        dapr_url: std::env::var("DAPR_URL").unwrap_or_else(|_| "http://localhost:3500".into()),
        fluvio_url: std::env::var("FLUVIO_URL").unwrap_or_else(|_| "localhost:9003".into()),
        temporal_url: std::env::var("TEMPORAL_URL").unwrap_or_else(|_| "localhost:7233".into()),
        mojaloop_url: std::env::var("MOJALOOP_URL").unwrap_or_else(|_| "http://localhost:3002".into()),
        tigerbeetle_url: std::env::var("TIGERBEETLE_URL").unwrap_or_else(|_| "localhost:3000".into()),
        lakehouse_url: std::env::var("LAKEHOUSE_URL").unwrap_or_else(|_| "http://localhost:8181".into()),
        apisix_url: std::env::var("APISIX_URL").unwrap_or_else(|_| "http://localhost:9080".into()),
        openappsec_url: std::env::var("OPENAPPSEC_URL").unwrap_or_else(|_| "http://localhost:4000".into()),
    }
}

#[derive(Clone, Serialize, Deserialize, sqlx::FromRow)]
struct InterbankDeal {
    id: String,
    deal_type: String,
    counterparty_bank: String,
    counterparty_bic: String,
    direction: String,
    currency: String,
    principal: f64,
    rate: f64,
    tenor_days: i32,
    value_date: String,
    maturity_date: String,
    status: String,
    accrued_interest: f64,
    nibss_ref: String,
}

struct AppState {
    db: sqlx::PgPool,
}

// W12-RUSTFIX: CreateRequest was referenced by the wave-11 CRUD handlers but
// never defined (baseline did not compile). Fleet-canonical shape.
#[derive(Debug, Deserialize)]
struct CreateRequest {
    #[serde(default)]
    status: Option<String>,
    #[serde(default)]
    tenant_id: Option<String>,
    #[serde(flatten)]
    extra: std::collections::HashMap<String, serde_json::Value>,
}


async fn healthz() -> HttpResponse {
    HttpResponse::Ok().json(serde_json::json!({
        "status": "ok"
    }))
}

async fn readyz(data: web::Data<AppState>) -> HttpResponse {
    match sqlx::query("SELECT 1").fetch_one(&data.db).await {
        Ok(_) => HttpResponse::Ok().json(serde_json::json!({"ready": true, "db": "ok"})),
        Err(e) => HttpResponse::ServiceUnavailable().json(serde_json::json!({
            "ready": false, "error": "db_unavailable", "detail": e.to_string()
        })),
    }
}

async fn list_deals(req: actix_web::HttpRequest, data: web::Data<AppState>) -> HttpResponse {
    if let Err(resp) = check_jwt(&req).await { return resp; }
    if let Err(resp) = permify::require_permify(&req, "money_market_deal", "view").await { return resp; }
    let tenant_id = req.headers().get("x-tenant-id").and_then(|v| v.to_str().ok()).unwrap_or("");
    match sqlx::query_as::<_, InterbankDeal>(
        "SELECT id, deal_type, counterparty_bank, counterparty_bic, direction, currency, principal, rate, tenor_days, value_date, maturity_date, status, accrued_interest, nibss_ref FROM interbank_deals WHERE tenant_id = $1 OR $1 = '' ORDER BY value_date DESC"
    )
    .bind(tenant_id)
    .fetch_all(&data.db)
    .await {
        Ok(deals) => HttpResponse::Ok().json(serde_json::json!({ "items": deals, "total": deals.len() })),
        Err(e) => HttpResponse::ServiceUnavailable().json(serde_json::json!({
            "error": "db_error", "detail": e.to_string()
        })),
    }
}

async fn get_stats(req: actix_web::HttpRequest, data: web::Data<AppState>) -> HttpResponse {
    if let Err(resp) = check_jwt(&req).await { return resp; }
    if let Err(resp) = permify::require_permify(&req, "money_market_deal", "view").await { return resp; }
    let tenant_id = req.headers().get("x-tenant-id").and_then(|v| v.to_str().ok()).unwrap_or("");
    let row = match sqlx::query(
        "SELECT COUNT(*) as total, COUNT(*) FILTER (WHERE direction = 'lend') as lend_count, COUNT(*) FILTER (WHERE direction = 'borrow') as borrow_count, COUNT(*) FILTER (WHERE status = 'active') as active_count, SUM(principal) FILTER (WHERE direction = 'lend') as total_lent, SUM(principal) FILTER (WHERE direction = 'borrow') as total_borrowed, SUM(accrued_interest) as total_accrued, AVG(rate) FILTER (WHERE direction = 'lend') as avg_lending_rate FROM interbank_deals WHERE tenant_id = $1 OR $1 = ''"
    )
    .bind(tenant_id)
    .fetch_one(&data.db)
    .await {
        Ok(r) => r,
        Err(e) => return HttpResponse::ServiceUnavailable().json(serde_json::json!({
            "error": "db_error", "detail": e.to_string()
        })),
    };
    let total: i64 = row.try_get("total").unwrap_or(0);
    let active: i64 = row.try_get("active_count").unwrap_or(0);
    let total_lent: f64 = row.try_get("total_lent").unwrap_or(0.0);
    let total_borrowed: f64 = row.try_get("total_borrowed").unwrap_or(0.0);
    let total_accrued: f64 = row.try_get("total_accrued").unwrap_or(0.0);
    let avg_rate: f64 = row.try_get("avg_lending_rate").unwrap_or(0.0);
    HttpResponse::Ok().json(serde_json::json!({
        "total_deals": total, "active_deals": active,
        "total_lent": total_lent, "total_borrowed": total_borrowed,
        "net_position": total_lent - total_borrowed, "total_accrued_interest": total_accrued,
        "avg_lending_rate": avg_rate
    }))
}

// --- JWT Auth Check (fail-closed; N-2 remediation) ---
// Canonical pattern aligned with the C-10-repaired fleet (jwt-validator-rs /
// gl-engine-rs) and extended to RS256: tokens are verified against the Keycloak
// JWKS (KEYCLOAK_JWKS_URL, or derived from KEYCLOAK_REALM_URL) with a 300s cache
// and a 5s fetch timeout; HS256 via JWT_SECRET is supported when JWKS is not
// configured. 401 on missing/malformed/expired/unknown-kid tokens; 503 when the
// verification backend (JWKS endpoint or JWT_SECRET) is unavailable. Verified
// claims are stored in request extensions for downstream handlers.

#[derive(Debug, Clone)]
struct VerifiedClaims(serde_json::Value);

struct JwksCacheEntry {
    fetched_at: std::time::Instant,
    keys: jsonwebtoken::jwk::JwkSet,
}

static JWKS_CACHE: std::sync::OnceLock<std::sync::Mutex<Option<JwksCacheEntry>>> = std::sync::OnceLock::new();

fn jwks_cache() -> &'static std::sync::Mutex<Option<JwksCacheEntry>> {
    JWKS_CACHE.get_or_init(|| std::sync::Mutex::new(None))
}

fn jwks_url() -> Option<String> {
    if let Ok(u) = std::env::var("KEYCLOAK_JWKS_URL") {
        if !u.is_empty() {
            return Some(u);
        }
    }
    match std::env::var("KEYCLOAK_REALM_URL") {
        Ok(realm) if !realm.is_empty() => {
            Some(format!("{}/protocol/openid-connect/certs", realm.trim_end_matches('/')))
        }
        _ => None,
    }
}

async fn fetch_jwks() -> Result<jsonwebtoken::jwk::JwkSet, actix_web::HttpResponse> {
    const JWKS_TTL: std::time::Duration = std::time::Duration::from_secs(300);
    let url = match jwks_url() {
        Some(u) => u,
        None => {
            return Err(actix_web::HttpResponse::ServiceUnavailable().json(serde_json::json!({
                "error": "jwt_validation_unavailable",
                "detail": "no JWKS endpoint configured"
            })))
        }
    };
    {
        let cache = jwks_cache().lock().unwrap();
        if let Some(entry) = cache.as_ref() {
            if entry.fetched_at.elapsed() < JWKS_TTL {
                return Ok(entry.keys.clone());
            }
        }
    }
    let client = reqwest::Client::builder()
        .timeout(std::time::Duration::from_secs(5))
        .build()
        .map_err(|_| actix_web::HttpResponse::ServiceUnavailable().json(serde_json::json!({
            "error": "jwks_unavailable",
            "detail": "client init failed"
        })))?;
    let resp = client.get(&url).send().await.map_err(|_| {
        actix_web::HttpResponse::ServiceUnavailable().json(serde_json::json!({"error": "jwks_unavailable"}))
    })?;
    if !resp.status().is_success() {
        return Err(actix_web::HttpResponse::ServiceUnavailable().json(serde_json::json!({
            "error": "jwks_unavailable",
            "detail": "upstream returned error status"
        })));
    }
    let keys = resp.json::<jsonwebtoken::jwk::JwkSet>().await.map_err(|_| {
        actix_web::HttpResponse::ServiceUnavailable().json(serde_json::json!({
            "error": "jwks_unavailable",
            "detail": "malformed JWKS payload"
        }))
    })?;
    let mut cache = jwks_cache().lock().unwrap();
    *cache = Some(JwksCacheEntry { fetched_at: std::time::Instant::now(), keys: keys.clone() });
    Ok(keys)
}

fn apply_iss_aud(validation: &mut jsonwebtoken::Validation) {
    if let Ok(iss) = std::env::var("JWT_EXPECTED_ISS") {
        if !iss.is_empty() {
            validation.set_issuer(&[iss]);
        }
    }
    if let Ok(aud) = std::env::var("JWT_EXPECTED_AUD") {
        if !aud.is_empty() {
            validation.set_audience(&[aud]);
        }
    }
}

async fn verify_jwt_token(token: &str) -> Result<serde_json::Value, actix_web::HttpResponse> {
    let header = jsonwebtoken::decode_header(token)
        .map_err(|_| actix_web::HttpResponse::Unauthorized().json(serde_json::json!({"error": "malformed token header"})))?;
    match header.alg {
        jsonwebtoken::Algorithm::RS256 => {
            let kid = match header.kid.clone() {
                Some(k) if !k.is_empty() => k,
                _ => return Err(actix_web::HttpResponse::Unauthorized().json(serde_json::json!({"error": "missing kid"}))),
            };
            let jwks = fetch_jwks().await?;
            let jwk = match jwks.find(&kid) {
                Some(j) => j.clone(),
                None => {
                    {
                        let mut cache = jwks_cache().lock().unwrap();
                        *cache = None;
                    }
                    let refreshed = fetch_jwks().await?;
                    match refreshed.find(&kid) {
                        Some(j) => j.clone(),
                        None => {
                            return Err(actix_web::HttpResponse::Unauthorized().json(serde_json::json!({"error": "unknown kid"})))
                        }
                    }
                }
            };
            let key = jsonwebtoken::DecodingKey::from_jwk(&jwk)
                .map_err(|_| actix_web::HttpResponse::Unauthorized().json(serde_json::json!({"error": "invalid jwk"})))?;
            let mut validation = jsonwebtoken::Validation::new(jsonwebtoken::Algorithm::RS256);
            validation.validate_exp = true;
            validation.validate_nbf = true;
            apply_iss_aud(&mut validation);
            match jsonwebtoken::decode::<serde_json::Value>(token, &key, &validation) {
                Ok(data) => Ok(data.claims),
                Err(_) => Err(actix_web::HttpResponse::Unauthorized().json(serde_json::json!({"error": "invalid or expired token"}))),
            }
        }
        jsonwebtoken::Algorithm::HS256 => {
            let secret = match std::env::var("JWT_SECRET") {
                Ok(s) if !s.is_empty() => s,
                _ => {
                    return Err(actix_web::HttpResponse::ServiceUnavailable().json(serde_json::json!({
                        "error": "jwt_validation_unavailable",
                        "detail": "JWT_SECRET is not configured; refusing to validate"
                    })))
                }
            };
            let mut validation = jsonwebtoken::Validation::new(jsonwebtoken::Algorithm::HS256);
            validation.validate_exp = true;
            validation.validate_nbf = true;
            apply_iss_aud(&mut validation);
            match jsonwebtoken::decode::<serde_json::Value>(
                token,
                &jsonwebtoken::DecodingKey::from_secret(secret.as_bytes()),
                &validation,
            ) {
                Ok(data) => Ok(data.claims),
                Err(_) => Err(actix_web::HttpResponse::Unauthorized().json(serde_json::json!({"error": "invalid or expired token"}))),
            }
        }
        other => Err(actix_web::HttpResponse::Unauthorized().json(serde_json::json!({
            "error": format!("unsupported alg {:?}", other)
        }))),
    }
}

async fn check_jwt(req: &actix_web::HttpRequest) -> Result<serde_json::Value, actix_web::HttpResponse> {
    let path = req.path();
    if path == "/healthz" || path == "/readyz" || path == "/livez" || path == "/metrics" || path == "/health" {
        return Ok(serde_json::json!({}));
    }
    let header = match req.headers().get("Authorization").and_then(|v| v.to_str().ok()) {
        Some(h) => h,
        None => return Err(actix_web::HttpResponse::Unauthorized().json(serde_json::json!({"error": "missing Authorization header"}))),
    };
    let token = match header.strip_prefix("Bearer ") {
        Some(t) if !t.is_empty() => t,
        _ => return Err(actix_web::HttpResponse::Unauthorized().json(serde_json::json!({"error": "invalid auth header"}))),
    };
    let claims = verify_jwt_token(token).await?;
    req.extensions_mut().insert(VerifiedClaims(claims.clone()));
    Ok(claims)
}

/// Verified tenant id from JWT claims stored in request extensions (never from
/// raw request headers or caller-supplied body fields).
#[allow(dead_code)]
fn claims_tenant(req: &actix_web::HttpRequest) -> Option<String> {
    let ext = req.extensions();
    let claims = ext.get::<VerifiedClaims>()?;
    claims
        .0
        .get("tenant_id")
        .or_else(|| claims.0.get("tenant"))
        .and_then(|v| v.as_str())
        .map(String::from)
}


async fn get_v1_exposure(req: actix_web::HttpRequest, data: web::Data<AppState>) -> HttpResponse {
    if let Err(resp) = check_jwt(&req).await { return resp; }
    if let Err(resp) = permify::require_permify(&req, "money_market_deal", "view").await { return resp; }
    let tenant_id = req.headers().get("x-tenant-id").and_then(|v| v.to_str().ok()).unwrap_or("");
    if tenant_id.is_empty() {
        return HttpResponse::BadRequest().json(serde_json::json!({"error": "x-tenant-id header is required"}));
    }
    let rows = match sqlx::query(
        "SELECT counterparty_bank, currency,          SUM(CASE WHEN direction = 'lend' THEN principal ELSE -principal END) AS net_exposure,          SUM(principal) FILTER (WHERE direction = 'lend') AS gross_lent,          SUM(principal) FILTER (WHERE direction = 'borrow') AS gross_borrowed,          COUNT(*) FILTER (WHERE status = 'active') AS active_deals          FROM interbank_deals WHERE tenant_id = $1          GROUP BY counterparty_bank, currency ORDER BY counterparty_bank"
    )
    .bind(tenant_id)
    .fetch_all(&data.db)
    .await {
        Ok(r) => r,
        Err(e) => return HttpResponse::ServiceUnavailable().json(serde_json::json!({
            "error": "db_error", "detail": e.to_string()
        })),
    };
    let mut items = Vec::with_capacity(rows.len());
    let mut total_net: f64 = 0.0;
    for row in &rows {
        let net: f64 = row.try_get("net_exposure").unwrap_or(0.0);
        total_net += net;
        items.push(serde_json::json!({
            "counterparty": row.try_get::<String, _>("counterparty_bank").unwrap_or_default(),
            "currency": row.try_get::<String, _>("currency").unwrap_or_default(),
            "net_exposure": net,
            "gross_lent": row.try_get::<f64, _>("gross_lent").unwrap_or(0.0),
            "gross_borrowed": row.try_get::<f64, _>("gross_borrowed").unwrap_or(0.0),
            "active_deals": row.try_get::<i64, _>("active_deals").unwrap_or(0),
        }));
    }
    HttpResponse::Ok().json(serde_json::json!({
        "items": items, "total": items.len(), "total_net_exposure": total_net
    }))
}
#[actix_web::main]
async fn main() -> std::io::Result<()> {
    let port: u16 = std::env::var("PORT").unwrap_or_else(|_| "8166".into()).parse().unwrap_or(8166);
    let db_url = std::env::var("DATABASE_URL").expect("DATABASE_URL must be set");
    let db: sqlx::PgPool = match sqlx::postgres::PgPoolOptions::new()
        .max_connections(25)
        .acquire_timeout(std::time::Duration::from_secs(5))
        .connect(&db_url)
        .await
    {
        Ok(p) => p,
        Err(e) => {
            eprintln!("[interbank-lending-rs] FATAL: cannot connect to Postgres: {} — refusing to boot without durable store", e);
            std::process::exit(1);
        }
    };
    // Boot-time schema creation (fail-closed)
    if let Err(e) = sqlx::query(
        "CREATE TABLE IF NOT EXISTS interbank_deals (
            id TEXT PRIMARY KEY,
            deal_type TEXT NOT NULL,
            counterparty_bank TEXT NOT NULL,
            counterparty_bic TEXT NOT NULL,
            direction TEXT NOT NULL,
            currency TEXT NOT NULL,
            principal DOUBLE PRECISION NOT NULL DEFAULT 0,
            rate DOUBLE PRECISION NOT NULL DEFAULT 0,
            tenor_days INTEGER NOT NULL DEFAULT 0,
            value_date TEXT NOT NULL,
            maturity_date TEXT NOT NULL,
            status TEXT NOT NULL DEFAULT 'active',
            accrued_interest DOUBLE PRECISION NOT NULL DEFAULT 0,
            nibss_ref TEXT NOT NULL,
            tenant_id TEXT NOT NULL DEFAULT '',
            created_at TIMESTAMPTZ DEFAULT NOW()
        )"
    )
    .execute(&db)
    .await {
        eprintln!("[interbank-lending-rs] FATAL: schema init failed: {} — refusing to boot", e);
        std::process::exit(1);
    }
    for ddl in [
        "CREATE INDEX IF NOT EXISTS idx_ibd_tenant ON interbank_deals(tenant_id)",
        "CREATE INDEX IF NOT EXISTS idx_ibd_status ON interbank_deals(status)",
        "CREATE INDEX IF NOT EXISTS idx_ibd_direction ON interbank_deals(direction)",
    ] {
        if let Err(e) = sqlx::query(ddl).execute(&db).await {
            eprintln!("[interbank-lending-rs] FATAL: index init failed: {} — refusing to boot", e);
            std::process::exit(1);
        }
    }
    // Seed initial data if table is empty
    let count: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM interbank_deals")
        .fetch_one(&db)
        .await
        .unwrap_or(0);
    if count == 0 {
        let seeds = vec![
            ("IB-001", "call_placement", "First Bank of Nigeria", "FBNINGLA", "lend", "NGN", 5_000_000_000.0_f64, 12.5_f64, 7, "2026-05-01", "2026-05-08", "active", 11_986_301.37_f64, "NIBSS-IB-2026050101", ""),
            ("IB-002", "overnight", "Access Bank Plc", "ABORNGLA", "borrow", "NGN", 3_000_000_000.0_f64, 11.75_f64, 1, "2026-05-09", "2026-05-10", "active", 965_753.42_f64, "NIBSS-IB-2026050901", ""),
            ("IB-003", "term_deposit", "Zenith Bank Plc", "ZELOINGLA", "lend", "NGN", 10_000_000_000.0_f64, 14.25_f64, 30, "2026-04-15", "2026-05-15", "active", 93_698_630.14_f64, "NIBSS-IB-2026041501", ""),
            ("IB-004", "takeback", "GTBank Plc", "GTBIINGLA", "borrow", "NGN", 2_000_000_000.0_f64, 13.0_f64, 14, "2026-04-28", "2026-05-12", "matured", 9_972_602.74_f64, "NIBSS-IB-2026042801", ""),
            ("IB-005", "repo", "UBA Plc", "UBAINLG0", "lend", "NGN", 7_500_000_000.0_f64, 15.0_f64, 90, "2026-03-01", "2026-05-30", "active", 215_753_424.66_f64, "NIBSS-IB-2026030101", ""),
            ("IB-006", "call_placement", "Stanbic IBTC", "SBICNLAG", "lend", "USD", 10_000_000.0_f64, 5.25_f64, 30, "2026-04-10", "2026-05-10", "matured", 43_150.68_f64, "NIBSS-IB-2026041001", ""),
        ];
        for s in seeds {
            let _ = sqlx::query(
                "INSERT INTO interbank_deals (id, deal_type, counterparty_bank, counterparty_bic, direction, currency, principal, rate, tenor_days, value_date, maturity_date, status, accrued_interest, nibss_ref, tenant_id)
                 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)
                 ON CONFLICT (id) DO NOTHING"
            )
            .bind(s.0).bind(s.1).bind(s.2).bind(s.3).bind(s.4).bind(s.5)
            .bind(s.6).bind(s.7).bind(s.8).bind(s.9).bind(s.10).bind(s.11)
            .bind(s.12).bind(s.13).bind(s.14)
            .execute(&db).await;
        }
    }
    let data = web::Data::new(AppState { db: db.clone() });
    println!("Interbank Lending Service running on port {}", port);
    HttpServer::new(move || {
        App::new()
            .app_data(data.clone())
            .route("/healthz", web::get().to(healthz))
            .route("/readyz", web::get().to(readyz))
            .route("/v1/interbank/deals", web::get().to(list_deals))
            .route("/v1/interbank/stats", web::get().to(get_stats))
            .route("/v1/exposure", web::get().to(get_v1_exposure))
    }).bind(("0.0.0.0", port))?.run().await
}

async fn update_record(data: web::Data<AppState>, path: web::Path<String>, body: web::Json<CreateRequest>) -> HttpResponse {
    let id = path.into_inner();
    let status = body.status.clone().unwrap_or_else(|| "updated".to_string());

    let mut tx = match data.db.begin().await {
        Ok(t) => t,
        Err(e) => { return HttpResponse::ServiceUnavailable().json(serde_json::json!({"error": e.to_string()})); }
    };
    let result = sqlx::query("UPDATE service_configs SET status = $1, updated_at = NOW() WHERE id = $2::uuid")
        .bind(&status)
        .bind(&id)
        .execute(&mut *tx)
        .await;

    match result {
        Ok(_) => {
            let payload = serde_json::json!({"id": &id, "status": &status});
            if let Err(e) = sqlx::query("INSERT INTO outbox (event_type, aggregate_id, payload) VALUES ($1, $2, $3)")
                .bind("service_configs.updated")
                .bind(&id)
                .bind(&payload)
                .execute(&mut *tx).await {
                    return HttpResponse::ServiceUnavailable().json(serde_json::json!({"error": e.to_string()}));
                }
            if let Err(e) = tx.commit().await {
                return HttpResponse::ServiceUnavailable().json(serde_json::json!({"error": e.to_string()}));
            }
            HttpResponse::Ok().json(serde_json::json!({"id": &id, "status": &status}))
        }
        Err(e) => HttpResponse::ServiceUnavailable().json(serde_json::json!({"error": e.to_string()}))
    }
}

async fn delete_record(data: web::Data<AppState>, path: web::Path<String>) -> HttpResponse {
    let id = path.into_inner();
    let mut tx = match data.db.begin().await {
        Ok(t) => t,
        Err(e) => { return HttpResponse::ServiceUnavailable().json(serde_json::json!({"error": e.to_string()})); }
    };
    if let Err(e) = sqlx::query("UPDATE service_configs SET status = 'deleted', updated_at = NOW() WHERE id = $1::uuid")
        .bind(&id)
        .execute(&mut *tx)
        .await {
        return HttpResponse::ServiceUnavailable().json(serde_json::json!({"error": e.to_string()}));
    }

    let payload = serde_json::json!({"id": &id});
    if let Err(e) = sqlx::query("INSERT INTO outbox (event_type, aggregate_id, payload) VALUES ($1, $2, $3)")
        .bind("service_configs.deleted")
        .bind(&id)
        .bind(&payload)
        .execute(&mut *tx).await {
            return HttpResponse::ServiceUnavailable().json(serde_json::json!({"error": e.to_string()}));
        }

    if let Err(e) = tx.commit().await {
        return HttpResponse::ServiceUnavailable().json(serde_json::json!({"error": e.to_string()}));
    }
    HttpResponse::NoContent().finish()
}

// Wave-12 B5-P1-D-D: Permify authorization guard module.
mod permify;
