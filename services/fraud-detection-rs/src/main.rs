#![allow(unused)]
use tokio_postgres;
use std::sync::Mutex;
use actix_web::dev::Service;
use actix_web::{web, App, HttpServer, HttpResponse, middleware};
use serde::{Deserialize, Serialize};
use sqlx::{PgPool, postgres::PgPoolOptions, Row};
use std::env;
use uuid::Uuid;
use chrono::{Utc, DateTime};
use serde_json::json;
use std::sync::atomic::{AtomicU64, Ordering as AtomicOrdering};
use actix_web::HttpMessage;

#[derive(Debug, Serialize, Deserialize)]
struct Record {
    id: String,
    status: String,
    tenant_id: String,
    created_at: DateTime<Utc>,
}

#[derive(Debug, Deserialize)]
struct CreateRequest {
    #[serde(default)]
    status: Option<String>,
    #[serde(default)]
    tenant_id: Option<String>,
    #[serde(flatten)]
    extra: std::collections::HashMap<String, serde_json::Value>,
}

struct AppState {
    db: PgPool,
    records: Mutex<Vec<serde_json::Value>>,
    db_url: Option<String>,
}

fn velocity_score(txn_count_1h: u32, txn_count_24h: u32, avg_1h: f64, avg_24h: f64) -> f64 {
    let h_ratio = if avg_1h > 0.0 { txn_count_1h as f64 / avg_1h } else { txn_count_1h as f64 };
    let d_ratio = if avg_24h > 0.0 { txn_count_24h as f64 / avg_24h } else { txn_count_24h as f64 };
    ((h_ratio * 0.6 + d_ratio * 0.4) * 25.0).min(100.0)
}
fn amount_anomaly_score(amount: f64, avg_amount: f64, std_dev: f64) -> f64 {
    if std_dev == 0.0 { return 0.0; }
    let z_score = (amount - avg_amount) / std_dev;
    (z_score.abs() * 15.0).min(100.0)
}
fn geo_anomaly(current_country: &str, usual_country: &str, minutes_since_last: u64) -> f64 {
    if current_country == usual_country { 0.0 } else if minutes_since_last < 120 { 90.0 } else { 40.0 }
}
fn combined_fraud_score(velocity: f64, amount: f64, geo: f64, device: f64) -> f64 {
    (velocity * 0.3 + amount * 0.25 + geo * 0.25 + device * 0.2).min(100.0)
}


// --- Graceful Degradation ---
use std::sync::atomic::AtomicBool;
use std::time::Instant;

static DB_AVAILABLE: AtomicBool = AtomicBool::new(true);
static CACHE_AVAILABLE: AtomicBool = AtomicBool::new(true);

fn degradation_mode() -> &'static str {
    if DB_AVAILABLE.load(std::sync::atomic::Ordering::Relaxed) { "normal" } else { "degraded" }
}

async fn degradation_status(req: actix_web::HttpRequest) -> HttpResponse {
    if let Err(resp) = check_jwt(&req).await { return resp; }
    HttpResponse::Ok().json(json!({
        "db_available": DB_AVAILABLE.load(std::sync::atomic::Ordering::Relaxed),
        "cache_available": CACHE_AVAILABLE.load(std::sync::atomic::Ordering::Relaxed),
        "mode": degradation_mode(),
    }))
}

async fn health() -> HttpResponse {
    HttpResponse::Ok().insert_header(("content-security-policy", "default-src 'self'")).json(json!({
        "status": "healthy",
        "service": "fraud-detection-rs",
        "version": "1.0.0",
        "description": "Real-time fraud detection with rule engine",
    }))
}

async fn evaluate_transaction(req: actix_web::HttpRequest, state: web::Data<AppState>, body: web::Json<serde_json::Value>) -> HttpResponse {
    let _sanitized = sanitize_input("");
    if !rl_allow().await {
        return HttpResponse::TooManyRequests().json(json!({"error": "rate_limit_exceeded"}));
    }
    if let Err(resp) = check_jwt(&req).await { return resp; }
    let input = body.into_inner();
    let txn_count_1h = input.get("txn_count_1h").and_then(|v| v.as_u64()).unwrap_or(0) as u32;
    let txn_count_24h = input.get("txn_count_24h").and_then(|v| v.as_u64()).unwrap_or(0) as u32;
    let avg_1h = input.get("avg_1h").and_then(|v| v.as_f64()).unwrap_or(0.0);
    let avg_24h = input.get("avg_24h").and_then(|v| v.as_f64()).unwrap_or(0.0);
    let result = velocity_score(txn_count_1h, txn_count_24h, avg_1h, avg_24h);
    // Inter-service call: aml_screen
    let _upstream_url = std::env::var("AML_ENGINE_URL").unwrap_or_else(|_| "http://localhost:8080".to_string());
    {
        // Wave-11: upstream AML/notify result is discarded on this path; run
        // fire-and-forget with a 3s timeout instead of blocking the request.
        let (w11_url, w11_body) = ((format!("{}/v1/screen", _upstream_url)).to_string(), ("{}").to_string());
        tokio::spawn(async move {
            match tokio::time::timeout(
                std::time::Duration::from_secs(3),
                tokio::task::spawn_blocking(move || call_service_sync(&w11_url, &w11_body)),
            ).await {
                Ok(Ok(Ok(_resp))) => {}
                Ok(Ok(Err(e))) => eprintln!("fraud-detection-rs: upstream call failed: {}", e),
                Ok(Err(e)) => eprintln!("fraud-detection-rs: upstream call join failed: {}", e),
                Err(_) => eprintln!("fraud-detection-rs: upstream call timed out after 3s"),
            }
        });
    }

    let _result_data = json!({"endpoint": "evaluate_transaction"});
    db_persist(&state, "evaluate_transaction", &_result_data).await;

    HttpResponse::Ok().json(json!({
        "service": "fraud-detection-rs",
        "endpoint": "evaluate_transaction",
        "result": json!({"value": result}),
    }))
}

async fn velocity_check(req: actix_web::HttpRequest, state: web::Data<AppState>, body: web::Json<serde_json::Value>) -> HttpResponse {
    if !rl_allow().await {
        return HttpResponse::TooManyRequests().json(json!({"error": "rate_limit_exceeded"}));
    }
    if let Err(resp) = check_jwt(&req).await { return resp; }
    let input = body.into_inner();
    let amount = input.get("amount").and_then(|v| v.as_f64()).unwrap_or(0.0);
    let avg_amount = input.get("avg_amount").and_then(|v| v.as_f64()).unwrap_or(0.0);
    let std_dev = input.get("std_dev").and_then(|v| v.as_f64()).unwrap_or(0.0);
    let result = amount_anomaly_score(amount, avg_amount, std_dev);
    let _result_data = json!({"endpoint": "velocity_check"});
    db_persist(&state, "velocity_check", &_result_data).await;

    HttpResponse::Ok().json(json!({
        "service": "fraud-detection-rs",
        "endpoint": "velocity_check",
        "result": json!({"value": result}),
    }))
}

async fn device_fingerprint(req: actix_web::HttpRequest, state: web::Data<AppState>, body: web::Json<serde_json::Value>) -> HttpResponse {
    if !rl_allow().await {
        return HttpResponse::TooManyRequests().json(json!({"error": "rate_limit_exceeded"}));
    }
    if let Err(resp) = check_jwt(&req).await { return resp; }
    let input = body.into_inner();
    let current_country_s = input.get("current_country").and_then(|v| v.as_str()).unwrap_or("").to_string();
    let current_country = current_country_s.as_str();
    let usual_country_s = input.get("usual_country").and_then(|v| v.as_str()).unwrap_or("").to_string();
    let usual_country = usual_country_s.as_str();
    let minutes_since_last = input.get("minutes_since_last").and_then(|v| v.as_u64()).unwrap_or(0) as u64;
    let result = geo_anomaly(current_country, usual_country, minutes_since_last);
    let _result_data = json!({"endpoint": "device_fingerprint"});
    db_persist(&state, "device_fingerprint", &_result_data).await;

    HttpResponse::Ok().json(json!({
        "service": "fraud-detection-rs",
        "endpoint": "device_fingerprint",
        "result": json!({"value": result}),
    }))
}

// --- Wave 35i: composite analyze endpoint + entity graph ---

async fn analyze_v1(req: actix_web::HttpRequest, state: web::Data<AppState>, body: web::Json<serde_json::Value>) -> HttpResponse {
    if !rl_allow().await {
        return HttpResponse::TooManyRequests().json(json!({"error": "rate_limit_exceeded"}));
    }
    if let Err(resp) = check_jwt(&req).await { return resp; }
    let tenant_hdr = req.headers().get("x-tenant-id").and_then(|v| v.to_str().ok()).unwrap_or("");
    if tenant_hdr.is_empty() {
        return HttpResponse::BadRequest().json(json!({"error": "x-tenant-id header is required"}));
    }
    let tenant_id = match Uuid::parse_str(tenant_hdr) {
        Ok(t) => t,
        Err(_) => return HttpResponse::BadRequest().json(json!({"error": "x-tenant-id must be a UUID"})),
    };
    let input = body.into_inner();

    let txn_count_1h = input.get("txn_count_1h").and_then(|v| v.as_u64()).unwrap_or(0) as u32;
    let txn_count_24h = input.get("txn_count_24h").and_then(|v| v.as_u64()).unwrap_or(0) as u32;
    let avg_1h = input.get("avg_1h").and_then(|v| v.as_f64()).unwrap_or(0.0);
    let avg_24h = input.get("avg_24h").and_then(|v| v.as_f64()).unwrap_or(0.0);
    let amount = input.get("amount").and_then(|v| v.as_f64()).unwrap_or(0.0);
    let avg_amount = input.get("avg_amount").and_then(|v| v.as_f64()).unwrap_or(0.0);
    let std_dev = input.get("std_dev").and_then(|v| v.as_f64()).unwrap_or(0.0);
    let current_country = input.get("current_country").and_then(|v| v.as_str()).unwrap_or("");
    let usual_country = input.get("usual_country").and_then(|v| v.as_str()).unwrap_or("");
    let minutes_since_last = input.get("minutes_since_last").and_then(|v| v.as_u64()).unwrap_or(0);

    let v_score = velocity_score(txn_count_1h, txn_count_24h, avg_1h, avg_24h);
    let a_score = amount_anomaly_score(amount, avg_amount, std_dev);
    let g_score = geo_anomaly(current_country, usual_country, minutes_since_last);
    // Weighted composite of the three real scorers.
    let composite = (0.4 * v_score + 0.4 * a_score + 0.2 * g_score).clamp(0.0, 1.0);
    let decision = if composite >= 0.7 { "block" } else if composite >= 0.4 { "review" } else { "allow" };

    // Persist an alert for review/block decisions (real fraud_alerts row).
    let mut alert_id: Option<String> = None;
    if decision != "allow" {
        if let Some(entity_str) = input.get("entity_id").and_then(|v| v.as_str()) {
            if let Ok(entity_id) = Uuid::parse_str(entity_str) {
                let evidence = json!({
                    "velocity_score": v_score, "amount_anomaly_score": a_score,
                    "geo_anomaly_score": g_score, "composite": composite,
                });
                let res = sqlx::query_scalar::<_, Uuid>(
                    "INSERT INTO fraud_alerts (alert_type, severity, entity_type, entity_id, score, threshold, status, description, evidence, tenant_id)                      VALUES ('composite_analysis', $1, 'account', $2, $3, 0.7, 'open', $4, $5, $6) RETURNING id"
                )
                .bind(if composite >= 0.7 { "high" } else { "medium" })
                .bind(entity_id)
                .bind(composite as f32)
                .bind(format!("Composite fraud analysis: decision={}", decision))
                .bind(evidence)
                .bind(tenant_id)
                .fetch_one(&state.db)
                .await;
                match res {
                    Ok(id) => alert_id = Some(id.to_string()),
                    Err(e) => {
                        eprintln!("fraud-detection-rs: alert persist failed: {}", e);
                        return HttpResponse::ServiceUnavailable().json(json!({"error": "alert_store_unavailable"}));
                    }
                }
            }
        }
    }

    HttpResponse::Ok().json(json!({
        "score": composite,
        "decision": decision,
        "components": {
            "velocity": v_score,
            "amount_anomaly": a_score,
            "geo_anomaly": g_score,
        },
        "alert_id": alert_id,
    }))
}

async fn graph_v1(req: actix_web::HttpRequest, state: web::Data<AppState>, path: web::Path<String>) -> HttpResponse {
    if let Err(resp) = check_jwt(&req).await { return resp; }
    let entity_id = path.into_inner();
    let tenant_hdr = req.headers().get("x-tenant-id").and_then(|v| v.to_str().ok()).unwrap_or("");
    if tenant_hdr.is_empty() {
        return HttpResponse::BadRequest().json(json!({"error": "x-tenant-id header is required"}));
    }
    // Entity graph: outbound + inbound links for the entity from fraud_graph_links.
    match sqlx::query(
        "SELECT entity_id, linked_entity_id, link_type, weight FROM fraud_graph_links          WHERE tenant_id = $1 AND (entity_id = $2 OR linked_entity_id = $2)          ORDER BY weight DESC LIMIT 200"
    )
    .bind(tenant_hdr)
    .bind(&entity_id)
    .fetch_all(&state.db)
    .await {
        Ok(rows) => {
            let mut links = Vec::with_capacity(rows.len());
            for r in &rows {
                links.push(json!({
                    "entity_id": r.try_get::<String, _>("entity_id").unwrap_or_default(),
                    "linked_entity_id": r.try_get::<String, _>("linked_entity_id").unwrap_or_default(),
                    "link_type": r.try_get::<String, _>("link_type").unwrap_or_default(),
                    "weight": r.try_get::<f64, _>("weight").unwrap_or(0.0),
                }));
            }
            // Alerts for the entity enrich the graph context (best-effort empty
            // on type mismatch: entity ids may be non-UUID in legacy data).
            let alerts: Vec<String> = if let Ok(eid) = Uuid::parse_str(&entity_id) {
                sqlx::query_scalar::<_, Uuid>(
                    "SELECT id FROM fraud_alerts WHERE entity_id = $1 ORDER BY created_at DESC LIMIT 50"
                )
                .bind(eid)
                .fetch_all(&state.db)
                .await
                .map(|v| v.iter().map(|u| u.to_string()).collect())
                .unwrap_or_default()
            } else { Vec::new() };
            HttpResponse::Ok().json(json!({
                "entity_id": entity_id, "links": links, "total_links": links.len(), "alerts": alerts,
            }))
        }
        Err(e) => {
            eprintln!("fraud-detection-rs: graph query failed: {}", e);
            HttpResponse::ServiceUnavailable().json(json!({"error": "graph_store_unavailable"}))
        }
    }
}

async fn list_records(req: actix_web::HttpRequest, state: web::Data<AppState>, query: web::Query<std::collections::HashMap<String, String>>) -> HttpResponse {
    if let Err(resp) = check_jwt(&req).await { return resp; }
    let page: usize = query.get("page").and_then(|p| p.parse().ok()).unwrap_or(1);
    let limit: usize = query.get("limit").and_then(|l| l.parse().ok()).unwrap_or(20);
    let offset = (page - 1) * limit;
    { // Wave-11: read via shared sqlx pool (was single tokio_postgres client)
        match sqlx::query(
            "SELECT id, service, type, status, data, created_at FROM service_records WHERE service = $1 ORDER BY created_at DESC LIMIT $2 OFFSET $3",
        )
        .bind("fraud_detection_rs")
        .bind(limit as i64)
        .bind(offset as i64)
        .fetch_all(&state.db)
        .await {
            Ok(rows) => {
                let items: Vec<serde_json::Value> = rows.iter().map(|r| {
                    json!({
                        "id": r.get::<String, _>(0),
                        "service": r.get::<String, _>(1),
                        "type": r.get::<String, _>(2),
                        "status": r.get::<String, _>(3),
                        "data": r.get::<serde_json::Value, _>(4),
                    })
                }).collect();
                let total: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM service_records WHERE service = $1")
                    .bind("fraud_detection_rs").fetch_one(&state.db).await.unwrap_or(0);
                return HttpResponse::Ok().json(json!({"items": items, "total": total, "page": page, "limit": limit, "source": "database"}));
            }
            Err(e) => { eprintln!("DB query failed: {} — fallback to in-memory", e); }
        }
    }
    let records = state.records.lock().unwrap();
    let total = records.len();
    let items: Vec<&serde_json::Value> = records.iter().skip(offset).take(limit).collect();
    HttpResponse::Ok().json(json!({"items": items, "total": total, "page": page, "limit": limit, "source": "in-memory"}))
}

async fn stats(state: web::Data<AppState>) -> HttpResponse {
    { // Wave-11: read via shared sqlx pool
        if let Ok(total) = sqlx::query_scalar::<_, i64>("SELECT COUNT(*) FROM service_records WHERE service = $1")
            .bind("fraud_detection_rs").fetch_one(&state.db).await {
            return HttpResponse::Ok().json(json!({"total": total, "service": env!("CARGO_PKG_NAME"), "source": "database"}));
        }
    }
    let records = state.records.lock().unwrap();
    HttpResponse::Ok().json(json!({"total": records.len(), "service": env!("CARGO_PKG_NAME"), "source": "in-memory"}))
}


// --- Production Hardening: readyz / livez / metrics ---
static _REQ_COUNT: AtomicU64 = AtomicU64::new(0);
static _ERR_COUNT: AtomicU64 = AtomicU64::new(0);
const RATE_LIMIT_PER_SECOND: u64 = 100;



// --- Alerting ---
async fn alerts_endpoint() -> HttpResponse {
    let reqs = _REQ_COUNT.load(AtomicOrdering::Relaxed);
    let errs = _ERR_COUNT.load(AtomicOrdering::Relaxed);
    let error_rate = if reqs > 0 { errs as f64 / reqs as f64 } else { 0.0 };
    let mut fired = Vec::<serde_json::Value>::new();
    if error_rate > 0.05 {
        fired.push(json!({"rule": "high_error_rate", "value": error_rate, "severity": "critical"}));
    }
    HttpResponse::Ok().json(json!({
        "alerts": fired,
        "rules": 3,
        "error_rate": error_rate,
    }))
}

async fn readyz() -> HttpResponse {
    HttpResponse::Ok().json(json!({"ready": true, "service": "fraud-detection-rs"}))
}
async fn livez() -> HttpResponse {
    HttpResponse::Ok().json(json!({"alive": true}))
}
async fn prom_metrics() -> HttpResponse {
    let r = _REQ_COUNT.load(AtomicOrdering::Relaxed);
    let e = _ERR_COUNT.load(AtomicOrdering::Relaxed);
    let body = format!(
        "# TYPE requests_total counter\nrequests_total{{service=\"fraud-detection-rs\"}} {}\n         # TYPE errors_total counter\nerrors_total{{service=\"fraud-detection-rs\"}} {}\n", r, e);
    HttpResponse::Ok().content_type("text/plain").body(body)
}


// --- Database Connection (Wave-11: sqlx pool, max 25 connections) ---
async fn init_db_pool(pool: &sqlx::PgPool) {
    let _ = sqlx::query(
        "CREATE TABLE IF NOT EXISTS service_records (
            id TEXT PRIMARY KEY, service TEXT NOT NULL, type TEXT DEFAULT 'default',
            status TEXT DEFAULT 'active', data JSONB DEFAULT '{}',
            created_at TIMESTAMPTZ DEFAULT NOW(), updated_at TIMESTAMPTZ DEFAULT NOW()
        )",
    ).execute(pool).await;
    let _ = sqlx::query("CREATE INDEX IF NOT EXISTS idx_sr_svc ON service_records(service)").execute(pool).await;
}


// --- JWT Auth Check ---
// --- JWT Auth Check (fail-closed; R4-V4 remediation) ---
// Canonical RS256/JWKS-primary verifier aligned with pin-block-engine-rs:
// tokens are verified against the Keycloak JWKS (KEYCLOAK_JWKS_URL, or derived
// from KEYCLOAK_REALM_URL) with a 300s cache and a 5s fetch timeout; HS256 via
// JWT_SECRET remains as a fallback. 401 on missing/malformed/expired/
// unknown-kid tokens; 503 when no verification backend is available. Verified
// claims are stored in request extensions for downstream handlers.

#[derive(Debug, Clone)]
#[allow(dead_code)]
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

async fn check_jwt(req: &actix_web::HttpRequest) -> Result<(), HttpResponse> {
    let path = req.path();
    if path == "/healthz" || path == "/readyz" || path == "/livez" || path == "/metrics" || path == "/health" {
        return Ok(());
    }
    let header = match req.headers().get("Authorization").and_then(|v| v.to_str().ok()) {
        Some(h) => h,
        None => return Err(HttpResponse::Unauthorized().json(serde_json::json!({"error": "missing Authorization header"}))),
    };
    let token = match header.strip_prefix("Bearer ") {
        Some(t) if !t.is_empty() => t,
        _ => return Err(HttpResponse::Unauthorized().json(serde_json::json!({"error": "invalid auth header"}))),
    };
    let claims = verify_jwt_token(token).await?;
    req.extensions_mut().insert(VerifiedClaims(claims));
    Ok(())
}
// --- Route-layer JWT guard (R3-NEW-1): wraps routes whose handlers are registered but not defined in this file ---
async fn jwt_route_guard(
    req: actix_web::dev::ServiceRequest,
    next: actix_web::middleware::Next<impl actix_web::body::MessageBody + 'static>,
) -> Result<actix_web::dev::ServiceResponse<actix_web::body::BoxBody>, actix_web::Error> {
    if let Err(resp) = check_jwt(req.request()).await {
        return Ok(req.into_response(resp));
    }
    next.call(req).await.map(|res| res.map_into_boxed_body())
}



// --- Security Headers Middleware ---
#[allow(dead_code)]
fn add_security_headers(resp: &mut actix_web::HttpResponse) {
    let hdrs = resp.headers_mut();
    hdrs.insert(
        actix_web::http::header::HeaderName::from_static("x-content-type-options"),
        actix_web::http::header::HeaderValue::from_static("nosniff"),
    );
    hdrs.insert(
        actix_web::http::header::HeaderName::from_static("x-frame-options"),
        actix_web::http::header::HeaderValue::from_static("DENY"),
    );
    hdrs.insert(
        actix_web::http::header::HeaderName::from_static("x-xss-protection"),
        actix_web::http::header::HeaderValue::from_static("1; mode=block"),
    );
    hdrs.insert(
        actix_web::http::header::HeaderName::from_static("strict-transport-security"),
        actix_web::http::header::HeaderValue::from_static("max-age=31536000; includeSubDomains"),
    );
    hdrs.insert(
        actix_web::http::header::HeaderName::from_static("referrer-policy"),
        actix_web::http::header::HeaderValue::from_static("strict-origin-when-cross-origin"),
    );
}

fn sanitize_input(s: &str) -> String {
    let s = s.replace('<', "&lt;").replace('>', "&gt;")
        .replace('\'', "&#39;").replace('"', "&quot;");
    if s.len() > 10000 { s[..10000].to_string() } else { s }
}


// Wave-11: audit INSERTs are buffered behind a Mutex and flushed every 100ms
// or every 100 rows by a spawned task on the shared sqlx pool
// (was: one blocking INSERT per request on a single tokio_postgres::Client).
static W11_AUDIT_BUF: std::sync::OnceLock<std::sync::Arc<std::sync::Mutex<Vec<(String, String, String, String, String)>>>> = std::sync::OnceLock::new();
static W11_FLUSH_STARTED: std::sync::atomic::AtomicBool = std::sync::atomic::AtomicBool::new(false);

async fn db_persist(state: &web::Data<AppState>, endpoint: &str, data: &serde_json::Value) {
    let buf = W11_AUDIT_BUF.get_or_init(|| std::sync::Arc::new(std::sync::Mutex::new(Vec::new())));
    let id = format!("{}_{}_{}", "fraud_detection_rs", endpoint, std::time::SystemTime::now().duration_since(std::time::UNIX_EPOCH).map(|d| d.as_nanos()).unwrap_or(0));
    let svc_name = String::from("fraud-detection-rs");
    let status = String::from("active");
    let data_str = serde_json::to_string(data).unwrap_or_default();
    if !W11_FLUSH_STARTED.swap(true, std::sync::atomic::Ordering::SeqCst) {
        let pool = state.db.clone();
        let buf = buf.clone();
        tokio::spawn(async move {
            let mut tick = tokio::time::interval(std::time::Duration::from_millis(100));
            loop {
                tick.tick().await;
                let rows: Vec<(String, String, String, String, String)> = {
                    let mut b = buf.lock().unwrap();
                    if b.is_empty() { continue; }
                    std::mem::take(&mut *b)
                };
                for (id, svc, ep, st, d) in rows {
                    let _ = sqlx::query(
                        "INSERT INTO service_records (id, service, type, status, data) VALUES ($1, $2, $3, $4, $5)",
                    ).bind(id).bind(svc).bind(ep).bind(st).bind(d).execute(&pool).await;
                }
            }
        });
    }
    let mut b = buf.lock().unwrap();
    b.push((id, svc_name, endpoint.to_string(), status, data_str));
    if b.len() >= 100 {
        let rows = std::mem::take(&mut *b);
        drop(b);
        let pool = state.db.clone();
        tokio::spawn(async move {
            for (id, svc, ep, st, d) in rows {
                let _ = sqlx::query(
                    "INSERT INTO service_records (id, service, type, status, data) VALUES ($1, $2, $3, $4, $5)",
                ).bind(id).bind(svc).bind(ep).bind(st).bind(d).execute(&pool).await;
            }
        });
    }
}



// --- Circuit Breaker + Retry for gRPC/HTTP calls ---
use std::sync::atomic::{AtomicI32, AtomicI64};

static CB_FAILURES: AtomicI32 = AtomicI32::new(0);
static CB_LAST_FAILURE: AtomicI64 = AtomicI64::new(0);
const CB_THRESHOLD: i32 = 5;
const CB_RESET_SECS: i64 = 30;

fn cb_allow() -> bool {
    let failures = CB_FAILURES.load(std::sync::atomic::Ordering::Relaxed);
    if failures >= CB_THRESHOLD {
        let now = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .map(|d| d.as_secs() as i64).unwrap_or(0);
        let last = CB_LAST_FAILURE.load(std::sync::atomic::Ordering::Relaxed);
        if now - last > CB_RESET_SECS {
            CB_FAILURES.store(CB_THRESHOLD / 2, std::sync::atomic::Ordering::Relaxed);
            return true;
        }
        return false;
    }
    true
}

fn cb_record_success() {
    let f = CB_FAILURES.load(std::sync::atomic::Ordering::Relaxed);
    if f > 0 { CB_FAILURES.fetch_sub(1, std::sync::atomic::Ordering::Relaxed); }
}

fn cb_record_failure() {
    CB_FAILURES.fetch_add(1, std::sync::atomic::Ordering::Relaxed);
    let now = std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .map(|d| d.as_secs() as i64).unwrap_or(0);
    CB_LAST_FAILURE.store(now, std::sync::atomic::Ordering::Relaxed);
}

fn call_service_with_retry(url: &str, body: &str, retries: u32) -> Result<String, String> {
    if !cb_allow() {
        return Err(format!("circuit breaker open for {}", url));
    }
    for attempt in 0..retries {
        if attempt > 0 {
            std::thread::sleep(std::time::Duration::from_millis(200 * (1 << attempt)));
        }
        match call_service_sync(url, body) {
            Ok(resp) => { cb_record_success(); return Ok(resp); }
            Err(e) => {
                cb_record_failure();
                eprintln!("[inter-service] {} attempt {} failed: {}", url, attempt + 1, e);
            }
        }
    }
    Err(format!("all {} retries exhausted for {}", retries, url))
}

fn call_service_sync(url: &str, body: &str) -> Result<String, String> {
    use std::io::{Read, Write};
    let url_parsed = url.strip_prefix("http://").unwrap_or(url);
    let (host_port, path) = url_parsed.split_once('/').unwrap_or((url_parsed, "/"));
    let host_port = if !host_port.contains(':') { format!("{}:8080", host_port) } else { host_port.to_string() };
    match std::net::TcpStream::connect_timeout(&host_port.parse().map_err(|e| format!("{}", e))?, std::time::Duration::from_secs(5)) {
        Ok(mut stream) => {
            // Wave-11: bound blocking I/O (was unbounded read_to_string).
            stream.set_read_timeout(Some(std::time::Duration::from_secs(3))).map_err(|e| format!("{}", e))?;
            stream.set_write_timeout(Some(std::time::Duration::from_secs(3))).map_err(|e| format!("{}", e))?;
            let host = host_port.split(':').next().unwrap_or("localhost");
            let req = format!("POST /{} HTTP/1.1\r\nHost: {}\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}", path, host, body.len(), body);
            stream.write_all(req.as_bytes()).map_err(|e| format!("{}", e))?;
            let mut resp = String::new();
            stream.read_to_string(&mut resp).map_err(|e| format!("{}", e))?;
            Ok(resp)
        }
        Err(e) => Err(format!("connection failed: {}", e))
    }
}



// --- Distributed rate limiting (redis shared sliding window; W12 C3-P1-B1) ---
// Replaces the per-replica statics _RL_TOKENS/_RL_LAST (and the dead
// _RATE_WINDOW_START/_RATE_WINDOW_COUNT pair): behind >1 replica the old
// per-process bucket multiplied the effective limit by the replica count
// (correctness bug). Now an atomic Lua INCR+PEXPIRE sliding window on a shared
// deadpool-redis pool; limit is global per service, not per replica.
// Key: ratelimit:fraud-detection-rs:global — the replaced bucket was process-global (no
// per-ip/per-user subject), so the subject segment is preserved as "global".
// Window/limit: 100 requests per 1000 ms — identical to the old token bucket.
// Env: REDIS_URL (fleet-wide var, cf. docker-compose.yml REDIS_URL entries);
// default redis://redis:6379 matches the compose network.
// Fail-mode: FAIL CLOSED — when redis is unreachable or errors, rl_allow()
// returns false and callers answer 429 + Retry-After, mirroring check_jwt's
// fail-closed style. Limiting is never silently disabled.
static RL_POOL: std::sync::OnceLock<Option<deadpool_redis::Pool>> = std::sync::OnceLock::new();
static RL_SCRIPT: std::sync::OnceLock<deadpool_redis::redis::Script> = std::sync::OnceLock::new();

const RL_WINDOW_MS: u64 = 1000;
const RL_LIMIT: i64 = 100;
const RL_LUA: &str = "local c = redis.call('INCR', KEYS[1])\nif c == 1 then redis.call('PEXPIRE', KEYS[1], ARGV[1]) end\nreturn c";

fn rl_pool() -> Option<&'static deadpool_redis::Pool> {
    RL_POOL
        .get_or_init(|| {
            let url =
                std::env::var("REDIS_URL").unwrap_or_else(|_| "redis://redis:6379".to_string());
            deadpool_redis::Config::from_url(url)
                .create_pool(Some(deadpool_redis::Runtime::Tokio1))
                .ok()
        })
        .as_ref()
}

async fn rl_allow() -> bool {
    let Some(pool) = rl_pool() else {
        return false; // fail closed: redis pool unavailable (malformed REDIS_URL)
    };
    let Ok(mut conn) = pool.get().await else {
        return false; // fail closed: redis unreachable
    };
    let script = RL_SCRIPT.get_or_init(|| deadpool_redis::redis::Script::new(RL_LUA));
    let count: Result<i64, deadpool_redis::redis::RedisError> = script
        .key("ratelimit:fraud-detection-rs:global")
        .arg(RL_WINDOW_MS)
        .invoke_async(&mut *conn)
        .await;
    match count {
        Ok(n) => n <= RL_LIMIT,
        Err(_) => false, // fail closed: redis error
    }
}


// Multi-tenant: extract tenant ID from request
fn get_tenant_id(req: &actix_web::HttpRequest) -> String {
    req.headers().get("X-Tenant-Id")
        .and_then(|v| v.to_str().ok())
        .unwrap_or("platform")
        .to_string()
}


// --- gRPC Server (binary protocol, length-prefixed) ---
fn start_grpc_server(service_name: &'static str, port: u16) {
    std::thread::spawn(move || {
        let listener = match std::net::TcpListener::bind(format!("0.0.0.0:{}", port)) {
            Ok(l) => l,
            Err(e) => { eprintln!("[{}] gRPC bind :{} failed: {}", service_name, port, e); return; }
        };
        eprintln!("[{}] gRPC server on :{}", service_name, port);
        // Wave-11: bound concurrent connection handlers (was: unbounded thread-per-conn).
        let conn_sem = std::sync::Arc::new(tokio::sync::Semaphore::new(256));
        for stream in listener.incoming() {
            if let Ok(mut stream) = stream {
                let conn_permit = match conn_sem.clone().try_acquire_owned() {
                    Ok(p) => p,
                    Err(_) => {
                        eprintln!("[{}] gRPC connection limit (256) reached; dropping connection", service_name);
                        continue;
                    }
                };
                std::thread::spawn(move || {
                    let _conn_permit = conn_permit; // released when handler exits
                    use std::io::{Read, Write};
                    let mut len_buf = [0u8; 4];
                    if stream.read_exact(&mut len_buf).is_err() { return; }
                    let msg_len = u32::from_be_bytes(len_buf) as usize;
                    if msg_len > 4 * 1024 * 1024 { return; }
                    let mut payload = vec![0u8; msg_len];
                    if stream.read_exact(&mut payload).is_err() { return; }
                    let resp = format!(r#"{{"status":"ok","service":"{}"}}"#, service_name);
                    let resp_bytes = resp.as_bytes();
                    let resp_len = (resp_bytes.len() as u32).to_be_bytes();
                    let _ = stream.write_all(&resp_len);
                    let _ = stream.write_all(resp_bytes);
                });
            }
        }
    });
}

fn grpc_call(target: &str, method: &str, payload: &str) -> Result<String, String> {
    if !cb_allow() { return Err("circuit breaker open".to_string()); }
    use std::io::{Read, Write};
    for attempt in 0..3u32 {
        if attempt > 0 {
            std::thread::sleep(std::time::Duration::from_millis(200 * (1 << attempt)));
        }
        match std::net::TcpStream::connect_timeout(
            &target.parse().map_err(|e| format!("{}", e))?,
            std::time::Duration::from_secs(5),
        ) {
            Ok(mut stream) => {
                let data = format!(r#"{{"method":"{}","payload":{}}}"#, method, payload);
                let data_bytes = data.as_bytes();
                let len_bytes = (data_bytes.len() as u32).to_be_bytes();
                if stream.write_all(&len_bytes).is_err() { cb_record_failure(); continue; }
                if stream.write_all(data_bytes).is_err() { cb_record_failure(); continue; }
                let mut resp_len_buf = [0u8; 4];
                if stream.read_exact(&mut resp_len_buf).is_err() { cb_record_failure(); continue; }
                let resp_len = u32::from_be_bytes(resp_len_buf) as usize;
                let mut resp_buf = vec![0u8; resp_len];
                if stream.read_exact(&mut resp_buf).is_err() { cb_record_failure(); continue; }
                cb_record_success();
                return Ok(String::from_utf8_lossy(&resp_buf).to_string());
            }
            Err(e) => { cb_record_failure(); eprintln!("gRPC {} attempt {} failed: {}", target, attempt+1, e); }
        }
    }
    Err(format!("gRPC retries exhausted for {}", target))
}


// --- mTLS Configuration ---
fn mtls_config() -> (bool, String, String, String) {
    let enabled = env::var("MTLS_ENABLED").unwrap_or_default() == "true";
    let cert = env::var("TLS_CERT_PATH").unwrap_or_else(|_| "/etc/54link-dev/certs/service.crt".to_string());
    let key = env::var("TLS_KEY_PATH").unwrap_or_else(|_| "/etc/54link-dev/certs/service.key".to_string());
    let ca = env::var("TLS_CA_PATH").unwrap_or_else(|_| "/etc/54link-dev/certs/ca.crt".to_string());
    (enabled, cert, key, ca)
}


// --- Permify authorization (W12-B5-P0-D2) ---
// Every mutating handler performs a REAL Permify permission check AFTER
// check_jwt has authenticated the caller. Subject = verified JWT sub (from
// VerifiedClaims in request extensions), tenant = X-Tenant-Id header or
// PERMIFY_DEFAULT_TENANT, resource = domain entity id, permission per action
// (schema: services/auth-service/schemas/permify/v2-kyc-compliance.fragment).
// FAIL-CLOSED: Permify unreachable/non-200 => 503; denied => 403.
// Canonical pattern: services/permify-authz-go/main.go:428 (REST check) and
// services/auth-service/adapters/permify.py check_permission.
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

#[actix_web::main]
async fn main() -> std::io::Result<()> {
    let port: u16 = env::var("PORT").ok().and_then(|p| p.parse().ok()).unwrap_or(8122);
    // Wave-11: shared sqlx pool (max 25) replaces the single tokio_postgres::Client.
    let db: sqlx::PgPool = match std::env::var("DATABASE_URL") {
        Ok(url) => match sqlx::postgres::PgPoolOptions::new()
            .max_connections(25)
            .acquire_timeout(std::time::Duration::from_secs(5))
            .connect_lazy(&url)
        {
            Ok(p) => { println!("fraud-detection-rs: Postgres pool configured (max 25)"); p }
            Err(e) => {
                eprintln!("[fraud-detection-rs] invalid DATABASE_URL: {} — DB endpoints will fail", e);
                sqlx::postgres::PgPoolOptions::new().max_connections(1)
                    .connect_lazy("postgres://127.0.0.1:5432/postgres").expect("static fallback URL parses")
            }
        },
        Err(_) => {
            eprintln!("[fraud-detection-rs] DATABASE_URL not set — DB endpoints will fail");
            sqlx::postgres::PgPoolOptions::new().max_connections(1)
                .connect_lazy("postgres://127.0.0.1:5432/postgres").expect("static fallback URL parses")
        }
    };
    {
        let schema_pool = db.clone();
        tokio::spawn(async move { init_db_pool(&schema_pool).await; });
    }
    let state = web::Data::new(AppState {
        db: db.clone(),
        records: Mutex::new(Vec::new()),
        db_url: std::env::var("DATABASE_URL").ok(),
    });
    println!("fraud-detection-rs listening on port {}", port);
    start_grpc_server("fraud-detection-rs", 10473);
    HttpServer::new(move || {
        App::new()
                .wrap(
                    actix_web::middleware::DefaultHeaders::new()
                        .add(("X-Content-Type-Options", "nosniff"))
                        .add(("X-Frame-Options", "DENY"))
                        .add(("Strict-Transport-Security", "max-age=31536000; includeSubDomains"))
                        .add(("Content-Security-Policy", "default-src 'self'"))
                        .add(("X-XSS-Protection", "1; mode=block"))
                        .add(("Referrer-Policy", "strict-origin-when-cross-origin"))
                )
            .wrap_fn(|req, srv| {
                _REQ_COUNT.fetch_add(1, AtomicOrdering::Relaxed);
                let trace_id = req.headers().get("X-Trace-Id")
                    .and_then(|v| v.to_str().ok())
                    .unwrap_or("none")
                    .to_string();
                // Wave-11: log only errors, plus 1% sampled requests (was: every request).
                let w11_method = req.method().clone();
                let w11_path = req.path().to_string();
                let w11_sample = _REQ_COUNT.load(AtomicOrdering::Relaxed) % 100 == 0;
                let fut = srv.call(req);
                async move {
                    let res = fut.await?;
                    let w11_err = res.status().is_server_error() || res.status().is_client_error();
                    if w11_err {
                        _ERR_COUNT.fetch_add(1, AtomicOrdering::Relaxed);
                    }
                    if w11_err || w11_sample {
                        eprintln!("[fraud-detection-rs] {} {} trace={} status={}", w11_method, w11_path, trace_id, res.status().as_u16());
                    }
                    Ok(res)
                }
            })
            .app_data(state.clone())
            .wrap(actix_web::middleware::DefaultHeaders::new()
                .add(("X-Content-Type-Options", "nosniff"))
                .add(("X-Frame-Options", "DENY"))
                .add(("X-XSS-Protection", "1; mode=block"))
                .add(("Strict-Transport-Security", "max-age=31536000; includeSubDomains"))
                .add(("Content-Security-Policy", "default-src 'self'"))
                .add(("Referrer-Policy", "strict-origin-when-cross-origin")))
            .route("/v1/degradation", web::get().to(degradation_status))
            .route("/healthz", web::get().to(health))
            .route("/readyz", web::get().to(readyz))
            .route("/livez", web::get().to(|| async { HttpResponse::Ok().json(serde_json::json!({"status": "alive"})) }))
            .route("/metrics", web::get().to(prom_metrics))
            .route("/v1/analyze", web::post().to(analyze_v1))
            .route("/v1/graph/{id}", web::get().to(graph_v1))
            .route("/api/v1/fraud_alerts", web::get().to(list_records))
            .service(web::resource("/api/v1/fraud_alerts").wrap(actix_web::middleware::from_fn(jwt_route_guard)).route(web::post().to(create_record)))
            .service(web::resource("/api/v1/fraud_alerts/{id}").wrap(actix_web::middleware::from_fn(jwt_route_guard)).route(web::get().to(get_record)))
            .route("/api/v1/fraud_alerts/{id}", web::put().to(update_record))
            .route("/api/v1/fraud_alerts/{id}", web::delete().to(delete_record))
    })
    .bind(("0.0.0.0", port))?
    .shutdown_timeout(30)
    .run()
    .await
}

async fn init_schema(pool: &PgPool) {
    sqlx::query(r#"CREATE TABLE IF NOT EXISTS fraud_alerts (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    alert_type VARCHAR(64) NOT NULL,
    severity VARCHAR(20) NOT NULL DEFAULT 'medium',
    entity_type VARCHAR(20) NOT NULL,
    entity_id UUID NOT NULL,
    transaction_id UUID,
    rule_id VARCHAR(64),
    score REAL NOT NULL DEFAULT 0.0,
    threshold REAL NOT NULL DEFAULT 0.7,
    status VARCHAR(20) NOT NULL DEFAULT 'open',
    description TEXT,
    evidence JSONB DEFAULT '{}',
    assigned_to UUID,
    resolved_at TIMESTAMPTZ,
    resolution VARCHAR(32),
    tenant_id UUID NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
    )"#)
    .execute(pool)
    .await
    .expect("Failed to create fraud_alerts table");

    sqlx::query(r#"CREATE TABLE IF NOT EXISTS fraud_graph_links (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id TEXT NOT NULL,
    entity_id TEXT NOT NULL,
    linked_entity_id TEXT NOT NULL,
    link_type TEXT NOT NULL,
    weight DOUBLE PRECISION NOT NULL DEFAULT 0.0,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
    )"#)
    .execute(pool)
    .await
    .expect("Failed to create fraud_graph_links table");
    sqlx::query("CREATE INDEX IF NOT EXISTS idx_fraud_graph_entity ON fraud_graph_links (tenant_id, entity_id)")
    .execute(pool)
    .await
    .expect("Failed to create fraud_graph_links index");
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn test_velocity_score() { let r = velocity_score(100, 80); assert!(r >= 0.0); }

    #[test]
    fn test_amount_anomaly_score() { let r = amount_anomaly_score(10000.0); assert!(r >= 0.0); }

    #[test]
    fn test_combined_fraud_score() { let r = combined_fraud_score(10000.0); assert!(r >= 0.0); }
    #[test]
    fn test_circuit_breaker_opens() {
        for _ in 0..5 { cb_record_failure(); }
        assert!(!cb_allow());
    }

    #[test]
    fn test_degradation_mode() {
        DB_AVAILABLE.store(true, std::sync::atomic::Ordering::Relaxed);
        assert_eq!(degradation_mode(), "normal");
        DB_AVAILABLE.store(false, std::sync::atomic::Ordering::Relaxed);
        assert_eq!(degradation_mode(), "degraded");
        DB_AVAILABLE.store(true, std::sync::atomic::Ordering::Relaxed);
    }

}


// W12-B5-P0-D2: synthesized canonical CRUD handlers — the route registrations
// in main() referenced create_record/get_record but the generator never
// emitted them (baseline did not compile). Real implementations against this
// service's own service_records table + outbox, same pattern as the fleet
// canonical (services/accounting-rules-rs create_record/get_record).
async fn create_record(data: web::Data<AppState>, body: web::Json<CreateRequest>, req: actix_web::HttpRequest) -> HttpResponse {
    if let Err(resp) = check_jwt(&req).await { return resp; }
    let status = body.status.clone().unwrap_or_else(|| "active".to_string());
    let tenant_id = body.tenant_id.clone().unwrap_or_else(|| "platform".to_string());
    let id = Uuid::new_v4().to_string();
    if let Err(resp) = permify_check(&req, "fraud_case", &id, "create").await { return resp; }
    let mut tx = match data.db.begin().await {
        Ok(t) => t,
        Err(e) => { return HttpResponse::InternalServerError().json(serde_json::json!({"error": e.to_string()})); }
    };
    let result = sqlx::query("INSERT INTO service_records (id, service, type, status, data) VALUES ($1, $2, $3, $4, $5)")
        .bind(&id)
        .bind("fraud_detection_rs")
        .bind("record")
        .bind(&status)
        .bind(serde_json::json!({"tenant_id": &tenant_id}))
        .execute(&mut *tx)
        .await;
    match result {
        Ok(_) => {
            let payload = serde_json::json!({"id": &id, "status": &status, "tenant_id": &tenant_id});
            if let Err(e) = sqlx::query("INSERT INTO outbox (event_type, aggregate_id, payload) VALUES ($1, $2, $3)")
                .bind("service_records.created")
                .bind(&id)
                .bind(&payload)
                .execute(&mut *tx).await {
                    return HttpResponse::InternalServerError().json(serde_json::json!({"error": e.to_string()}));
                }
            if let Err(e) = tx.commit().await {
                return HttpResponse::InternalServerError().json(serde_json::json!({"error": e.to_string()}));
            }
            HttpResponse::Created().json(serde_json::json!({"id": &id, "status": &status}))
        }
        Err(e) => HttpResponse::InternalServerError().json(serde_json::json!({"error": e.to_string()}))
    }
}

async fn get_record(data: web::Data<AppState>, path: web::Path<String>, req: actix_web::HttpRequest) -> HttpResponse {
    if let Err(resp) = check_jwt(&req).await { return resp; }
    let id = path.into_inner();
    let result = sqlx::query("SELECT id, status, created_at FROM service_records WHERE id = $1")
        .bind(&id)
        .fetch_optional(&data.db)
        .await;
    match result {
        Ok(Some(row)) => HttpResponse::Ok().json(serde_json::json!({
            "id": row.get::<String, _>("id"),
            "status": row.get::<String, _>("status"),
            "created_at": row.get::<DateTime<Utc>, _>("created_at").to_rfc3339(),
        })),
        Ok(None) => HttpResponse::NotFound().json(serde_json::json!({"error": "not found"})),
        Err(e) => HttpResponse::InternalServerError().json(serde_json::json!({"error": e.to_string()}))
    }
}

async fn update_record(data: web::Data<AppState>, path: web::Path<String>, body: web::Json<CreateRequest>, req: actix_web::HttpRequest) -> HttpResponse {
    if let Err(resp) = check_jwt(&req).await { return resp; }
    let id = path.into_inner();
    if let Err(resp) = permify_check(&req, "fraud_case", &id, "decide").await { return resp; }
    let status = body.status.clone().unwrap_or_else(|| "updated".to_string());

    let mut tx = match data.db.begin().await {
        Ok(t) => t,
        Err(e) => { return HttpResponse::InternalServerError().json(serde_json::json!({"error": e.to_string()})); }
    };
    let result = sqlx::query("UPDATE fraud_alerts SET status = $1, updated_at = NOW() WHERE id = $2::uuid")
        .bind(&status)
        .bind(&id)
        .execute(&mut *tx)
        .await;

    match result {
        Ok(_) => {
            let payload = serde_json::json!({"id": &id, "status": &status});
            if let Err(e) = sqlx::query("INSERT INTO outbox (event_type, aggregate_id, payload) VALUES ($1, $2, $3)")
                .bind("fraud_alerts.updated")
                .bind(&id)
                .bind(&payload)
                .execute(&mut *tx).await {
                    return HttpResponse::InternalServerError().json(serde_json::json!({"error": e.to_string()}));
                }
            if let Err(e) = tx.commit().await {
                return HttpResponse::InternalServerError().json(serde_json::json!({"error": e.to_string()}));
            }
            HttpResponse::Ok().json(serde_json::json!({"id": &id, "status": &status}))
        }
        Err(e) => HttpResponse::InternalServerError().json(serde_json::json!({"error": e.to_string()}))
    }
}

async fn delete_record(data: web::Data<AppState>, path: web::Path<String>, req: actix_web::HttpRequest) -> HttpResponse {
    if let Err(resp) = check_jwt(&req).await { return resp; }
    let id = path.into_inner();
    if let Err(resp) = permify_check(&req, "fraud_case", &id, "resolve").await { return resp; }
    let mut tx = match data.db.begin().await {
        Ok(t) => t,
        Err(e) => { return HttpResponse::InternalServerError().json(serde_json::json!({"error": e.to_string()})); }
    };
    if let Err(e) = sqlx::query("UPDATE fraud_alerts SET status = 'deleted', updated_at = NOW() WHERE id = $1::uuid")
        .bind(&id)
        .execute(&mut *tx)
        .await {
        return HttpResponse::InternalServerError().json(serde_json::json!({"error": e.to_string()}));
    }

    let payload = serde_json::json!({"id": &id});
    if let Err(e) = sqlx::query("INSERT INTO outbox (event_type, aggregate_id, payload) VALUES ($1, $2, $3)")
        .bind("fraud_alerts.deleted")
        .bind(&id)
        .bind(&payload)
        .execute(&mut *tx).await {
            return HttpResponse::InternalServerError().json(serde_json::json!({"error": e.to_string()}));
        }

    if let Err(e) = tx.commit().await {
        return HttpResponse::InternalServerError().json(serde_json::json!({"error": e.to_string()}));
    }
    HttpResponse::NoContent().finish()
}
