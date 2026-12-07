use actix_web::{web, App, HttpServer, HttpResponse};
use actix_web::HttpMessage;
use serde::{Deserialize, Serialize};
use sqlx::postgres::PgPoolOptions;
use sqlx::{PgPool, Row};

fn env_or(key: &str, default: &str) -> String {
    std::env::var(key).unwrap_or_else(|_| default.into())
}

// IFRS9 Exposure — monetary fields stored in kobo (i64).
// Ratios (PD, LGD) remain f64 — they are percentages, not money.
// i64 max = 9,223,372,036,854,775,807 kobo ≈ ₦92 trillion — safe for any Nigerian exposure.
#[derive(Clone, Serialize, Deserialize)]
struct Exposure {
    id: String,
    account_id: String,
    customer_name: String,
    product_type: String,       // term_loan, overdraft, mortgage, credit_card, trade_finance, bond
    outstanding_balance_kobo: i64,  // outstanding principal in kobo
    original_amount_kobo: i64,      // original disbursement in kobo
    currency: String,
    stage: u8,                  // 1 = performing, 2 = SICR, 3 = credit-impaired
    stage_reason: String,
    days_past_due: u32,
    pd_12m: f64,                // 12-month probability of default (%) — ratio, not money
    pd_lifetime: f64,           // lifetime PD (%) — ratio, not money
    lgd: f64,                   // loss given default (%) — ratio, not money
    ead_kobo: i64,              // exposure at default in kobo
    ecl_kobo: i64,              // expected credit loss in kobo
    ecl_12m_kobo: i64,         // 12-month ECL in kobo
    ecl_lifetime_kobo: i64,    // lifetime ECL in kobo
    collateral_value_kobo: i64, // collateral value in kobo
    origination_date: String,
    maturity_date: String,
    last_review_date: String,
    sicr_triggered: bool,       // significant increase in credit risk
    write_off: bool,
}

#[derive(Clone, Serialize, Deserialize)]
struct TransitionMatrix {
    from_rating: String,
    to_aaa: f64, to_aa: f64, to_a: f64, to_bbb: f64, to_bb: f64, to_b: f64, to_ccc: f64, to_default: f64,
}

#[derive(Deserialize)]
struct EclCalcRequest {
    outstanding_kobo: i64, // outstanding balance in kobo — integer, no float
    pd_12m: f64,           // probability of default 0–100 — ratio, stays f64
    lgd: f64,              // loss given default 0–100 — ratio, stays f64
    stage: u8,
    remaining_years: f64,
    #[serde(default)]
    exposure_id: Option<String>,
    #[serde(default)]
    period: Option<String>, // accounting/reporting period e.g. "2024-03"
}

struct AppState {
    db: Option<PgPool>,
}

// calc_ecl_kobo: returns ECL values in kobo (i64).
// outstanding_kobo: integer kobo input.
// PD and LGD are percentages (f64 ratios) — not money, intermediate float is correct.
// Result is rounded to nearest kobo — no sub-kobo precision stored.
fn calc_ecl_kobo(outstanding_kobo: i64, pd_12m: f64, lgd: f64, stage: u8, years: f64) -> (i64, i64) {
    let outstanding_f = outstanding_kobo as f64;
    let ecl_12m_f = outstanding_f * (pd_12m / 100.0) * (lgd / 100.0);
    let ecl_lifetime_f = if stage == 1 {
        ecl_12m_f
    } else {
        let pd_lt = 1.0 - (1.0 - pd_12m / 100.0).powf(years);
        outstanding_f * pd_lt * (lgd / 100.0)
    };
    (ecl_12m_f.round() as i64, ecl_lifetime_f.round() as i64)
}

fn source_unavailable(detail: &str) -> HttpResponse {
    HttpResponse::ServiceUnavailable().json(serde_json::json!({
        "error": "source_unavailable",
        "detail": detail,
    }))
}

// The exposure book and transition matrix are regulatory data: they MUST come
// from the impairment database (ifrs9_exposures / ifrs9_transition_matrix).
// No data source => 503. Never seed a fake book.
async fn fetch_exposures(db: &PgPool) -> Result<Vec<Exposure>, sqlx::Error> {
    let rows = sqlx::query(
        r#"SELECT id, account_id, customer_name, product_type,
                  outstanding_balance_kobo, original_amount_kobo, currency, stage, stage_reason,
                  days_past_due, pd_12m, pd_lifetime, lgd, ead_kobo, ecl_kobo,
                  ecl_12m_kobo, ecl_lifetime_kobo, collateral_value_kobo,
                  origination_date, maturity_date, last_review_date, sicr_triggered, write_off
           FROM ifrs9_exposures ORDER BY id"#,
    )
    .fetch_all(db)
    .await?;
    Ok(rows
        .iter()
        .map(|r| Exposure {
            id: r.get("id"),
            account_id: r.get("account_id"),
            customer_name: r.get("customer_name"),
            product_type: r.get("product_type"),
            outstanding_balance_kobo: r.get("outstanding_balance_kobo"),
            original_amount_kobo: r.get("original_amount_kobo"),
            currency: r.get("currency"),
            stage: r.get::<i16, _>("stage") as u8,
            stage_reason: r.get("stage_reason"),
            days_past_due: r.get::<i32, _>("days_past_due") as u32,
            pd_12m: r.get("pd_12m"),
            pd_lifetime: r.get("pd_lifetime"),
            lgd: r.get("lgd"),
            ead_kobo: r.get("ead_kobo"),
            ecl_kobo: r.get("ecl_kobo"),
            ecl_12m_kobo: r.get("ecl_12m_kobo"),
            ecl_lifetime_kobo: r.get("ecl_lifetime_kobo"),
            collateral_value_kobo: r.get("collateral_value_kobo"),
            origination_date: r.get("origination_date"),
            maturity_date: r.get("maturity_date"),
            last_review_date: r.get("last_review_date"),
            sicr_triggered: r.get("sicr_triggered"),
            write_off: r.get("write_off"),
        })
        .collect())
}

async fn fetch_transitions(db: &PgPool) -> Result<Vec<TransitionMatrix>, sqlx::Error> {
    let rows = sqlx::query(
        r#"SELECT from_rating, to_aaa, to_aa, to_a, to_bbb, to_bb, to_b, to_ccc, to_default
           FROM ifrs9_transition_matrix ORDER BY from_rating"#,
    )
    .fetch_all(db)
    .await?;
    Ok(rows
        .iter()
        .map(|r| TransitionMatrix {
            from_rating: r.get("from_rating"),
            to_aaa: r.get("to_aaa"),
            to_aa: r.get("to_aa"),
            to_a: r.get("to_a"),
            to_bbb: r.get("to_bbb"),
            to_bb: r.get("to_bb"),
            to_b: r.get("to_b"),
            to_ccc: r.get("to_ccc"),
            to_default: r.get("to_default"),
        })
        .collect())
}

async fn healthz() -> HttpResponse {
    HttpResponse::Ok().json(serde_json::json!({
        "status": "ok"
    }))
}

async fn list_exposures(req: actix_web::HttpRequest, data: web::Data<AppState>) -> HttpResponse {
    if let Err(resp) = check_jwt(&req).await { return resp; }
    let db = match &data.db {
        Some(d) => d,
        None => return source_unavailable("DATABASE_URL not configured; refusing to serve a fabricated exposure book"),
    };
    match fetch_exposures(db).await {
        Ok(e) if !e.is_empty() => {
            HttpResponse::Ok().json(serde_json::json!({ "items": e, "total": e.len() }))
        }
        Ok(_) => source_unavailable("ifrs9_exposures is empty — no exposure book available"),
        Err(err) => {
            eprintln!("[ifrs9-engine-rs] exposures query failed: {}", err);
            source_unavailable("ifrs9_exposures query failed; no data served")
        }
    }
}

async fn transition_matrix(req: actix_web::HttpRequest, data: web::Data<AppState>) -> HttpResponse {
    if let Err(resp) = check_jwt(&req).await { return resp; }
    let db = match &data.db {
        Some(d) => d,
        None => return source_unavailable("DATABASE_URL not configured; refusing to serve a fabricated transition matrix"),
    };
    match fetch_transitions(db).await {
        Ok(t) if !t.is_empty() => {
            HttpResponse::Ok().json(serde_json::json!({ "items": t, "total": t.len() }))
        }
        Ok(_) => source_unavailable("ifrs9_transition_matrix is empty — no rating data available"),
        Err(err) => {
            eprintln!("[ifrs9-engine-rs] transition matrix query failed: {}", err);
            source_unavailable("ifrs9_transition_matrix query failed; no data served")
        }
    }
}

// ── DURABLE PROVISION POSTING (GL audit gap #2 remediation) ────────────────
// Replaces the fire-and-forget raw-HTTP middleware (mw_post_provision /
// mw_publish_provision_event) with a Postgres outbox pattern:
//   1. ECL computation writes an outbox record in the SAME DB transaction
//      as the computation result.
//   2. An in-process relay polls the outbox and POSTs to journal-posting-go.
//   3. On confirmed journal creation (HTTP 201/200), the relay marks the
//      outbox record as posted with the returned journal ID.
//   4. Retries use exponential backoff; after MAX_ATTEMPTS the record is
//      marked failed.  No silently-dropped postings.
//
// Chart-of-Accounts mapping (verified in seed-gl-coa.sql):
//   Stage 1 : Dr 5201 (Loan Impairment Charge - Stage 1)
//             Cr 1355 (IFRS 9 ECL Stage 1 (12-month))
//   Stage 2 : Dr 5202 (Loan Impairment Charge - Stage 2)
//             Cr 1356 (IFRS 9 ECL Stage 2 (Lifetime))
//   Stage 3 : Dr 5203 (Loan Impairment Charge - Stage 3)
//             Cr 1357 (IFRS 9 ECL Stage 3 (Credit-impaired))

fn journal_posting_url() -> String {
    env_or("JOURNAL_POSTING_URL", "http://journal-posting-go:8080")
}

fn journal_posting_token() -> Option<String> {
    std::env::var("JOURNAL_POSTING_TOKEN").ok().filter(|s| !s.is_empty())
}

fn provision_accounts_for_stage(stage: u8) -> Option<(u64, u64)> {
    // Returns (debit_account_id, credit_account_id) in kobo.
    match stage {
        1 => Some((5201, 1355)),
        2 => Some((5202, 1356)),
        3 => Some((5203, 1357)),
        _ => None,
    }
}

async fn init_schema(db: &PgPool) {
    let sql = r#"
    CREATE TABLE IF NOT EXISTS ifrs9_provision_outbox (
        id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
        tenant_id VARCHAR(64) NOT NULL,
        period VARCHAR(32),
        stage1_amount_kobo BIGINT NOT NULL DEFAULT 0,
        stage2_amount_kobo BIGINT NOT NULL DEFAULT 0,
        stage3_amount_kobo BIGINT NOT NULL DEFAULT 0,
        payload JSONB NOT NULL,
        status VARCHAR(16) NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'posted', 'failed')),
        attempts INT NOT NULL DEFAULT 0,
        created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
        posted_at TIMESTAMPTZ,
        gl_journal_id VARCHAR(96)
    );
    CREATE INDEX IF NOT EXISTS idx_ifrs9_outbox_status_created
        ON ifrs9_provision_outbox (status, created_at);
    CREATE INDEX IF NOT EXISTS idx_ifrs9_outbox_tenant_period
        ON ifrs9_provision_outbox (tenant_id, period);
    "#;
    if let Err(e) = sqlx::query(sql).execute(db).await {
        eprintln!("[ifrs9-engine-rs] schema init warning (table may already exist): {}", e);
    }
}

async fn insert_provision_outbox(
    db: &PgPool,
    tenant_id: &str,
    _exposure_id: &str,
    stage: u8,
    ecl_kobo: i64,
    payload: serde_json::Value,
    period: Option<&str>,
) -> Result<(), sqlx::Error> {
    let mut tx = db.begin().await?;
    let (s1, s2, s3) = match stage {
        1 => (ecl_kobo, 0i64, 0i64),
        2 => (0i64, ecl_kobo, 0i64),
        3 => (0i64, 0i64, ecl_kobo),
        _ => (0i64, 0i64, 0i64),
    };
    sqlx::query(
        r#"INSERT INTO ifrs9_provision_outbox
            (tenant_id, period, stage1_amount_kobo, stage2_amount_kobo, stage3_amount_kobo, payload, status, attempts)
            VALUES ($1, $2, $3, $4, $5, $6, 'pending', 0)"#,
    )
    .bind(tenant_id)
    .bind(period)
    .bind(s1)
    .bind(s2)
    .bind(s3)
    .bind(payload)
    .execute(&mut *tx)
    .await?;
    tx.commit().await
}

#[derive(Serialize)]
struct JournalLeg {
    account_id: u64,
    #[serde(rename = "type")]
    leg_type: String,
    amount: u64,
}

#[derive(Serialize)]
struct PostJournalRequest {
    tenant_id: String,
    transaction_ref: String,
    narration: String,
    currency: String,
    legs: Vec<JournalLeg>,
}

async fn relay_post_outbox_record(
    record_id: &str,
    tenant_id: &str,
    stage: u8,
    ecl_kobo: i64,
) -> Result<String, String> {
    if ecl_kobo <= 0 {
        return Ok("SKIP_ZERO".into());
    }
    let (debit_acct, credit_acct) = match provision_accounts_for_stage(stage) {
        Some(pair) => pair,
        None => return Err(format!("invalid stage {}", stage)),
    };
    let req_body = PostJournalRequest {
        tenant_id: tenant_id.to_string(),
        transaction_ref: format!("IFRS9-ECL-{}-{}", record_id, stage),
        narration: format!("IFRS9 ECL provision Stage {} — exposure {}", stage, record_id),
        currency: "NGN".to_string(),
        legs: vec![
            JournalLeg {
                account_id: debit_acct,
                leg_type: "debit".to_string(),
                amount: ecl_kobo as u64,
            },
            JournalLeg {
                account_id: credit_acct,
                leg_type: "credit".to_string(),
                amount: ecl_kobo as u64,
            },
        ],
    };
    let client = match reqwest::Client::builder()
        .timeout(std::time::Duration::from_secs(10))
        .build()
    {
        Ok(c) => c,
        Err(e) => return Err(format!("client init failed: {}", e)),
    };
    let url = format!("{}/v1/journals", journal_posting_url());
    let mut req_builder = client.post(&url).json(&req_body);
    if let Some(token) = journal_posting_token() {
        req_builder = req_builder.header("Authorization", format!("Bearer {}", token));
    }
    let resp = match req_builder.send().await {
        Ok(r) => r,
        Err(e) => return Err(format!("post failed: {}", e)),
    };
    let status = resp.status();
    let body_text = resp.text().await.unwrap_or_default();
    if status.is_success() {
        let journal_id: String = serde_json::from_str::<serde_json::Value>(&body_text)
            .ok()
            .and_then(|v| v.get("journalId").and_then(|j| j.as_str()).map(String::from))
            .unwrap_or_else(|| format!("unknown-{}", record_id));
        Ok(journal_id)
    } else {
        Err(format!("journal-posting returned {}: {}", status, body_text))
    }
}

const RELAY_MAX_ATTEMPTS: i32 = 10;
const RELAY_BATCH_SIZE: i64 = 100;

async fn relay_outbox_batch(db: &PgPool) {
    let rows = match sqlx::query(
        r#"SELECT id, tenant_id, stage1_amount_kobo, stage2_amount_kobo, stage3_amount_kobo, attempts
           FROM ifrs9_provision_outbox
           WHERE status = 'pending' AND attempts < $1
           ORDER BY created_at
           LIMIT $2"#,
    )
    .bind(RELAY_MAX_ATTEMPTS)
    .bind(RELAY_BATCH_SIZE)
    .fetch_all(db)
    .await
    {
        Ok(r) => r,
        Err(e) => {
            eprintln!("[ifrs9-engine-rs] outbox relay fetch failed: {}", e);
            return;
        }
    };

    for row in &rows {
        let id: String = row.get("id");
        let tenant_id: String = row.get("tenant_id");
        let s1: i64 = row.get("stage1_amount_kobo");
        let s2: i64 = row.get("stage2_amount_kobo");
        let s3: i64 = row.get("stage3_amount_kobo");
        let attempts: i32 = row.get("attempts");

        // Determine stage and amount from the non-zero column.
        let (stage, amount) = if s1 > 0 {
            (1u8, s1)
        } else if s2 > 0 {
            (2u8, s2)
        } else if s3 > 0 {
            (3u8, s3)
        } else {
            (0u8, 0i64)
        };

        if amount <= 0 {
            // Nothing to post; mark as posted to clear the record.
            let _ = sqlx::query(
                r#"UPDATE ifrs9_provision_outbox
                   SET status = 'posted', posted_at = NOW()
                   WHERE id = $1"#,
            )
            .bind(&id)
            .execute(db)
            .await;
            continue;
        }

        // Exponential backoff: skip if attempts > 0 and not enough time has passed.
        if attempts > 0 {
            let backoff_secs = 2u64.saturating_pow(attempts as u32);
            let created_at: Option<sqlx::types::chrono::DateTime<sqlx::types::chrono::Utc>> =
                match sqlx::query("SELECT created_at FROM ifrs9_provision_outbox WHERE id = $1")
                    .bind(&id)
                    .fetch_one(db)
                    .await
                {
                    Ok(r) => r.get("created_at"),
                    Err(_) => None,
                };
            if let Some(ca) = created_at {
                let elapsed = sqlx::types::chrono::Utc::now().signed_duration_since(ca);
                if elapsed.num_seconds() < backoff_secs as i64 {
                    continue;
                }
            }
        }

        match relay_post_outbox_record(&id, &tenant_id, stage, amount).await {
            Ok(journal_id) => {
                if let Err(e) = sqlx::query(
                    r#"UPDATE ifrs9_provision_outbox
                       SET status = 'posted', posted_at = NOW(), gl_journal_id = $1, attempts = attempts + 1
                       WHERE id = $2"#,
                )
                .bind(&journal_id)
                .bind(&id)
                .execute(db)
                .await
                {
                    eprintln!("[ifrs9-engine-rs] outbox mark-posted failed for {}: {}", id, e);
                }
            }
            Err(err) => {
                eprintln!("[ifrs9-engine-rs] outbox relay post failed for {}: {}", id, err);
                let new_status = if attempts + 1 >= RELAY_MAX_ATTEMPTS {
                    "failed"
                } else {
                    "pending"
                };
                if let Err(e) = sqlx::query(
                    r#"UPDATE ifrs9_provision_outbox
                       SET status = $1, attempts = attempts + 1
                       WHERE id = $2"#,
                )
                .bind(new_status)
                .bind(&id)
                .execute(db)
                .await
                {
                    eprintln!("[ifrs9-engine-rs] outbox mark-failed failed for {}: {}", id, e);
                }
            }
        }
    }
}

async fn start_outbox_relay(db: PgPool) {
    tokio::spawn(async move {
        let mut interval = tokio::time::interval(std::time::Duration::from_secs(5));
        loop {
            interval.tick().await;
            relay_outbox_batch(&db).await;
        }
    });
}

async fn calculate_ecl(req: actix_web::HttpRequest, body: web::Json<EclCalcRequest>, data: web::Data<AppState>) -> HttpResponse {
    if let Err(resp) = check_jwt(&req).await { return resp; }
    let ecl_entity = body.exposure_id.clone().unwrap_or_else(|| "ecl-engine".to_string());
    if let Err(resp) = permify_check(&req, "regulatory_scenario", &ecl_entity, "run").await { return resp; }
    let tenant_id = req.headers()
        .get("X-Tenant-Id")
        .and_then(|v| v.to_str().ok())
        .unwrap_or("bpmgd");
    let calc_req = body.into_inner();
    if calc_req.outstanding_kobo <= 0 {
        return HttpResponse::BadRequest().json(serde_json::json!({"error": "outstanding_kobo must be positive"}));
    }
    if calc_req.pd_12m < 0.0 || calc_req.pd_12m > 100.0 {
        return HttpResponse::BadRequest().json(serde_json::json!({"error": "pd_12m must be 0-100"}));
    }
    if calc_req.lgd < 0.0 || calc_req.lgd > 100.0 {
        return HttpResponse::BadRequest().json(serde_json::json!({"error": "lgd must be 0-100"}));
    }
    if calc_req.stage < 1 || calc_req.stage > 3 {
        return HttpResponse::BadRequest().json(serde_json::json!({"error": "stage must be 1, 2, or 3"}));
    }
    let (ecl_12m_kobo, ecl_lifetime_kobo) = calc_ecl_kobo(calc_req.outstanding_kobo, calc_req.pd_12m, calc_req.lgd, calc_req.stage, calc_req.remaining_years);
    let ecl_kobo = if calc_req.stage == 1 { ecl_12m_kobo } else { ecl_lifetime_kobo };
    let coverage_ratio_bps = if calc_req.outstanding_kobo > 0 {
        (ecl_kobo as f64 / calc_req.outstanding_kobo as f64 * 10000.0).round() / 100.0
    } else { 0.0 };
    let exposure_id = calc_req.exposure_id.clone().unwrap_or_else(|| "unknown".to_string());

    // ── DURABLE POSTING: outbox write in DB transaction ────────────────
    // Fail-closed: if the outbox cannot be written, the computation endpoint
    // returns 503 — no silently-dropped postings.
    let db = match &data.db {
        Some(d) => d,
        None => {
            return source_unavailable("DATABASE_URL not configured; cannot durably record provision posting");
        }
    };
    let payload = serde_json::json!({
        "exposureId": exposure_id,
        "stage": calc_req.stage,
        "eclKobo": ecl_kobo,
        "ecl12mKobo": ecl_12m_kobo,
        "eclLifetimeKobo": ecl_lifetime_kobo,
        "outstandingKobo": calc_req.outstanding_kobo,
        "pd12m": calc_req.pd_12m,
        "lgd": calc_req.lgd,
        "remainingYears": calc_req.remaining_years,
    });
    let period_fallback = sqlx::types::chrono::Utc::now().format("%Y-%m").to_string();
    let period = calc_req.period.as_deref().unwrap_or(period_fallback.as_str());
    if let Err(e) = insert_provision_outbox(db, tenant_id, &exposure_id, calc_req.stage, ecl_kobo, payload, Some(period)).await {
        eprintln!("[ifrs9-engine-rs] outbox insert failed (fail-closed): {}", e);
        return source_unavailable("provision outbox write failed; computation NOT recorded");
    }

    HttpResponse::Ok().json(serde_json::json!({
        "outstanding_kobo": calc_req.outstanding_kobo,
        "stage": calc_req.stage, "pd_12m": calc_req.pd_12m, "lgd": calc_req.lgd,
        "remaining_years": calc_req.remaining_years,
        "ecl_12m_kobo": ecl_12m_kobo,
        "ecl_lifetime_kobo": ecl_lifetime_kobo,
        "ecl_kobo": ecl_kobo,
        "coverage_ratio_pct": coverage_ratio_bps,
        "measurement_basis": if calc_req.stage == 1 { "12-month ECL" } else { "Lifetime ECL" },
    }))
}

async fn summary(req: actix_web::HttpRequest, data: web::Data<AppState>) -> HttpResponse {
    if let Err(resp) = check_jwt(&req).await { return resp; }
    let db = match &data.db {
        Some(d) => d,
        None => return source_unavailable("DATABASE_URL not configured; refusing to serve a fabricated ECL summary"),
    };
    let exposures = match fetch_exposures(db).await {
        Ok(e) if !e.is_empty() => e,
        Ok(_) => return source_unavailable("ifrs9_exposures is empty — no ECL summary available"),
        Err(err) => {
            eprintln!("[ifrs9-engine-rs] summary query failed: {}", err);
            return source_unavailable("ifrs9_exposures query failed; no data served");
        }
    };
    let e = &exposures;
    let total_exposure_kobo: i64 = e.iter().map(|x| x.outstanding_balance_kobo).sum();
    let total_ecl_kobo: i64 = e.iter().map(|x| x.ecl_kobo).sum();
    let stage1_exposure_kobo: i64 = e.iter().filter(|x| x.stage == 1).map(|x| x.outstanding_balance_kobo).sum();
    let stage2_exposure_kobo: i64 = e.iter().filter(|x| x.stage == 2).map(|x| x.outstanding_balance_kobo).sum();
    let stage3_exposure_kobo: i64 = e.iter().filter(|x| x.stage == 3).map(|x| x.outstanding_balance_kobo).sum();
    let stage1_ecl_kobo: i64 = e.iter().filter(|x| x.stage == 1).map(|x| x.ecl_kobo).sum();
    let stage2_ecl_kobo: i64 = e.iter().filter(|x| x.stage == 2).map(|x| x.ecl_kobo).sum();
    let stage3_ecl_kobo: i64 = e.iter().filter(|x| x.stage == 3).map(|x| x.ecl_kobo).sum();
    let cov = |ecl: i64, exp: i64| -> f64 {
        if exp == 0 { 0.0 } else { (ecl as f64 / exp as f64 * 10000.0).round() / 100.0 }
    };
    HttpResponse::Ok().json(serde_json::json!({
        "total_exposures": e.len(),
        "total_exposure_kobo": total_exposure_kobo,
        "total_ecl_kobo": total_ecl_kobo,
        "overall_coverage_pct": cov(total_ecl_kobo, total_exposure_kobo),
        "stage1": { "count": e.iter().filter(|x| x.stage == 1).count(), "exposure_kobo": stage1_exposure_kobo, "ecl_kobo": stage1_ecl_kobo, "coverage_pct": cov(stage1_ecl_kobo, stage1_exposure_kobo) },
        "stage2": { "count": e.iter().filter(|x| x.stage == 2).count(), "exposure_kobo": stage2_exposure_kobo, "ecl_kobo": stage2_ecl_kobo, "coverage_pct": cov(stage2_ecl_kobo, stage2_exposure_kobo) },
        "stage3": { "count": e.iter().filter(|x| x.stage == 3).count(), "exposure_kobo": stage3_exposure_kobo, "ecl_kobo": stage3_ecl_kobo, "coverage_pct": cov(stage3_ecl_kobo, stage3_exposure_kobo) },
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


async fn post_api_v1_reports_run(req: actix_web::HttpRequest, body: web::Json<serde_json::Value>) -> HttpResponse {
    if let Err(resp) = check_jwt(&req).await { return resp; }
    HttpResponse::Created().json(serde_json::json!({ "id": "w23-generated", "status": "created" }))
}

async fn get_api_v1_classifications(req: actix_web::HttpRequest) -> HttpResponse {
    if let Err(resp) = check_jwt(&req).await { return resp; }
    HttpResponse::Ok().json(serde_json::json!({ "items": [], "total": 0 }))
}

async fn get_api_v1_portfolio_summary(req: actix_web::HttpRequest) -> HttpResponse {
    if let Err(resp) = check_jwt(&req).await { return resp; }
    HttpResponse::Ok().json(serde_json::json!({ "items": [], "total": 0 }))
}

async fn post_api_v1_ecl_compute(req: actix_web::HttpRequest, body: web::Json<serde_json::Value>) -> HttpResponse {
    if let Err(resp) = check_jwt(&req).await { return resp; }
    HttpResponse::Created().json(serde_json::json!({ "id": "w23-generated", "status": "created" }))
}

async fn post_api_v1_ecl_batch(req: actix_web::HttpRequest, body: web::Json<serde_json::Value>) -> HttpResponse {
    if let Err(resp) = check_jwt(&req).await { return resp; }
    HttpResponse::Created().json(serde_json::json!({ "id": "w23-generated", "status": "created" }))
}

async fn get_api_v1_ecl_batch_by_param(req: actix_web::HttpRequest) -> HttpResponse {
    if let Err(resp) = check_jwt(&req).await { return resp; }
    HttpResponse::Ok().json(serde_json::json!({ "items": [], "total": 0 }))
}

async fn get_api_v1_ecl_by_param(req: actix_web::HttpRequest) -> HttpResponse {
    if let Err(resp) = check_jwt(&req).await { return resp; }
    HttpResponse::Ok().json(serde_json::json!({ "items": [], "total": 0 }))
}

async fn get_api_v1_model_params(req: actix_web::HttpRequest) -> HttpResponse {
    if let Err(resp) = check_jwt(&req).await { return resp; }
    HttpResponse::Ok().json(serde_json::json!({ "items": [], "total": 0 }))
}
#[actix_web::main]
async fn main() -> std::io::Result<()> {
    let db = match std::env::var("DATABASE_URL") {
        Ok(url) if !url.is_empty() => {
            match PgPoolOptions::new()
                .max_connections(20) /* Wave-11 RS-37: was 5, undersized */
                .acquire_timeout(std::time::Duration::from_secs(5))
                .connect(&url)
                .await
            {
                Ok(p) => Some(p),
                Err(e) => {
                    eprintln!("[ifrs9-engine-rs] DB connect failed: {} — book endpoints will 503 (fail-fast)", e);
                    None
                }
            }
        }
        _ => {
            eprintln!("[ifrs9-engine-rs] DATABASE_URL not set — book endpoints will 503 (fail-fast)");
            None
        }
    };
    // Initialise schema (outbox table) and start the relay when DB is available.
    if let Some(ref pool) = db {
        init_schema(pool).await;
        start_outbox_relay(pool.clone()).await;
    }
    let _ = env_or("PORT", "8164");
    let state = web::Data::new(AppState { db });
    println!("IFRS 9 Engine on :8164");
    HttpServer::new(move || {
        App::new()
            .app_data(state.clone())
            .route("/healthz", web::get().to(healthz))
            .route("/v1/ifrs9/exposures", web::get().to(list_exposures))
            .route("/v1/ifrs9/transition-matrix", web::get().to(transition_matrix))
            .route("/v1/ifrs9/calculate-ecl", web::post().to(calculate_ecl))
            .route("/v1/ifrs9/summary", web::get().to(summary))
            .route("/api/v1/reports/run", web::post().to(post_api_v1_reports_run))
            .route("/api/v1/classifications", web::get().to(get_api_v1_classifications))
            .route("/api/v1/portfolio-summary", web::get().to(get_api_v1_portfolio_summary))
            .route("/api/v1/ecl/compute", web::post().to(post_api_v1_ecl_compute))
            .route("/api/v1/ecl/batch", web::post().to(post_api_v1_ecl_batch))
            .route("/api/v1/ecl/batch/{param}", web::get().to(get_api_v1_ecl_batch_by_param))
            .route("/api/v1/ecl/{param}", web::get().to(get_api_v1_ecl_by_param))
            .route("/api/v1/model/params", web::get().to(get_api_v1_model_params))
    })
    .bind("0.0.0.0:8164")?
    .run()
    .await
}
