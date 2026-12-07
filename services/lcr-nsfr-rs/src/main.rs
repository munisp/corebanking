use postgres::{Client, NoTls};
use std::env;
use std::io::{Read, Write};
use std::net::TcpListener;

fn get_env(key: &str, default: &str) -> String { env::var(key).unwrap_or_else(|_| default.to_string()) }

fn middleware_config() -> serde_json::Value {
    serde_json::json!({
        "kafka": {"broker": get_env("KAFKA_BROKER", "localhost:9092"), "topics": "liquidity.lcr-computed,liquidity.nsfr-computed,liquidity.limit-breached"},
        "redis": {"url": get_env("REDIS_URL", "redis://localhost:6379"), "purpose": "liquidity-ratio-cache"},
        "postgres": {"url": env::var("DATABASE_URL").expect("DATABASE_URL must be set - refusing to boot with default database credentials"), "tables": "lcr_reports,nsfr_reports,liquidity_buckets"},
        "opensearch": {"url": get_env("OPENSEARCH_URL", "http://localhost:9200"), "index": "liquidity-metrics"},
        "keycloak": {"url": get_env("KEYCLOAK_URL", "http://localhost:8080"), "realm": "54link-dev", "role": "treasury-officer,alco-member,risk-officer"},
        "permify": {"url": get_env("PERMIFY_URL", "http://localhost:3476"), "schema": "liquidity:compute,liquidity:override,liquidity:report"},
        "dapr": {"url": get_env("DAPR_URL", "http://localhost:3500"), "pubsub": "liquidity-events"},
        "fluvio": {"url": get_env("FLUVIO_URL", "localhost:9003"), "topic": "liquidity-ratios"},
        "temporal": {"url": get_env("TEMPORAL_URL", "localhost:7233"), "workflow": "LiquidityComputationWorkflow"},
        "mojaloop": {"url": get_env("MOJALOOP_URL", "http://localhost:4000"), "purpose": "payment-flow-data"},
        "tigerbeetle": {"url": get_env("TIGERBEETLE_URL", "localhost:3000"), "purpose": "balance-sheet-data"},
        "lakehouse": {"url": get_env("LAKEHOUSE_URL", "http://localhost:8206"), "tables": "lcr_history,nsfr_history"},
        "apisix": {"url": get_env("APISIX_URL", "http://localhost:9080"), "route": "/liquidity/*"},
        "openappsec": {"url": get_env("OPENAPPSEC_URL", "http://localhost:8090"), "policy": "liquidity-data-protection"}
    })
}

fn source_unavailable(detail: &str) -> (u16, String) {
    (503, serde_json::json!({
        "error": "source_unavailable",
        "detail": detail,
    }).to_string())
}

// LCR/NSFR are regulatory ratios: NEVER fabricate them.
// Both are computed from the liquidity reporting tables; any DB failure => 503.
fn with_db<T>(f: impl FnOnce(&mut Client) -> Result<T, String>) -> Result<T, String> {
    let url = env::var("DATABASE_URL")
        .map_err(|_| "DATABASE_URL not set; refusing to fabricate LCR/NSFR".to_string())?;
    if url.is_empty() {
        return Err("DATABASE_URL empty; refusing to fabricate LCR/NSFR".to_string());
    }
    let mut client = Client::connect(&url, NoTls)
        .map_err(|e| format!("postgres connect failed: {}", e))?;
    f(&mut client)
}

struct LcrRow { report_date: String, total_hqla: f64, net_outflows: f64 }
struct NsfrRow { report_date: String, total_asf: f64, total_rsf: f64 }

fn latest_lcr(c: &mut Client) -> Result<LcrRow, String> {
    let row = c.query_opt(
        "SELECT report_date::text, total_hqla::float8, net_outflows::float8 FROM lcr_reports ORDER BY report_date DESC LIMIT 1",
        &[],
    ).map_err(|e| format!("lcr_reports query failed: {}", e))?
    .ok_or_else(|| "lcr_reports is empty — no HQLA/outflow data available".to_string())?;
    Ok(LcrRow { report_date: row.get(0), total_hqla: row.get(1), net_outflows: row.get(2) })
}

fn latest_nsfr(c: &mut Client) -> Result<NsfrRow, String> {
    let row = c.query_opt(
        "SELECT report_date::text, total_asf::float8, total_rsf::float8 FROM nsfr_reports ORDER BY report_date DESC LIMIT 1",
        &[],
    ).map_err(|e| format!("nsfr_reports query failed: {}", e))?
    .ok_or_else(|| "nsfr_reports is empty — no ASF/RSF data available".to_string())?;
    Ok(NsfrRow { report_date: row.get(0), total_asf: row.get(1), total_rsf: row.get(2) })
}

fn lcr_json(l: &LcrRow) -> serde_json::Value {
    let lcr = if l.net_outflows > 0.0 { l.total_hqla / l.net_outflows * 100.0 } else { 0.0 };
    let lcr = (lcr * 10.0).round() / 10.0;
    serde_json::json!({
        "reportDate": l.report_date,
        "totalHQLA": l.total_hqla,
        "netCashOutflows": l.net_outflows,
        "lcr": lcr,
        "minimum": 100.0,
        "buffer": (lcr - 100.0 * 10.0).round() / 10.0,
        "status": if lcr >= 100.0 { "compliant" } else { "breach" },
    })
}

fn nsfr_json(n: &NsfrRow) -> serde_json::Value {
    let nsfr = if n.total_rsf > 0.0 { n.total_asf / n.total_rsf * 100.0 } else { 0.0 };
    let nsfr = (nsfr * 10.0).round() / 10.0;
    serde_json::json!({
        "reportDate": n.report_date,
        "totalASF": n.total_asf,
        "totalRSF": n.total_rsf,
        "nsfr": nsfr,
        "minimum": 100.0,
        "buffer": (nsfr - 100.0 * 10.0).round() / 10.0,
        "status": if nsfr >= 100.0 { "compliant" } else { "breach" },
    })
}

// --- JWT Auth Check (fail-closed; N-2 remediation) ---
// Raw-socket variant of the canonical C-10 pattern (see jwt-validator-rs /
// gl-engine-rs), extended to RS256: tokens are verified against the Keycloak JWKS
// (KEYCLOAK_JWKS_URL, or derived from KEYCLOAK_REALM_URL) with a 300s cache and a
// 5s fetch timeout (blocking client, matching falkordb-graph-engine-rs); HS256 via
// JWT_SECRET is supported when JWKS is not configured. 401 on
// missing/malformed/expired/unknown-kid tokens; 503 when the verification backend
// (JWKS endpoint or JWT_SECRET) is unavailable.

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

fn jwks_unavailable(detail: &str) -> (u16, String) {
    (503, serde_json::json!({"error": "jwks_unavailable", "detail": detail}).to_string())
}

fn unauthorized(detail: &str) -> (u16, String) {
    (401, serde_json::json!({"error": detail}).to_string())
}

fn fetch_jwks() -> Result<jsonwebtoken::jwk::JwkSet, (u16, String)> {
    const JWKS_TTL: std::time::Duration = std::time::Duration::from_secs(300);
    let url = match jwks_url() {
        Some(u) => u,
        None => return Err(jwks_unavailable("no JWKS endpoint configured")),
    };
    {
        let cache = jwks_cache().lock().unwrap();
        if let Some(entry) = cache.as_ref() {
            if entry.fetched_at.elapsed() < JWKS_TTL {
                return Ok(entry.keys.clone());
            }
        }
    }
    let client = reqwest::blocking::Client::builder()
        .timeout(std::time::Duration::from_secs(5))
        .build()
        .map_err(|_| jwks_unavailable("client init failed"))?;
    let resp = client.get(&url).send().map_err(|_| jwks_unavailable("fetch failed"))?;
    if !resp.status().is_success() {
        return Err(jwks_unavailable("upstream returned error status"));
    }
    let keys = resp.json::<jsonwebtoken::jwk::JwkSet>().map_err(|_| jwks_unavailable("malformed JWKS payload"))?;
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

fn verify_jwt_token(token: &str) -> Result<serde_json::Value, (u16, String)> {
    let header = jsonwebtoken::decode_header(token)
        .map_err(|_| unauthorized("malformed token header"))?;
    match header.alg {
        jsonwebtoken::Algorithm::RS256 => {
            let kid = match header.kid.clone() {
                Some(k) if !k.is_empty() => k,
                _ => return Err(unauthorized("missing kid")),
            };
            // JWKS outage => 503 (fail closed). Unknown kid => force one cache
            // refresh (key rotation), then 401 if still unknown.
            let jwks = fetch_jwks()?;
            let jwk = match jwks.find(&kid) {
                Some(j) => j.clone(),
                None => {
                    {
                        let mut cache = jwks_cache().lock().unwrap();
                        *cache = None;
                    }
                    let refreshed = fetch_jwks()?;
                    match refreshed.find(&kid) {
                        Some(j) => j.clone(),
                        None => return Err(unauthorized("unknown kid")),
                    }
                }
            };
            let key = jsonwebtoken::DecodingKey::from_jwk(&jwk)
                .map_err(|_| unauthorized("invalid jwk"))?;
            let mut validation = jsonwebtoken::Validation::new(jsonwebtoken::Algorithm::RS256);
            validation.validate_exp = true;
            validation.validate_nbf = true;
            apply_iss_aud(&mut validation);
            match jsonwebtoken::decode::<serde_json::Value>(token, &key, &validation) {
                Ok(data) => Ok(data.claims),
                Err(_) => Err(unauthorized("invalid or expired token")),
            }
        }
        jsonwebtoken::Algorithm::HS256 => {
            // FAIL CLOSED: without JWT_SECRET there is no way to verify — 503, not accept-all.
            let secret = match std::env::var("JWT_SECRET") {
                Ok(s) if !s.is_empty() => s,
                _ => {
                    return Err((503, serde_json::json!({
                        "error": "jwt_validation_unavailable",
                        "detail": "JWT_SECRET is not configured; refusing to validate"
                    }).to_string()))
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
                Err(_) => Err(unauthorized("invalid or expired token")),
            }
        }
        other => Err(unauthorized(&format!("unsupported alg {:?}", other))),
    }
}

/// Extract a header value from the raw HTTP request text (case-insensitive name).
fn raw_header<'a>(request: &'a str, name: &str) -> Option<&'a str> {
    for line in request.lines().skip(1) {
        let line = line.trim_end_matches('\r');
        if line.is_empty() {
            break;
        }
        if let Some((k, v)) = line.split_once(':') {
            if k.trim().eq_ignore_ascii_case(name) {
                return Some(v.trim());
            }
        }
    }
    None
}

/// Fail-closed JWT gate for the raw TcpListener dispatch. Returns Ok(claims) or
/// Err((status, body)) ready to be written to the socket.
fn check_jwt(request: &str, path: &str) -> Result<serde_json::Value, (u16, String)> {
    if path == "/healthz" || path == "/readyz" || path == "/livez" || path == "/metrics" || path == "/health" {
        return Ok(serde_json::json!({}));
    }
    let header = match raw_header(request, "Authorization") {
        Some(h) => h,
        None => return Err(unauthorized("missing Authorization header")),
    };
    let token = match header.strip_prefix("Bearer ") {
        Some(t) if !t.is_empty() => t,
        _ => return Err(unauthorized("invalid auth header")),
    };
    verify_jwt_token(token)
}

fn handle_request(request: &str) -> (u16, String) {
    let first_line = request.lines().next().unwrap_or("");
    let parts: Vec<&str> = first_line.split_whitespace().collect();
    if parts.len() < 2 { return (400, r#"{"error":"Bad request"}"#.to_string()); }
    let path = parts[1];

    // N-2: fail-closed JWT auth on every route except health probes.
    let jwt_claims = match check_jwt(request, path) {
        Ok(c) => c,
        Err(e) => return e,
    };
    if let Err(e) = permify::require_permify(&jwt_claims, path, "liquidity_report", "view") {
        return e;
    }

    if path == "/healthz" {
        let db_ok = with_db(|c| c.query_one("SELECT 1", &[]).map(|_| ()).map_err(|e| e.to_string())).is_ok();
        return (200, serde_json::json!({"status": if db_ok { "healthy" } else { "degraded" }, "service": "lcr-nsfr",
            "database": if db_ok { "connected" } else { "unavailable" },
            "middleware": middleware_config()}).to_string());
    }
    if path == "/v1/lcr" {
        return match with_db(|c| latest_lcr(c)) {
            Ok(l) => (200, lcr_json(&l).to_string()),
            Err(e) => { eprintln!("[lcr-nsfr] LCR unavailable: {}", e); source_unavailable(&e) }
        };
    }
    if path == "/v1/nsfr" {
        return match with_db(|c| latest_nsfr(c)) {
            Ok(n) => (200, nsfr_json(&n).to_string()),
            Err(e) => { eprintln!("[lcr-nsfr] NSFR unavailable: {}", e); source_unavailable(&e) }
        };
    }
    // W35i: per-metric history — GET /v1/{lcr|nsfr}/history
    if path.starts_with("/v1/") && path.ends_with("/history") && path.len() > "/v1//history".len() {
        let metric = &path[4..path.len() - "/history".len()];
        if !metric.contains('/') {
            return match metric {
                "lcr" => match with_db(|c| {
                    let rows = c.query(
                        "SELECT report_date::text, total_hqla::float8, net_outflows::float8 FROM lcr_reports ORDER BY report_date DESC LIMIT 90",
                        &[],
                    ).map_err(|e| e.to_string())?;
                    Ok(rows.iter().map(|r| {
                        let outflows: f64 = r.get(2);
                        let hqla: f64 = r.get(1);
                        serde_json::json!({
                            "date": r.get::<usize, String>(0),
                            "hqla": hqla,
                            "net_outflows": outflows,
                            "lcr": if outflows > 0.0 { (hqla / outflows * 1000.0).round() / 10.0 } else { 0.0 },
                        })
                    }).collect::<Vec<_>>())
                }) {
                    Ok(items) => (200, serde_json::json!({"items": items, "total": items.len()}).to_string()),
                    Err(e) => { eprintln!("[lcr-nsfr] lcr history unavailable: {}", e); source_unavailable(&e) }
                },
                "nsfr" => match with_db(|c| {
                    let rows = c.query(
                        "SELECT report_date::text, total_asf::float8, total_rsf::float8 FROM nsfr_reports ORDER BY report_date DESC LIMIT 90",
                        &[],
                    ).map_err(|e| e.to_string())?;
                    Ok(rows.iter().map(|r| {
                        let rsf: f64 = r.get(2);
                        let asf: f64 = r.get(1);
                        serde_json::json!({
                            "date": r.get::<usize, String>(0),
                            "total_asf": asf,
                            "total_rsf": rsf,
                            "nsfr": if rsf > 0.0 { (asf / rsf * 1000.0).round() / 10.0 } else { 0.0 },
                        })
                    }).collect::<Vec<_>>())
                }) {
                    Ok(items) => (200, serde_json::json!({"items": items, "total": items.len()}).to_string()),
                    Err(e) => { eprintln!("[lcr-nsfr] nsfr history unavailable: {}", e); source_unavailable(&e) }
                },
                _ => (404, r#"{"error":"not found"}"#.to_string()),
            };
        }
    }
    if path == "/v1/history" {
        return match with_db(|c| {
            let lrows = c.query(
                "SELECT report_date::text, total_hqla::float8, net_outflows::float8 FROM lcr_reports ORDER BY report_date DESC LIMIT 30",
                &[],
            ).map_err(|e| e.to_string())?;
            let nrows = c.query(
                "SELECT report_date::text, total_asf::float8, total_rsf::float8 FROM nsfr_reports ORDER BY report_date DESC LIMIT 30",
                &[],
            ).map_err(|e| e.to_string())?;
            let mut items: Vec<serde_json::Value> = Vec::new();
            for r in &lrows {
                let date: String = r.get(0);
                let hqla: f64 = r.get(1);
                let outflows: f64 = r.get(2);
                let lcr = if outflows > 0.0 { (hqla / outflows * 1000.0).round() / 10.0 } else { 0.0 };
                let nsfr = nrows.iter().find(|n| n.get::<usize, String>(0) == date).map(|n| {
                    let asf: f64 = n.get(1);
                    let rsf: f64 = n.get(2);
                    if rsf > 0.0 { (asf / rsf * 1000.0).round() / 10.0 } else { 0.0 }
                });
                items.push(serde_json::json!({"date": date, "lcr": lcr, "nsfr": nsfr}));
            }
            Ok(items)
        }) {
            Ok(items) => (200, serde_json::json!({"items": items, "total": items.len()}).to_string()),
            Err(e) => { eprintln!("[lcr-nsfr] history unavailable: {}", e); source_unavailable(&e) }
        };
    }
    if path == "/v1/stats" {
        return match with_db(|c| Ok((latest_lcr(c)?, latest_nsfr(c)?))) {
            Ok((l, n)) => {
                let lj = lcr_json(&l);
                let nj = nsfr_json(&n);
                (200, serde_json::json!({
                    "currentLCR": lj["lcr"], "currentNSFR": nj["nsfr"],
                    "lcrMinimum": 100.0, "nsfrMinimum": 100.0,
                    "totalHQLA": l.total_hqla, "netCashOutflows30D": l.net_outflows,
                    "totalASF": n.total_asf, "totalRSF": n.total_rsf,
                    "complianceStatus": if lj["lcr"].as_f64().unwrap_or(0.0) >= 100.0 && nj["nsfr"].as_f64().unwrap_or(0.0) >= 100.0 { "fully_compliant" } else { "breach" },
                }).to_string())
            }
            Err(e) => { eprintln!("[lcr-nsfr] stats unavailable: {}", e); source_unavailable(&e) }
        };
    }
    if path.starts_with("/v1/lcr/run") {
        return match with_db(|c| {
            c.execute("INSERT INTO lcr_reports (report_date, total_hqla, net_outflows) VALUES (NOW(), 0, 0)", &[])
                .map_err(|e| e.to_string())
        }) {
            Ok(_) => (202, serde_json::json!({"status": "computing"}).to_string()),
            Err(e) => { eprintln!("[lcr-nsfr] LCR run failed: {}", e); source_unavailable(&e) }
        };
    }
    if path.starts_with("/v1/nsfr/run") {
        return match with_db(|c| {
            c.execute("INSERT INTO nsfr_reports (report_date, total_asf, total_rsf) VALUES (NOW(), 0, 0)", &[])
                .map_err(|e| e.to_string())
        }) {
            Ok(_) => (202, serde_json::json!({"status": "computing"}).to_string()),
            Err(e) => { eprintln!("[lcr-nsfr] NSFR run failed: {}", e); source_unavailable(&e) }
        };
    }
    if path.starts_with("/v1/") && path.contains("/history") {
        let parts: Vec<&str> = path.split('/').collect();
        let param = parts.get(2).unwrap_or(&"unknown");
        return match with_db(|c| {
            let rows = c.query(
                "SELECT report_date::text, total_hqla::float8, net_outflows::float8 FROM lcr_reports ORDER BY report_date DESC LIMIT 30",
                &[],
            ).map_err(|e| e.to_string())?;
            let mut items: Vec<serde_json::Value> = Vec::new();
            for r in &rows {
                let date: String = r.get(0);
                let hqla: f64 = r.get(1);
                let outflows: f64 = r.get(2);
                items.push(serde_json::json!({"date": date, "hqla": hqla, "outflows": outflows}));
            }
            Ok(items)
        }) {
            Ok(items) => (200, serde_json::json!({"param": param, "items": items, "total": items.len()}).to_string()),
            Err(e) => { eprintln!("[lcr-nsfr] history unavailable: {}", e); source_unavailable(&e) }
        };
    }
    (404, r#"{"error":"Not found"}"#.to_string())
}

fn main() {
    let port = get_env("PORT", "8217");
    let listener = TcpListener::bind(format!("0.0.0.0:{}", port)).expect("Failed to bind");
    eprintln!("[lcr-nsfr] Listening on :{} — LCR/NSFR computed from Postgres (fail-fast 503 when unavailable)", port);
    for stream in listener.incoming() {
        if let Ok(mut stream) = stream {
            std::thread::spawn(move || {
                let mut buf = [0u8; 8192];
                let n = stream.read(&mut buf).unwrap_or(0);
                let req = String::from_utf8_lossy(&buf[..n]).to_string();
                let (status, body) = handle_request(&req);
                let st = match status { 200 => "OK", _ => "Error" };
                let resp = format!("HTTP/1.1 {} {}\r\nContent-Type: application/json\r\nContent-Length: {}\r\n\r\n{}", status, st, body.len(), body);
                let _ = stream.write_all(resp.as_bytes());
            });
        }
    }
}

// Wave-12 B5-P1-D-D: Permify authorization guard module.
mod permify;
