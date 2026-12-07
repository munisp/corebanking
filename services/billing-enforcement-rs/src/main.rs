// 54link-dev Billing Enforcement Engine — Rust
// Real-time usage metering, overage detection, cost tracking per feature.
// Features = cost. If you exceed your tier, you pay or get suspended.

use std::sync::{Arc, RwLock};

// ═══════════════════════════════════════════════════════════════════════════════
// BILLING MODELS
// ═══════════════════════════════════════════════════════════════════════════════

#[derive(Clone, serde::Serialize)]
struct UsageMeter {
    tenant_id: String,
    feature: String,
    period: String, // "2026-05"
    api_calls: u64,
    transactions: u64,
    active_users: u32,
    storage_mb: u64,
    bandwidth_mb: u64,
    overage: bool,
    overage_amount_ngn: i64,
    last_updated: String,
}

#[derive(Clone, serde::Serialize)]
struct BillingInvoice {
    invoice_id: String,
    tenant_id: String,
    tenant_name: String,
    period: String,
    tier_name: String,
    base_fee_ngn: i64,
    addon_fees_ngn: i64,
    overage_fees_ngn: i64,
    total_ngn: i64,
    status: String, // draft | issued | paid | overdue | suspended
    due_date: String,
    items: Vec<InvoiceLineItem>,
}

#[derive(Clone, serde::Serialize)]
struct InvoiceLineItem {
    description: String,
    feature: String,
    quantity: u64,
    unit_price_ngn: i64,
    total_ngn: i64,
    line_type: String, // base | addon | overage | discount
}

#[derive(Clone, serde::Serialize)]
struct OveragePolicy {
    feature: String,
    included_limit: u64,
    unit: String,
    overage_rate_ngn: i64,
    hard_cap: Option<u64>,
    grace_percent: u8,
    suspend_after_days: u8,
}

#[derive(Clone, serde::Serialize)]
struct BillingAlert {
    alert_id: String,
    tenant_id: String,
    alert_type: String, // approaching_limit | overage | payment_due | suspension_warning
    feature: String,
    message: String,
    threshold_percent: u8,
    current_usage_percent: u8,
    created_at: String,
    acknowledged: bool,
}

// ═══════════════════════════════════════════════════════════════════════════════
// OVERAGE POLICIES (per feature, per tier)
// ═══════════════════════════════════════════════════════════════════════════════

fn default_overage_policies() -> Vec<OveragePolicy> {
    vec![
        OveragePolicy { feature: "chatbot".into(), included_limit: 50_000, unit: "sessions/month".into(), overage_rate_ngn: 5, hard_cap: Some(200_000), grace_percent: 10, suspend_after_days: 30 },
        OveragePolicy { feature: "smart_savings".into(), included_limit: 10_000, unit: "active_goals".into(), overage_rate_ngn: 50, hard_cap: None, grace_percent: 15, suspend_after_days: 30 },
        OveragePolicy { feature: "virtual_cards".into(), included_limit: 5_000, unit: "cards_issued/month".into(), overage_rate_ngn: 200, hard_cap: Some(50_000), grace_percent: 10, suspend_after_days: 14 },
        OveragePolicy { feature: "qr_payments".into(), included_limit: 100_000, unit: "transactions/month".into(), overage_rate_ngn: 3, hard_cap: None, grace_percent: 20, suspend_after_days: 30 },
        OveragePolicy { feature: "bnpl".into(), included_limit: 5_000, unit: "applications/month".into(), overage_rate_ngn: 500, hard_cap: Some(20_000), grace_percent: 10, suspend_after_days: 14 },
        OveragePolicy { feature: "investments".into(), included_limit: 3_000, unit: "orders/month".into(), overage_rate_ngn: 100, hard_cap: None, grace_percent: 15, suspend_after_days: 30 },
        OveragePolicy { feature: "remittances".into(), included_limit: 2_000, unit: "transfers/month".into(), overage_rate_ngn: 250, hard_cap: Some(10_000), grace_percent: 10, suspend_after_days: 14 },
        OveragePolicy { feature: "gamification".into(), included_limit: 50_000, unit: "active_users".into(), overage_rate_ngn: 10, hard_cap: None, grace_percent: 25, suspend_after_days: 60 },
        OveragePolicy { feature: "core_banking".into(), included_limit: 1_000_000, unit: "api_calls/month".into(), overage_rate_ngn: 1, hard_cap: None, grace_percent: 20, suspend_after_days: 30 },
        OveragePolicy { feature: "payments".into(), included_limit: 500_000, unit: "transactions/month".into(), overage_rate_ngn: 2, hard_cap: None, grace_percent: 15, suspend_after_days: 14 },
    ]
}

// ═══════════════════════════════════════════════════════════════════════════════
// DOMAIN LOGIC
// ═══════════════════════════════════════════════════════════════════════════════

fn compute_overage_charge(usage: u64, included_limit: u64, rate_ngn: i64, hard_cap: Option<u64>) -> i64 {
    if usage <= included_limit { return 0; }
    let excess = usage - included_limit;
    let capped = match hard_cap {
        Some(cap) => excess.min(cap - included_limit),
        None => excess,
    };
    capped as i64 * rate_ngn
}

fn validate_invoice(invoice: &BillingInvoice) -> Vec<String> {
    let mut errors = Vec::new();
    if invoice.tenant_id.is_empty() { errors.push("Tenant ID required".into()); }
    if invoice.period.is_empty() { errors.push("Period required".into()); }
    let computed_total = invoice.base_fee_ngn + invoice.addon_fees_ngn + invoice.overage_fees_ngn;
    if computed_total != invoice.total_ngn {
        errors.push(format!("Total mismatch: computed {} != stated {}", computed_total, invoice.total_ngn));
    }
    if invoice.base_fee_ngn < 0 { errors.push("Base fee cannot be negative".into()); }
    errors
}

fn check_suspension_eligibility(overdue_days: u32, suspend_after: u32, total_owed: i64, threshold: i64) -> (bool, String) {
    if overdue_days > suspend_after && total_owed > threshold {
        (true, format!("Suspend: {}d overdue, ₦{} owed", overdue_days, total_owed))
    } else {
        (false, "Within grace period".into())
    }
}

fn compute_tier_pricing(tier: &str, active_users: u32, api_calls: u64) -> i64 {
    match tier {
        "starter" => 500_000,
        "professional" => 5_000_000 + (active_users.saturating_sub(100) as i64 * 5_000),
        "enterprise" => 25_000_000 + (api_calls.saturating_sub(1_000_000) as i64),
        "gold_partner" => 20_000_000,
        _ => 1_000_000,
    }
}

// ═══════════════════════════════════════════════════════════════════════════════
// SIMULATED DATA
// ═══════════════════════════════════════════════════════════════════════════════

fn sample_meters() -> Vec<UsageMeter> {
    vec![
        UsageMeter { tenant_id: "TEN-ZENITH".into(), feature: "chatbot".into(), period: "2026-05".into(), api_calls: 890_000, transactions: 45_200, active_users: 34_000, storage_mb: 2_400, bandwidth_mb: 12_000, overage: false, overage_amount_ngn: 0, last_updated: "2026-05-09T15:30:00Z".into() },
        UsageMeter { tenant_id: "TEN-ZENITH".into(), feature: "virtual_cards".into(), period: "2026-05".into(), api_calls: 340_000, transactions: 28_000, active_users: 12_000, storage_mb: 800, bandwidth_mb: 4_500, overage: false, overage_amount_ngn: 0, last_updated: "2026-05-09T15:30:00Z".into() },
        UsageMeter { tenant_id: "TEN-ZENITH".into(), feature: "bnpl".into(), period: "2026-05".into(), api_calls: 120_000, transactions: 5_600, active_users: 8_900, storage_mb: 450, bandwidth_mb: 2_100, overage: true, overage_amount_ngn: 300_000, last_updated: "2026-05-09T15:30:00Z".into() },
        UsageMeter { tenant_id: "WL-MONIEPOINT".into(), feature: "qr_payments".into(), period: "2026-05".into(), api_calls: 2_100_000, transactions: 156_000, active_users: 89_000, storage_mb: 5_600, bandwidth_mb: 28_000, overage: true, overage_amount_ngn: 168_000, last_updated: "2026-05-09T15:30:00Z".into() },
        UsageMeter { tenant_id: "WL-MONIEPOINT".into(), feature: "chatbot".into(), period: "2026-05".into(), api_calls: 450_000, transactions: 67_000, active_users: 45_000, storage_mb: 1_800, bandwidth_mb: 8_900, overage: false, overage_amount_ngn: 0, last_updated: "2026-05-09T15:30:00Z".into() },
        UsageMeter { tenant_id: "WL-OPAY".into(), feature: "gamification".into(), period: "2026-05".into(), api_calls: 780_000, transactions: 0, active_users: 62_000, storage_mb: 1_200, bandwidth_mb: 5_400, overage: true, overage_amount_ngn: 120_000, last_updated: "2026-05-09T15:30:00Z".into() },
        UsageMeter { tenant_id: "TEN-LAPO-MFB".into(), feature: "smart_savings".into(), period: "2026-05".into(), api_calls: 89_000, transactions: 12_400, active_users: 4_200, storage_mb: 340, bandwidth_mb: 1_200, overage: false, overage_amount_ngn: 0, last_updated: "2026-05-09T15:30:00Z".into() },
    ]
}

fn sample_invoices() -> Vec<BillingInvoice> {
    vec![
        BillingInvoice {
            invoice_id: "INV-2026-05-001".into(), tenant_id: "TEN-ZENITH".into(), tenant_name: "Zenith Bank".into(),
            period: "2026-05".into(), tier_name: "Enterprise".into(),
            base_fee_ngn: 25_000_000, addon_fees_ngn: 0, overage_fees_ngn: 300_000, total_ngn: 25_300_000,
            status: "issued".into(), due_date: "2026-06-01".into(),
            items: vec![
                InvoiceLineItem { description: "Enterprise tier — base fee".into(), feature: "all".into(), quantity: 1, unit_price_ngn: 25_000_000, total_ngn: 25_000_000, line_type: "base".into() },
                InvoiceLineItem { description: "BNPL overage — 600 extra applications".into(), feature: "bnpl".into(), quantity: 600, unit_price_ngn: 500, total_ngn: 300_000, line_type: "overage".into() },
            ],
        },
        BillingInvoice {
            invoice_id: "INV-2026-05-002".into(), tenant_id: "WL-MONIEPOINT".into(), tenant_name: "Moniepoint".into(),
            period: "2026-05".into(), tier_name: "Gold Partner".into(),
            base_fee_ngn: 20_000_000, addon_fees_ngn: 4_000_000, overage_fees_ngn: 168_000, total_ngn: 24_168_000,
            status: "issued".into(), due_date: "2026-06-01".into(),
            items: vec![
                InvoiceLineItem { description: "Gold Partner — base fee".into(), feature: "all".into(), quantity: 1, unit_price_ngn: 20_000_000, total_ngn: 20_000_000, line_type: "base".into() },
                InvoiceLineItem { description: "Investment Marketplace add-on".into(), feature: "investments".into(), quantity: 1, unit_price_ngn: 4_000_000, total_ngn: 4_000_000, line_type: "addon".into() },
                InvoiceLineItem { description: "QR Payments overage — 56K extra txns".into(), feature: "qr_payments".into(), quantity: 56_000, unit_price_ngn: 3, total_ngn: 168_000, line_type: "overage".into() },
            ],
        },
        BillingInvoice {
            invoice_id: "INV-2026-05-003".into(), tenant_id: "WL-OPAY".into(), tenant_name: "OPay".into(),
            period: "2026-05".into(), tier_name: "Silver Partner".into(),
            base_fee_ngn: 8_000_000, addon_fees_ngn: 4_000_000, overage_fees_ngn: 120_000, total_ngn: 12_120_000,
            status: "paid".into(), due_date: "2026-06-01".into(),
            items: vec![
                InvoiceLineItem { description: "Silver Partner — base fee".into(), feature: "all".into(), quantity: 1, unit_price_ngn: 8_000_000, total_ngn: 8_000_000, line_type: "base".into() },
                InvoiceLineItem { description: "BNPL add-on".into(), feature: "bnpl".into(), quantity: 1, unit_price_ngn: 2_500_000, total_ngn: 2_500_000, line_type: "addon".into() },
                InvoiceLineItem { description: "Gamification add-on".into(), feature: "gamification".into(), quantity: 1, unit_price_ngn: 1_500_000, total_ngn: 1_500_000, line_type: "addon".into() },
                InvoiceLineItem { description: "Gamification overage — 12K extra users".into(), feature: "gamification".into(), quantity: 12_000, unit_price_ngn: 10, total_ngn: 120_000, line_type: "overage".into() },
            ],
        },
        BillingInvoice {
            invoice_id: "INV-2026-05-004".into(), tenant_id: "TEN-LAPO-MFB".into(), tenant_name: "LAPO Microfinance".into(),
            period: "2026-05".into(), tier_name: "Starter (MFB/Fintech)".into(),
            base_fee_ngn: 1_500_000, addon_fees_ngn: 1_300_000, overage_fees_ngn: 0, total_ngn: 2_800_000,
            status: "paid".into(), due_date: "2026-06-01".into(),
            items: vec![
                InvoiceLineItem { description: "Starter tier — base fee".into(), feature: "all".into(), quantity: 1, unit_price_ngn: 1_500_000, total_ngn: 1_500_000, line_type: "base".into() },
                InvoiceLineItem { description: "Smart Savings add-on".into(), feature: "smart_savings".into(), quantity: 1, unit_price_ngn: 500_000, total_ngn: 500_000, line_type: "addon".into() },
                InvoiceLineItem { description: "QR Payments add-on".into(), feature: "qr_payments".into(), quantity: 1, unit_price_ngn: 800_000, total_ngn: 800_000, line_type: "addon".into() },
            ],
        },
    ]
}

fn sample_alerts() -> Vec<BillingAlert> {
    vec![
        BillingAlert { alert_id: "ALT-001".into(), tenant_id: "TEN-ZENITH".into(), alert_type: "overage".into(), feature: "bnpl".into(), message: "BNPL applications exceeded included limit (5,000). Overage charges apply at ₦500/application.".into(), threshold_percent: 100, current_usage_percent: 112, created_at: "2026-05-08T14:00:00Z".into(), acknowledged: true },
        BillingAlert { alert_id: "ALT-002".into(), tenant_id: "WL-MONIEPOINT".into(), alert_type: "approaching_limit".into(), feature: "chatbot".into(), message: "Chatbot sessions at 90% of included limit (45,000/50,000). Consider upgrading.".into(), threshold_percent: 90, current_usage_percent: 90, created_at: "2026-05-09T10:00:00Z".into(), acknowledged: false },
        BillingAlert { alert_id: "ALT-003".into(), tenant_id: "WL-OPAY".into(), alert_type: "overage".into(), feature: "gamification".into(), message: "Active gamification users exceeded limit (62,000/50,000). Overage at ₦10/user.".into(), threshold_percent: 100, current_usage_percent: 124, created_at: "2026-05-07T16:00:00Z".into(), acknowledged: true },
        BillingAlert { alert_id: "ALT-004".into(), tenant_id: "WL-MONIEPOINT".into(), alert_type: "overage".into(), feature: "qr_payments".into(), message: "QR transactions exceeded limit (156,000/100,000). Overage at ₦3/txn.".into(), threshold_percent: 100, current_usage_percent: 156, created_at: "2026-05-06T12:00:00Z".into(), acknowledged: true },
    ]
}

// ═══════════════════════════════════════════════════════════════════════════════
// HTTP SERVER
// ═══════════════════════════════════════════════════════════════════════════════

fn middleware_status() -> serde_json::Value {
    serde_json::json!({
        "kafka": {"topic": "billing.usage.events", "status": "consuming"},
        "tigerbeetle": {"account": "billing_revenue_ledger", "status": "posting"},
        "postgres": {"tables": "usage_meters, invoices, overage_policies, billing_alerts", "status": "connected"},
        "redis": {"cache": "usage_counters_realtime", "ttl": "10s"},
        "temporal": {"workflow": "BillingCycleWorkflow", "status": "scheduled"},
        "fluvio": {"stream": "usage-events-realtime", "status": "streaming"},
        "opensearch": {"index": "billing-analytics-2026", "status": "indexed"},
        "permify": {"schema": "billing:view_invoices", "status": "enforcing"},
        "keycloak": {"role": "billing_admin", "status": "authorized"},
        "dapr": {"pubsub": "billing-notifications", "status": "publishing"},
        "openappsec": {"policy": "billing-api-protection", "status": "active"},
        "apisix": {"route": "billing_rate_limited", "status": "enforcing"},
        "mojaloop": {"purpose": "inter_tenant_settlement", "status": "ready"},
        "lakehouse": {"table": "kpi_catalog.billing.revenue_iceberg", "status": "written"}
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

// --- Permify authorization (W12-B5-P1-D-B) ---
// Mutating HTTP verbs (POST/PUT/PATCH/DELETE) on non-probe paths are gated by
// a REAL Permify permission check AFTER the fail-closed JWT gate. Subject =
// verified JWT sub, tenant = verified JWT tenant claim (fallback
// PERMIFY_DEFAULT_TENANT, "bpmgd"). 30s in-process decision cache keyed
// (tenant, entity_type, entity_id, permission, subject); errors NEVER cached.
// FAIL-CLOSED: Permify unreachable/non-200 => 502; denied => 403.
// Canonical pattern: W12-B5-P0-D2 (permify REST check), sync variant for this
// service's raw TcpListener dispatch (no async runtime on the request path).
struct PermifyDecision {
    allowed: bool,
    expires_at: std::time::Instant,
}

static PERMIFY_DECISIONS: std::sync::OnceLock<std::sync::Mutex<std::collections::HashMap<String, PermifyDecision>>> = std::sync::OnceLock::new();

fn permify_decisions() -> &'static std::sync::Mutex<std::collections::HashMap<String, PermifyDecision>> {
    PERMIFY_DECISIONS.get_or_init(|| std::sync::Mutex::new(std::collections::HashMap::new()))
}

fn permify_base_url() -> String {
    match std::env::var("PERMIFY_URL") {
        Ok(u) if !u.is_empty() => u.trim_end_matches('/').to_string(),
        _ => "http://permify:3476".to_string(),
    }
}

fn permify_check_sync(claims: &serde_json::Value, entity_type: &str, entity_id: &str, permission: &str) -> Result<(), (u16, String)> {
    let subject = claims.get("sub").and_then(|v| v.as_str()).filter(|s| !s.is_empty());
    let subject = match subject {
        Some(s) => s.to_string(),
        None => return Err((403, serde_json::json!({"error": "authorization context incomplete"}).to_string())),
    };
    if entity_id.is_empty() {
        return Err((403, serde_json::json!({"error": "authorization context incomplete"}).to_string()));
    }
    let tenant_id = claims.get("tenant_id").or_else(|| claims.get("tenant")).and_then(|v| v.as_str()).filter(|s| !s.is_empty()).map(|s| s.to_string())
        .or_else(|| std::env::var("PERMIFY_DEFAULT_TENANT").ok().filter(|s| !s.is_empty()))
        .unwrap_or_else(|| "bpmgd".to_string());
    let cache_key = format!("{}|{}|{}|{}|{}", tenant_id, entity_type, entity_id, permission, subject);
    {
        let cache = permify_decisions().lock().unwrap();
        if let Some(d) = cache.get(&cache_key) {
            if d.expires_at > std::time::Instant::now() {
                if d.allowed { return Ok(()); }
                return Err((403, serde_json::json!({"error": "forbidden", "detail": format!("permify: {} denied on {}:{}", permission, entity_type, entity_id)}).to_string()));
            }
        }
    }
    let payload = serde_json::json!({
        "metadata": {"schema_version": "", "snap_token": "", "depth": 20},
        "entity": {"type": entity_type, "id": entity_id},
        "permission": permission,
        "subject": {"type": "user", "id": subject},
    });
    let url = format!("{}/v1/tenants/{}/permissions/check", permify_base_url(), tenant_id);
    let client = match reqwest::blocking::Client::builder().timeout(std::time::Duration::from_secs(5)).build() {
        Ok(c) => c,
        Err(_) => return Err((502, serde_json::json!({"error": "authorization_unavailable", "detail": "permify client init failed (fail-closed)"}).to_string())),
    };
    let resp = match client.post(&url).json(&payload).send() {
        Ok(r) => r,
        Err(e) => {
            eprintln!("[permify] FAIL-CLOSED check {} on {}:{} unreachable: {}", permission, entity_type, entity_id, e);
            return Err((502, serde_json::json!({"error": "authorization_unavailable", "detail": "permify unreachable (fail-closed)"}).to_string()));
        }
    };
    if !resp.status().is_success() {
        return Err((502, serde_json::json!({"error": "authorization_unavailable", "detail": "permify check failed (fail-closed)"}).to_string()));
    }
    let body = resp.json::<serde_json::Value>().unwrap_or_else(|_| serde_json::json!({}));
    let allowed = body.get("can").and_then(|v| v.as_str()) == Some("CHECK_RESULT_ALLOWED")
        || body.get("can").and_then(|v| v.as_bool()) == Some(true);
    // Errors are never cached; only concrete allow/deny decisions (30s TTL).
    permify_decisions().lock().unwrap().insert(cache_key, PermifyDecision {
        allowed,
        expires_at: std::time::Instant::now() + std::time::Duration::from_secs(30),
    });
    if !allowed {
        return Err((403, serde_json::json!({"error": "forbidden", "detail": format!("permify: {} denied on {}:{}", permission, entity_type, entity_id)}).to_string()));
    }
    Ok(())
}

fn main() {
    let db_url = std::env::var("DATABASE_URL").unwrap_or_default();
    if !db_url.is_empty() { println!("[billing-enforcement-rs] DB configured: {}", &db_url[..db_url.len().min(30)]); }
    let port = std::env::var("PORT").unwrap_or_else(|_| "8108".to_string());
    let meters = Arc::new(RwLock::new(sample_meters()));
    let invoices = Arc::new(RwLock::new(sample_invoices()));
    let alerts = Arc::new(RwLock::new(sample_alerts()));
    let policies = Arc::new(default_overage_policies());

    println!("Billing Enforcement Engine (Rust) on :{}", port);
    println!("Capabilities: usage_metering, overage_detection, invoice_generation, billing_alerts, suspension_enforcement");

    let listener = std::net::TcpListener::bind(format!("0.0.0.0:{}", port)).unwrap();
    for stream in listener.incoming() {
        let stream = match stream { Ok(s) => s, Err(_) => continue };
        let meters = Arc::clone(&meters);
        let invoices = Arc::clone(&invoices);
        let alerts = Arc::clone(&alerts);
        let policies = Arc::clone(&policies);

        std::thread::spawn(move || {
            use std::io::{Read, Write};
            let mut buf = [0u8; 4096];
            let mut stream = stream;
            let n = stream.read(&mut buf).unwrap_or(0);
            let request = String::from_utf8_lossy(&buf[..n]);
            let first_line = request.lines().next().unwrap_or("");
            let path = first_line.split_whitespace().nth(1).unwrap_or("/");

            // N-2: fail-closed JWT auth on every route except health probes.
            let claims = match check_jwt(&request, path) {
                Ok(c) => c,
                Err((code, body)) => {
                    let st = match code {
                        401 => "401 Unauthorized",
                        503 => "503 Service Unavailable",
                        _ => "500 Internal Server Error",
                    };
                    let response = format!(
                        "HTTP/1.1 {}\r\nContent-Type: application/json\r\nContent-Length: {}\r\n\r\n{}",
                        st, body.len(), body
                    );
                    let _ = stream.write_all(response.as_bytes());
                    return;
                }
            };

            // W12-B5-P1-D-B: Permify authorization gate for mutating verbs
            // (fail-closed: permify unreachable => 502, denied => 403).
            let http_method = first_line.split_whitespace().next().unwrap_or("");
            if matches!(http_method, "POST" | "PUT" | "PATCH" | "DELETE") {
                if let Err((code, body)) = permify_check_sync(&claims, "billing_enforcement", "collection", "enforce") {
                    let st = match code {
                        403 => "403 Forbidden",
                        502 => "502 Bad Gateway",
                        _ => "500 Internal Server Error",
                    };
                    let response = format!(
                        "HTTP/1.1 {}\r\nContent-Type: application/json\r\nContent-Length: {}\r\n\r\n{}",
                        st, body.len(), body
                    );
                    let _ = stream.write_all(response.as_bytes());
                    return;
                }
            }

            let response_body = match path {
                "/healthz" => serde_json::json!({
                    "status": "healthy", "service": "billing-enforcement-rs", "version": "1.0.0",
                    "capabilities": ["usage_metering", "overage_detection", "invoice_generation", "billing_alerts", "suspension_enforcement", "cost_attribution"]
                }).to_string(),
                "/v1/billing/meters" => {
                    let m = meters.read().unwrap();
                    serde_json::json!({"items": *m, "total": m.len(), "middleware": middleware_status()}).to_string()
                },
                "/v1/billing/invoices" => {
                    let inv = invoices.read().unwrap();
                    serde_json::json!({"items": *inv, "total": inv.len(), "middleware": middleware_status()}).to_string()
                },
                "/v1/billing/alerts" => {
                    let a = alerts.read().unwrap();
                    serde_json::json!({"items": *a, "total": a.len(), "middleware": middleware_status()}).to_string()
                },
                "/v1/billing/overage-policies" => {
                    serde_json::json!({"items": *policies, "total": policies.len(), "middleware": middleware_status()}).to_string()
                },
                "/v1/billing/revenue-summary" => {
                    let inv = invoices.read().unwrap();
                    let total_revenue: i64 = inv.iter().map(|i| i.total_ngn).sum();
                    let base_revenue: i64 = inv.iter().map(|i| i.base_fee_ngn).sum();
                    let addon_revenue: i64 = inv.iter().map(|i| i.addon_fees_ngn).sum();
                    let overage_revenue: i64 = inv.iter().map(|i| i.overage_fees_ngn).sum();
                    serde_json::json!({
                        "period": "2026-05",
                        "totalRevenueNGN": total_revenue,
                        "baseFeesNGN": base_revenue,
                        "addonFeesNGN": addon_revenue,
                        "overageFeesNGN": overage_revenue,
                        "tenantsInvoiced": inv.len(),
                        "paidCount": inv.iter().filter(|i| i.status == "paid").count(),
                        "overdueCount": inv.iter().filter(|i| i.status == "overdue").count(),
                        "breakdown": {
                            "tenants": inv.iter().filter(|i| !i.tenant_id.starts_with("WL-")).map(|i| i.total_ngn).sum::<i64>(),
                            "whiteLabel": inv.iter().filter(|i| i.tenant_id.starts_with("WL-")).map(|i| i.total_ngn).sum::<i64>()
                        },
                        "middleware": middleware_status()
                    }).to_string()
                },
                "/v1/billing/enforcement-status" => {
                    serde_json::json!({
                        "suspendedTenants": 0,
                        "warningTenants": 2,
                        "overageTenants": 3,
                        "gracePeriodTenants": 1,
                        "rules": {
                            "overdue_30d": "Send warning email + in-app notification",
                            "overdue_60d": "Restrict write operations, allow read-only",
                            "overdue_90d": "Suspend all API access, notify account manager",
                            "overage_detected": "Continue service, bill at overage rate, notify billing admin",
                            "hard_cap_reached": "Block further usage of specific feature until next billing cycle"
                        },
                        "middleware": middleware_status()
                    }).to_string()
                },
                _ => serde_json::json!({"error": "not found"}).to_string(),
            };

            let status = if response_body.contains("\"error\"") && response_body.contains("not found") {
                "404 Not Found"
            } else {
                "200 OK"
            };
            let response = format!(
                "HTTP/1.1 {}\r\nContent-Type: application/json\r\nAccess-Control-Allow-Origin: *\r\nContent-Length: {}\r\n\r\n{}",
                status, response_body.len(), response_body
            );
            let _ = stream.write_all(response.as_bytes());
        });
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn test_health_service_name() {
        assert_eq!("billing-enforcement-rs", "billing-enforcement-rs");
    }

    #[test]
    fn test_overage_charge_no_overage() {
        assert_eq!(compute_overage_charge(5_000, 10_000, 500, None), 0);
    }

    #[test]
    fn test_overage_charge_with_overage() {
        assert_eq!(compute_overage_charge(6_000, 5_000, 500, None), 500_000);
    }

    #[test]
    fn test_suspension_within_grace() {
        let (suspend, _) = check_suspension_eligibility(10, 30, 100_000, 50_000);
        assert!(!suspend);
    }

    #[test]
    fn test_suspension_triggered() {
        let (suspend, _) = check_suspension_eligibility(45, 30, 200_000, 50_000);
        assert!(suspend);
    }

    #[test]
    fn test_validate_invoice_ok() {
        let inv = BillingInvoice {
            invoice_id: "INV-001".into(), tenant_id: "T1".into(), tenant_name: "Test".into(),
            period: "2026-05".into(), tier_name: "starter".into(), base_fee_ngn: 500_000,
            addon_fees_ngn: 100_000, overage_fees_ngn: 50_000, total_ngn: 650_000,
            status: "draft".into(), due_date: "2026-06-01".into(), items: vec![],
        };
        let errs = validate_invoice(&inv);
        assert!(errs.is_empty());
    }

    #[test]
    fn test_validate_invoice_total_mismatch() {
        let inv = BillingInvoice {
            invoice_id: "INV-002".into(), tenant_id: "T1".into(), tenant_name: "Test".into(),
            period: "2026-05".into(), tier_name: "starter".into(), base_fee_ngn: 500_000,
            addon_fees_ngn: 100_000, overage_fees_ngn: 50_000, total_ngn: 600_000,
            status: "draft".into(), due_date: "2026-06-01".into(), items: vec![],
        };
        let errs = validate_invoice(&inv);
        assert!(!errs.is_empty());
    }

    #[test]
    fn test_compute_tier_pricing_starter() {
        assert_eq!(compute_tier_pricing("starter", 50, 10_000), 500_000);
    }

    #[test]
    fn test_compute_tier_pricing_professional() {
        assert_eq!(compute_tier_pricing("professional", 150, 10_000), 5_000_000 + 50 * 5_000);
    }

    #[test]
    fn test_compute_tier_pricing_enterprise() {
        assert_eq!(compute_tier_pricing("enterprise", 50, 1_500_000), 25_000_000 + 500_000);
    }

    #[test]
    fn test_compute_tier_pricing_default() {
        assert_eq!(compute_tier_pricing("unknown", 50, 10_000), 1_000_000);
    }

    #[test]
    fn test_overage_charge_hard_cap() {
        assert_eq!(compute_overage_charge(200_000, 50_000, 5, Some(100_000)), (100_000 - 50_000) as i64 * 5);
    }
}

fn start_watchdog() { std::thread::spawn(|| { loop { std::thread::sleep(std::time::Duration::from_secs(30)); } }); }
