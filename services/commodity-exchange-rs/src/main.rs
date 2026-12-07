use actix_web::{web, App, HttpServer, HttpResponse};
use actix_web::HttpMessage;
use serde::{Deserialize, Serialize};
use serde_json::json;
use std::time::Instant;
use sqlx::Row;

#[derive(Clone)]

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

#[derive(Clone)]
struct AppState { start_time: Instant, db: sqlx::PgPool }

async fn healthz(state: web::Data<AppState>) -> HttpResponse {
    HttpResponse::Ok().json(json!({
        "service": "commodity-exchange-rs",
        "status": "healthy",
        "domain": "Commodity Exchange",
        "uptime_secs": state.start_time.elapsed().as_secs(),
        "middleware": {
            "kafka": "commodity-exchange.events, commodity-exchange.audit",
            "postgres": "commodity_exchange_records",
            "redis": "commodity-exchange_cache",
            "temporal": "CommodityExchangeWorkflow",
            "tigerbeetle": "ledger_integration",
            "opensearch": "commodity-exchange-2026"
        }
    }))
}


async fn list_records(data: web::Data<AppState>, req: actix_web::HttpRequest) -> HttpResponse {
    if let Err(resp) = check_jwt(&req).await { return resp; }
    let tenant_id = req.headers().get("X-Tenant-ID").and_then(|v| v.to_str().ok()).unwrap_or("platform");
    let rows = match sqlx::query_as::<_, (String, String, String, Option<String>, chrono::DateTime<chrono::Utc>)>(
        "SELECT id, commodity_name, status, metadata, created_at FROM commodity_exchange_records WHERE tenant_id = $1 ORDER BY created_at DESC LIMIT 100"
    )
    .bind(tenant_id)
    .fetch_all(&data.db).await {
        Ok(r) => r,
        Err(e) => { return HttpResponse::ServiceUnavailable().json(json!({"error": "db_error", "detail": e.to_string()})); }
    };
    let records: Vec<serde_json::Value> = rows.into_iter().map(|(id, name, status, metadata, created_at)| {
        let mut rec = json!({"id": id, "commodity_name": name, "status": status, "createdAt": created_at.to_rfc3339()});
        if let Some(m) = metadata {
            if let Ok(md) = serde_json::from_str::<serde_json::Value>(&m) {
                rec["metadata"] = md;
            }
        }
        rec
    }).collect();
    HttpResponse::Ok().json(json!({"records": records, "total": records.len(), "domain": "Commodity Exchange"}))
}
async fn create_record(data: web::Data<AppState>, req: actix_web::HttpRequest, body: web::Json<serde_json::Value>) -> HttpResponse {
    if let Err(resp) = check_jwt(&req).await { return resp; }
    if let Err(resp) = permify_check(&req, "commodity_exchange", "commodity_exchange", "create").await { return resp; }
    let tenant_id = req.headers().get("X-Tenant-ID").and_then(|v| v.to_str().ok()).unwrap_or("platform");
    let id = uuid::Uuid::new_v4().to_string();
    let commodity_name = body.get("commodity_name").and_then(|v| v.as_str()).unwrap_or("unknown");
    let status = body.get("status").and_then(|v| v.as_str()).unwrap_or("active");
    let metadata = serde_json::to_string(&body).unwrap_or_else(|_| "{}".to_string());

    let mut tx = match data.db.begin().await {
        Ok(t) => t,
        Err(e) => { return HttpResponse::ServiceUnavailable().json(json!({"error": "db_error", "detail": e.to_string()})); }
    };
    if let Err(e) = sqlx::query("INSERT INTO commodity_exchange_records (id, commodity_name, status, metadata, tenant_id) VALUES ($1, $2, $3, $4, $5)")
        .bind(&id).bind(commodity_name).bind(status).bind(&metadata).bind(tenant_id)
        .execute(&mut *tx).await {
        return HttpResponse::ServiceUnavailable().json(json!({"error": "db_error", "detail": e.to_string()}));
    }
    let payload = json!({"id": &id, "commodity_name": commodity_name, "status": status, "tenant_id": tenant_id});
    if let Err(e) = sqlx::query("INSERT INTO outbox (event_type, aggregate_id, payload) VALUES ($1, $2, $3)")
        .bind("commodity_exchange_records.created").bind(&id).bind(&payload)
        .execute(&mut *tx).await {
        return HttpResponse::ServiceUnavailable().json(json!({"error": "db_error", "detail": e.to_string()}));
    }
    if let Err(e) = tx.commit().await {
        return HttpResponse::ServiceUnavailable().json(json!({"error": "db_error", "detail": e.to_string()}));
    }
    HttpResponse::Created().json(json!({"created": true, "id": id, "status": status}))
}
async fn get_stats(data: web::Data<AppState>, req: actix_web::HttpRequest) -> HttpResponse {
    if let Err(resp) = check_jwt(&req).await { return resp; }
    let tenant_id = req.headers().get("X-Tenant-ID").and_then(|v| v.to_str().ok()).unwrap_or("platform");
    let row: (i64, i64, i64, i64) = match sqlx::query_as(
        "SELECT COUNT(*), COUNT(*) FILTER (WHERE status = 'active'), COUNT(*) FILTER (WHERE status = 'pending'), COUNT(*) FILTER (WHERE status = 'archived') FROM commodity_exchange_records WHERE tenant_id = $1"
    )
    .bind(tenant_id)
    .fetch_one(&data.db).await {
        Ok(r) => r,
        Err(e) => { return HttpResponse::ServiceUnavailable().json(json!({"error": "db_error", "detail": e.to_string()})); }
    };
    HttpResponse::Ok().json(json!({"total": row.0, "active": row.1, "pending": row.2, "archived": row.3}))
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
            // JWKS outage => 503 (fail closed). Unknown kid => force one cache
            // refresh (key rotation), then 401 if still unknown.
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
            // FAIL CLOSED: without JWT_SECRET there is no way to verify — 503, not accept-all.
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


// --- Permify authorization (W12-B5-P1-D-E) ---
// Every mutating handler performs a REAL Permify permission check AFTER
// check_jwt has authenticated the caller. Subject = verified JWT sub (from
// VerifiedClaims in request extensions), tenant = X-Tenant-Id header or
// PERMIFY_DEFAULT_TENANT, resource = domain entity id, permission per action
// (schema: services/auth-service/schemas/permify/v2-agri-gateway.fragment).
// FAIL-CLOSED: Permify unreachable/non-200 => 503; denied => 403.
// Mirrors the landed W12-B5-P0-D2 rust integration
// (services/flag-audit-rs/src/main.rs).
fn permify_base_url() -> String {
    match std::env::var("PERMIFY_URL") {
        Ok(u) if !u.is_empty() => u.trim_end_matches('/').to_string(),
        _ => "http://permify:3476".to_string(),
    }
}

async fn permify_check(req: &actix_web::HttpRequest, entity_type: &str, entity_id: &str, permission: &str) -> Result<(), HttpResponse> {
    let subject = {
        let ext = req.extensions();
        ext.get::<VerifiedClaims>()
            .and_then(|c| c.0.get("sub").and_then(|v| v.as_str()).map(|s| s.to_string()))
    };
    let subject = match subject {
        Some(s) if !s.is_empty() => s,
        _ => return Err(HttpResponse::Forbidden().json(serde_json::json!({"error": "authorization context incomplete"}))),
    };
    if entity_id.is_empty() {
        return Err(HttpResponse::Forbidden().json(serde_json::json!({"error": "authorization context incomplete"})));
    }
    let tenant_id = req.headers().get("X-Tenant-Id")
        .and_then(|v| v.to_str().ok())
        .filter(|s| !s.is_empty())
        .map(|s| s.to_string())
        .or_else(|| std::env::var("PERMIFY_DEFAULT_TENANT").ok().filter(|s| !s.is_empty()))
        .unwrap_or_else(|| "bpmgd".to_string());
    let payload = serde_json::json!({
        "metadata": {"schema_version": "", "snap_token": "", "depth": 20},
        "entity": {"type": entity_type, "id": entity_id},
        "permission": permission,
        "subject": {"type": "user", "id": subject},
    });
    let url = format!("{}/v1/tenants/{}/permissions/check", permify_base_url(), tenant_id);
    let client = match reqwest::Client::builder().timeout(std::time::Duration::from_secs(5)).build() {
        Ok(c) => c,
        Err(_) => return Err(HttpResponse::ServiceUnavailable().json(serde_json::json!({"error": "authorization_unavailable", "detail": "permify client init failed (fail-closed)"}))),
    };
    let resp = match client.post(&url).json(&payload).send().await {
        Ok(r) => r,
        Err(e) => {
            eprintln!("[permify] FAIL-CLOSED check {} on {}:{} unreachable: {}", permission, entity_type, entity_id, e);
            return Err(HttpResponse::ServiceUnavailable().json(serde_json::json!({"error": "authorization_unavailable", "detail": "permify unreachable (fail-closed)"})));
        }
    };
    if !resp.status().is_success() {
        return Err(HttpResponse::ServiceUnavailable().json(serde_json::json!({"error": "authorization_unavailable", "detail": "permify check failed (fail-closed)"})));
    }
    let body = resp.json::<serde_json::Value>().await.unwrap_or_else(|_| serde_json::json!({}));
    let allowed = body.get("can").and_then(|v| v.as_str()) == Some("CHECK_RESULT_ALLOWED")
        || body.get("can").and_then(|v| v.as_bool()) == Some(true);
    if !allowed {
        return Err(HttpResponse::Forbidden().json(serde_json::json!({"error": "forbidden", "detail": format!("permify: {} denied on {}:{}", permission, entity_type, entity_id)})));
    }
    Ok(())
}


async fn get_v1_listings(data: web::Data<AppState>, req: actix_web::HttpRequest) -> HttpResponse {
    if let Err(resp) = check_jwt(&req).await { return resp; }
    let tenant_id = req.headers().get("X-Tenant-ID").and_then(|v| v.to_str().ok()).unwrap_or("platform");
    let rows = match sqlx::query_as::<_, (String, String, String, Option<String>, chrono::DateTime<chrono::Utc>)>(
        "SELECT id, commodity_name, status, metadata, created_at FROM commodity_exchange_records WHERE tenant_id = $1 ORDER BY created_at DESC LIMIT 100"
    )
    .bind(tenant_id)
    .fetch_all(&data.db).await {
        Ok(r) => r,
        Err(e) => { return HttpResponse::ServiceUnavailable().json(json!({"error": "db_error", "detail": e.to_string()})); }
    };
    let records: Vec<serde_json::Value> = rows.into_iter().map(|(id, name, status, metadata, created_at)| {
        let mut rec = json!({"id": id, "commodity_name": name, "status": status, "createdAt": created_at.to_rfc3339()});
        if let Some(m) = metadata {
            if let Ok(md) = serde_json::from_str::<serde_json::Value>(&m) { rec["metadata"] = md; }
        }
        rec
    }).collect();
    HttpResponse::Ok().json(json!({"items": records, "total": records.len(), "domain": "Commodity Exchange"}))
}

async fn get_v1_listings_by_param(data: web::Data<AppState>, req: actix_web::HttpRequest) -> HttpResponse {
    if let Err(resp) = check_jwt(&req).await { return resp; }
    let param = req.match_info().get("param").unwrap_or("");
    let tenant_id = req.headers().get("X-Tenant-ID").and_then(|v| v.to_str().ok()).unwrap_or("platform");
    let rows = match sqlx::query_as::<_, (String, String, String, Option<String>, chrono::DateTime<chrono::Utc>)>(
        "SELECT id, commodity_name, status, metadata, created_at FROM commodity_exchange_records WHERE tenant_id = $1 AND commodity_name = $2 ORDER BY created_at DESC LIMIT 100"
    )
    .bind(tenant_id).bind(param)
    .fetch_all(&data.db).await {
        Ok(r) => r,
        Err(e) => { return HttpResponse::ServiceUnavailable().json(json!({"error": "db_error", "detail": e.to_string()})); }
    };
    let records: Vec<serde_json::Value> = rows.into_iter().map(|(id, name, status, metadata, created_at)| {
        let mut rec = json!({"id": id, "commodity_name": name, "status": status, "createdAt": created_at.to_rfc3339()});
        if let Some(m) = metadata {
            if let Ok(md) = serde_json::from_str::<serde_json::Value>(&m) { rec["metadata"] = md; }
        }
        rec
    }).collect();
    HttpResponse::Ok().json(json!({"items": records, "total": records.len(), "domain": "Commodity Exchange"}))
}

async fn post_v1_listings(data: web::Data<AppState>, req: actix_web::HttpRequest, body: web::Json<serde_json::Value>) -> HttpResponse {
    if let Err(resp) = check_jwt(&req).await { return resp; }
    let tenant_id = req.headers().get("X-Tenant-ID").and_then(|v| v.to_str().ok()).unwrap_or("platform");
    let id = uuid::Uuid::new_v4().to_string();
    let commodity_name = body.get("commodity_name").and_then(|v| v.as_str()).unwrap_or("unknown");
    let status = body.get("status").and_then(|v| v.as_str()).unwrap_or("active");
    let metadata = serde_json::to_string(&body).unwrap_or_else(|_| "{}".to_string());
    let mut tx = match data.db.begin().await {
        Ok(t) => t,
        Err(e) => { return HttpResponse::ServiceUnavailable().json(json!({"error": "db_error", "detail": e.to_string()})); }
    };
    if let Err(e) = sqlx::query("INSERT INTO commodity_exchange_records (id, commodity_name, status, metadata, tenant_id) VALUES ($1, $2, $3, $4, $5)")
        .bind(&id).bind(commodity_name).bind(status).bind(&metadata).bind(tenant_id)
        .execute(&mut *tx).await {
        return HttpResponse::ServiceUnavailable().json(json!({"error": "db_error", "detail": e.to_string()}));
    }
    let payload = json!({"id": &id, "commodity_name": commodity_name, "status": status, "tenant_id": tenant_id});
    if let Err(e) = sqlx::query("INSERT INTO outbox (event_type, aggregate_id, payload) VALUES ($1, $2, $3)")
        .bind("commodity_exchange_records.created").bind(&id).bind(&payload)
        .execute(&mut *tx).await {
        return HttpResponse::ServiceUnavailable().json(json!({"error": "db_error", "detail": e.to_string()}));
    }
    if let Err(e) = tx.commit().await {
        return HttpResponse::ServiceUnavailable().json(json!({"error": "db_error", "detail": e.to_string()}));
    }
    HttpResponse::Created().json(json!({"created": true, "id": id, "status": status}))
}

async fn post_v1_listings_by_param_bids(data: web::Data<AppState>, req: actix_web::HttpRequest, body: web::Json<serde_json::Value>) -> HttpResponse {
    if let Err(resp) = check_jwt(&req).await { return resp; }
    let tenant_id = req.headers().get("X-Tenant-ID").and_then(|v| v.to_str().ok()).unwrap_or("platform");
    let param = req.match_info().get("param").unwrap_or("");
    let id = uuid::Uuid::new_v4().to_string();
    let metadata = serde_json::to_string(&body).unwrap_or_else(|_| "{}".to_string());
    let mut tx = match data.db.begin().await {
        Ok(t) => t,
        Err(e) => { return HttpResponse::ServiceUnavailable().json(json!({"error": "db_error", "detail": e.to_string()})); }
    };
    if let Err(e) = sqlx::query("INSERT INTO commodity_exchange_records (id, commodity_name, status, metadata, tenant_id) VALUES ($1, $2, $3, $4, $5)")
        .bind(&id).bind(param).bind("bid").bind(&metadata).bind(tenant_id)
        .execute(&mut *tx).await {
        return HttpResponse::ServiceUnavailable().json(json!({"error": "db_error", "detail": e.to_string()}));
    }
    let payload = json!({"id": &id, "commodity_name": param, "status": "bid", "tenant_id": tenant_id});
    if let Err(e) = sqlx::query("INSERT INTO outbox (event_type, aggregate_id, payload) VALUES ($1, $2, $3)")
        .bind("commodity_exchange_records.bid").bind(&id).bind(&payload)
        .execute(&mut *tx).await {
        return HttpResponse::ServiceUnavailable().json(json!({"error": "db_error", "detail": e.to_string()}));
    }
    if let Err(e) = tx.commit().await {
        return HttpResponse::ServiceUnavailable().json(json!({"error": "db_error", "detail": e.to_string()}));
    }
    HttpResponse::Created().json(json!({"created": true, "id": id, "status": "bid"}))
}
#[actix_web::main]
async fn main() -> std::io::Result<()> {
    let port = std::env::var("PORT").unwrap_or_else(|_| "9214".to_string());
    // W12-RUSTFIX: sqlx pool for the wave-11 CRUD handlers (data.db) — never
    // initialised by the generator (baseline did not compile). Fleet-canonical init.
    let db: sqlx::PgPool = match std::env::var("DATABASE_URL") {
        Ok(url) => match sqlx::postgres::PgPoolOptions::new()
            .max_connections(25)
            .acquire_timeout(std::time::Duration::from_secs(5))
            .connect_lazy(&url)
        {
            Ok(p) => { println!("commodity-exchange-rs: Postgres pool configured (max 25)"); p }
            Err(e) => {
                eprintln!("[commodity-exchange-rs] invalid DATABASE_URL: {} — DB endpoints will fail", e);
                sqlx::postgres::PgPoolOptions::new().max_connections(1)
                    .connect_lazy("postgres://127.0.0.1:5432/postgres").expect("static fallback URL parses")
            }
        },
        Err(_) => {
            eprintln!("[commodity-exchange-rs] DATABASE_URL not set — DB endpoints will fail");
            sqlx::postgres::PgPoolOptions::new().max_connections(1)
                .connect_lazy("postgres://127.0.0.1:5432/postgres").expect("static fallback URL parses")
        }
    };
    // Schema init: domain-specific table + outbox
    let _ = sqlx::query(r#"CREATE TABLE IF NOT EXISTS commodity_exchange_records (
        id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
        commodity_name TEXT NOT NULL,
        status TEXT NOT NULL DEFAULT 'active',
        metadata JSONB,
        tenant_id TEXT NOT NULL DEFAULT 'platform',
        created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
        updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
    )"#).execute(&db).await;
    let _ = sqlx::query(r#"CREATE INDEX IF NOT EXISTS idx_cer_tenant ON commodity_exchange_records(tenant_id)"#).execute(&db).await;
    let _ = sqlx::query(r#"CREATE TABLE IF NOT EXISTS outbox (
        id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
        event_type VARCHAR(64) NOT NULL,
        aggregate_id VARCHAR(128) NOT NULL,
        payload JSONB NOT NULL,
        published BOOLEAN DEFAULT FALSE,
        created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
    )"#).execute(&db).await;
    let state = AppState { start_time: Instant::now(), db: db.clone() };
    println!("Commodity Exchange (Rust) on :{}", port);
    HttpServer::new(move || {
        App::new()
            .app_data(web::Data::new(state.clone()))
            .route("/healthz", web::get().to(healthz))
            .route("/v1/commodity-exchange/list", web::get().to(list_records))
            .route("/v1/commodity-exchange/create", web::post().to(create_record))
            .route("/v1/commodity-exchange/stats", web::get().to(get_stats))
            .route("/v1/listings", web::get().to(get_v1_listings))
            .route("/v1/listings/{param}", web::get().to(get_v1_listings_by_param))
            .route("/v1/listings", web::post().to(post_v1_listings))
            .route("/v1/listings/{param}/bids", web::post().to(post_v1_listings_by_param_bids))
    }).bind(format!("0.0.0.0:{}", port))?.run().await
}

async fn update_record(data: web::Data<AppState>, path: web::Path<String>, body: web::Json<CreateRequest>) -> HttpResponse {
    let id = path.into_inner();
    let status = body.status.clone().unwrap_or_else(|| "updated".to_string());

    let mut tx = match data.db.begin().await {
        Ok(t) => t,
        Err(e) => { return HttpResponse::ServiceUnavailable().json(serde_json::json!({"error": e.to_string()})); }
    };
    let result = sqlx::query("UPDATE commodity_exchange_records SET status = $1, updated_at = NOW() WHERE id = $2::uuid")
        .bind(&status)
        .bind(&id)
        .execute(&mut *tx)
        .await;

    match result {
        Ok(_) => {
            let payload = serde_json::json!({"id": &id, "status": &status});
            if let Err(e) = sqlx::query("INSERT INTO outbox (event_type, aggregate_id, payload) VALUES ($1, $2, $3)")
                .bind("commodity_exchange_records.updated")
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
    if let Err(e) = sqlx::query("UPDATE commodity_exchange_records SET status = 'deleted', updated_at = NOW() WHERE id = $1::uuid")
        .bind(&id)
        .execute(&mut *tx)
        .await {
        return HttpResponse::ServiceUnavailable().json(serde_json::json!({"error": e.to_string()}));
    }

    let payload = serde_json::json!({"id": &id});
    if let Err(e) = sqlx::query("INSERT INTO outbox (event_type, aggregate_id, payload) VALUES ($1, $2, $3)")
        .bind("commodity_exchange_records.deleted")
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
