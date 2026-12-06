// mojaloop-tb-bridge-rs — TigerBeetle Transfer Bridge
// W15-G1: Real HTTP bridge to existing tb-* Go services.
// Routes Mojaloop-style transfer requests to the appropriate TigerBeetle
// backend (tb-multicurrency-ledger-go, tb-account-flags-go, tb-subledger-go).
// Fail-closed: missing backend config returns 503.

use actix_web::{web, App, HttpServer, HttpResponse, middleware, HttpRequest};
use actix_web::HttpMessage;
use serde::{Deserialize, Serialize};
use sqlx::{PgPool, postgres::PgPoolOptions};
use std::env;
// chrono not needed for bridge logic; kept in Cargo.toml for future use

#[derive(Debug, Serialize, Deserialize)]
struct BridgeRequest {
    operation: String,
    #[serde(default)]
    tenant_id: Option<String>,
    #[serde(flatten)]
    payload: std::collections::HashMap<String, serde_json::Value>,
}

#[derive(Debug, Serialize, Deserialize)]
struct BridgeResponse {
    operation: String,
    backend: String,
    status: String,
    result: Option<serde_json::Value>,
    error: Option<String>,
}

struct AppState {
    db: PgPool,
    http: reqwest::Client,
}

// --- Backend service URLs from env (fail-closed if unset) ---
fn tb_multicurrency_url() -> Option<String> {
    let u = env::var("TB_MULTICURRENCY_URL").unwrap_or_default();
    if u.is_empty() { None } else { Some(u) }
}

fn tb_flags_url() -> Option<String> {
    let u = env::var("TB_FLAGS_URL").unwrap_or_default();
    if u.is_empty() { None } else { Some(u) }
}

fn tb_subledger_url() -> Option<String> {
    let u = env::var("TB_SUBLEDGER_URL").unwrap_or_default();
    if u.is_empty() { None } else { Some(u) }
}

// --- JWT Auth Check (fail-closed; N-2 remediation) ---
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
        if !u.is_empty() { return Some(u); }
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
                "error": "jwt_validation_unavailable", "detail": "no JWKS endpoint configured"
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
            "error": "jwks_unavailable", "detail": "client init failed"
        })))?;
    let resp = client.get(&url).send().await.map_err(|_| {
        actix_web::HttpResponse::ServiceUnavailable().json(serde_json::json!({"error": "jwks_unavailable"}))
    })?;
    if !resp.status().is_success() {
        return Err(actix_web::HttpResponse::ServiceUnavailable().json(serde_json::json!({
            "error": "jwks_unavailable", "detail": "upstream returned error status"
        })));
    }
    let keys = resp.json::<jsonwebtoken::jwk::JwkSet>().await.map_err(|_| {
        actix_web::HttpResponse::ServiceUnavailable().json(serde_json::json!({
            "error": "jwks_unavailable", "detail": "malformed JWKS payload"
        }))
    })?;
    let mut cache = jwks_cache().lock().unwrap();
    *cache = Some(JwksCacheEntry { fetched_at: std::time::Instant::now(), keys: keys.clone() });
    Ok(keys)
}

fn apply_iss_aud(validation: &mut jsonwebtoken::Validation) {
    if let Ok(iss) = std::env::var("JWT_EXPECTED_ISS") {
        if !iss.is_empty() { validation.set_issuer(&[iss]); }
    }
    if let Ok(aud) = std::env::var("JWT_EXPECTED_AUD") {
        if !aud.is_empty() { validation.set_audience(&[aud]); }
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
                    { let mut cache = jwks_cache().lock().unwrap(); *cache = None; }
                    let refreshed = fetch_jwks().await?;
                    match refreshed.find(&kid) {
                        Some(j) => j.clone(),
                        None => return Err(actix_web::HttpResponse::Unauthorized().json(serde_json::json!({"error": "unknown kid"}))),
                    }
                }
            };
            let key = jsonwebtoken::DecodingKey::from_jwk(&jwk)
                .map_err(|_| actix_web::HttpResponse::Unauthorized().json(serde_json::json!({"error": "invalid jwk"})))?;
            let mut validation = jsonwebtoken::Validation::new(jsonwebtoken::Algorithm::RS256);
            validation.validate_exp = true; validation.validate_nbf = true;
            apply_iss_aud(&mut validation);
            match jsonwebtoken::decode::<serde_json::Value>(token, &key, &validation) {
                Ok(data) => Ok(data.claims),
                Err(_) => Err(actix_web::HttpResponse::Unauthorized().json(serde_json::json!({"error": "invalid or expired token"}))),
            }
        }
        jsonwebtoken::Algorithm::HS256 => {
            let secret = match std::env::var("JWT_SECRET") {
                Ok(s) if !s.is_empty() => s,
                _ => return Err(actix_web::HttpResponse::ServiceUnavailable().json(serde_json::json!({
                    "error": "jwt_validation_unavailable", "detail": "JWT_SECRET is not configured"
                }))),
            };
            let mut validation = jsonwebtoken::Validation::new(jsonwebtoken::Algorithm::HS256);
            validation.validate_exp = true; validation.validate_nbf = true;
            apply_iss_aud(&mut validation);
            match jsonwebtoken::decode::<serde_json::Value>(token, &jsonwebtoken::DecodingKey::from_secret(secret.as_bytes()), &validation) {
                Ok(data) => Ok(data.claims),
                Err(_) => Err(actix_web::HttpResponse::Unauthorized().json(serde_json::json!({"error": "invalid or expired token"}))),
            }
        }
        _ => Err(actix_web::HttpResponse::Unauthorized().json(serde_json::json!({"error": "unsupported algorithm"}))),
    }
}

async fn check_jwt(req: &HttpRequest) -> Result<(), HttpResponse> {
    let auth = req.headers().get("authorization").and_then(|v| v.to_str().ok()).unwrap_or("");
    if !auth.starts_with("Bearer ") {
        return Err(HttpResponse::Unauthorized().json(serde_json::json!({"error": "missing bearer token"})));
    }
    let claims = verify_jwt_token(&auth[7..]).await?;
    req.extensions_mut().insert(VerifiedClaims(claims));
    Ok(())
}

// --- Bridge Handlers ---

async fn bridge_transfer(req: HttpRequest, data: web::Data<AppState>, body: web::Json<BridgeRequest>) -> HttpResponse {
    if let Err(resp) = check_jwt(&req).await { return resp; }
    if let Err(resp) = permify::require_permify(&req, "transfer", "create").await { return resp; }

    let backend_url = match tb_multicurrency_url() {
        Some(u) => u,
        None => return HttpResponse::ServiceUnavailable().json(serde_json::json!({
            "error": "backend_unavailable", "detail": "TB_MULTICURRENCY_URL not configured"
        })),
    };

    let url = format!("{}/v1/tb-multicurrency/convert", backend_url);
    let tenant_id = body.tenant_id.clone().unwrap_or_else(|| "default".to_string());

    let resp = data.http.post(&url)
        .header("Content-Type", "application/json")
        .header("x-tenant-id", &tenant_id)
        .header("Authorization", req.headers().get("authorization").and_then(|v| v.to_str().ok()).unwrap_or(""))
        .json(&body.payload)
        .send().await;

    match resp {
        Ok(r) => {
            let status = r.status().as_u16();
            let text = r.text().await.unwrap_or_default();
            let result: serde_json::Value = serde_json::from_str(&text).unwrap_or(serde_json::json!({"raw": text}));
            HttpResponse::build(actix_web::http::StatusCode::from_u16(status).unwrap_or(actix_web::http::StatusCode::OK))
                .json(BridgeResponse {
                    operation: body.operation.clone(),
                    backend: "tb-multicurrency-ledger-go".to_string(),
                    status: if status < 400 { "forwarded".to_string() } else { "backend_error".to_string() },
                    result: Some(result),
                    error: if status >= 400 { Some(format!("backend returned {}", status)) } else { None },
                })
        }
        Err(e) => HttpResponse::ServiceUnavailable().json(BridgeResponse {
            operation: body.operation.clone(),
            backend: "tb-multicurrency-ledger-go".to_string(),
            status: "bridge_error".to_string(),
            result: None,
            error: Some(e.to_string()),
        }),
    }
}

async fn bridge_account_flags(req: HttpRequest, data: web::Data<AppState>, body: web::Json<BridgeRequest>) -> HttpResponse {
    if let Err(resp) = check_jwt(&req).await { return resp; }
    if let Err(resp) = permify::require_permify(&req, "account", "manage").await { return resp; }

    let backend_url = match tb_flags_url() {
        Some(u) => u,
        None => return HttpResponse::ServiceUnavailable().json(serde_json::json!({
            "error": "backend_unavailable", "detail": "TB_FLAGS_URL not configured"
        })),
    };

    let url = format!("{}/v1/tb-flags/set", backend_url);
    let tenant_id = body.tenant_id.clone().unwrap_or_else(|| "default".to_string());

    let resp = data.http.post(&url)
        .header("Content-Type", "application/json")
        .header("x-tenant-id", &tenant_id)
        .header("Authorization", req.headers().get("authorization").and_then(|v| v.to_str().ok()).unwrap_or(""))
        .json(&body.payload)
        .send().await;

    match resp {
        Ok(r) => {
            let status = r.status().as_u16();
            let text = r.text().await.unwrap_or_default();
            let result: serde_json::Value = serde_json::from_str(&text).unwrap_or(serde_json::json!({"raw": text}));
            HttpResponse::build(actix_web::http::StatusCode::from_u16(status).unwrap_or(actix_web::http::StatusCode::OK))
                .json(BridgeResponse {
                    operation: body.operation.clone(),
                    backend: "tb-account-flags-go".to_string(),
                    status: if status < 400 { "forwarded".to_string() } else { "backend_error".to_string() },
                    result: Some(result),
                    error: if status >= 400 { Some(format!("backend returned {}", status)) } else { None },
                })
        }
        Err(e) => HttpResponse::ServiceUnavailable().json(BridgeResponse {
            operation: body.operation.clone(),
            backend: "tb-account-flags-go".to_string(),
            status: "bridge_error".to_string(),
            result: None,
            error: Some(e.to_string()),
        }),
    }
}

async fn bridge_subledger(req: HttpRequest, data: web::Data<AppState>, body: web::Json<BridgeRequest>) -> HttpResponse {
    if let Err(resp) = check_jwt(&req).await { return resp; }
    if let Err(resp) = permify::require_permify(&req, "ledger", "assign").await { return resp; }

    let backend_url = match tb_subledger_url() {
        Some(u) => u,
        None => return HttpResponse::ServiceUnavailable().json(serde_json::json!({
            "error": "backend_unavailable", "detail": "TB_SUBLEDGER_URL not configured"
        })),
    };

    let url = format!("{}/v1/tb-subledger/assign", backend_url);
    let tenant_id = body.tenant_id.clone().unwrap_or_else(|| "default".to_string());

    let resp = data.http.post(&url)
        .header("Content-Type", "application/json")
        .header("x-tenant-id", &tenant_id)
        .header("Authorization", req.headers().get("authorization").and_then(|v| v.to_str().ok()).unwrap_or(""))
        .json(&body.payload)
        .send().await;

    match resp {
        Ok(r) => {
            let status = r.status().as_u16();
            let text = r.text().await.unwrap_or_default();
            let result: serde_json::Value = serde_json::from_str(&text).unwrap_or(serde_json::json!({"raw": text}));
            HttpResponse::build(actix_web::http::StatusCode::from_u16(status).unwrap_or(actix_web::http::StatusCode::OK))
                .json(BridgeResponse {
                    operation: body.operation.clone(),
                    backend: "tb-subledger-go".to_string(),
                    status: if status < 400 { "forwarded".to_string() } else { "backend_error".to_string() },
                    result: Some(result),
                    error: if status >= 400 { Some(format!("backend returned {}", status)) } else { None },
                })
        }
        Err(e) => HttpResponse::ServiceUnavailable().json(BridgeResponse {
            operation: body.operation.clone(),
            backend: "tb-subledger-go".to_string(),
            status: "bridge_error".to_string(),
            result: None,
            error: Some(e.to_string()),
        }),
    }
}

async fn bridge_health(_data: web::Data<AppState>) -> HttpResponse {
    let backends = serde_json::json!({
        "tb_multicurrency": tb_multicurrency_url().is_some(),
        "tb_flags": tb_flags_url().is_some(),
        "tb_subledger": tb_subledger_url().is_some(),
    });
    HttpResponse::Ok().json(serde_json::json!({
        "status": "healthy",
        "service": "mojaloop-tb-bridge-rs",
        "version": "1.0.0",
        "scaffold": false,
        "deprecated": false,
        "backends": backends,
    }))
}

async fn readyz(data: web::Data<AppState>) -> HttpResponse {
    match sqlx::query("SELECT 1").execute(&data.db).await {
        Ok(_) => HttpResponse::Ok().json(serde_json::json!({"status": "ready"})),
        Err(e) => HttpResponse::ServiceUnavailable().json(serde_json::json!({"status": "not ready", "error": e.to_string()})),
    }
}

// --- Main ---

#[actix_web::main]
async fn main() -> std::io::Result<()> {
    env_logger::init();
    let db_url = env::var("DATABASE_URL").unwrap_or_else(|_| "postgres://localhost:5432/ndsep_db".to_string());
    let db = PgPoolOptions::new()
        .max_connections(10)
        .connect(&db_url)
        .await
        .expect("DATABASE_URL connection failed");

    let http = reqwest::Client::builder()
        .timeout(std::time::Duration::from_secs(30))
        .build()
        .expect("reqwest client build failed");

    let state = web::Data::new(AppState { db, http });

    HttpServer::new(move || {
        App::new()
            .app_data(state.clone())
            .wrap(middleware::Logger::default())
            .route("/healthz", web::get().to(bridge_health))
            .route("/readyz", web::get().to(readyz))
            .route("/livez", web::get().to(|| async { HttpResponse::Ok().json(serde_json::json!({"status": "alive"})) }))
            .route("/v1/bridge/transfer", web::post().to(bridge_transfer))
            .route("/v1/bridge/account-flags", web::post().to(bridge_account_flags))
            .route("/v1/bridge/subledger", web::post().to(bridge_subledger))
    })
    .bind(("0.0.0.0", 8080))?
    .run()
    .await
}

// Wave-12 B5-P1-D-D: Permify authorization guard module.
mod permify;
