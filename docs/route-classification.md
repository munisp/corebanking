# Route Classification — Never-Called Routes (Wave 35-C)

Source data: \`uis dashboard\` alignment maps (\`orphans.json never_called\`, 5,476 routes).
Commit basis: wave-35 alignment program (W35-A..C; latest backend commit 5213ef2c).

## Summary

| Class | Count | Disposition |
|---|---|---|
| probe (healthz/readyz/livez/metrics) | 1,349 | Intentionally not frontend-called — consumed by Kubernetes probes and Prometheus |
| ops (internal admin/ops) | 170 | Intentionally internal — operator consoles, not customer frontends |
| codemod-crud (generated CRUD scaffolds) | 529 | Deprecate candidates — generated CRUD with no UI consumer; verify no table backing before removal (see note) |
| business | 3,428 | Sub-classified below |
| **total** | **5,476** | |

Business sub-classification (wave-14 A3 pass): UNWIRED 3,159 (92.2%), B2B 108, OPS 75, EVENT-DRIVEN 15, CALLED-IN-UI 71 (extraction false negatives — called via composed URLs).

W35-C recomputation (path-heuristic, excluding 9 infra-like paths mislabelled business such as /dapr/* and /kafka/*): UNWIRED 3,247, B2B 53, OPS 35, EVENT-DRIVEN 67. Deltas vs A3 are keyword-heuristic boundary differences; both agree the overwhelming majority is UNWIRED business surface.

## Why these routes are intentionally not frontend-called

- **probes** (1,349): liveness/readiness/metrics endpoints exist for orchestrators and monitoring only.
- **ops** (170): internal operator endpoints (reconciliation, batch, migrations) — deliberately absent from customer UIs.
- **codemod-crud** (529): wave-generated generic CRUD (\`/api/v1/service_configs\` pattern). **Recommendation: deprecate** where the service has no real table backing the resource; keep where the resource maps to a real PG table and is admin-usable.
- **B2B** (108): consumed by partner/API clients (open banking, webhooks, developer portal), not the bank's own frontends — **expose via open-banking API docs**.
- **EVENT-DRIVEN** (15): webhook/callback receivers invoked by external systems (payment rails, SMS/USSD aggregators) — never frontend-called by design.

## Genuinely UNWIRED business routes — by service (top 40 of 244)

| Service | Unwired | Example route | Recommendation |
|---|---|---|---|
| platform-server | 1553 | `/api/platform/auth/config` | wire into admin UI (tenant-admin) — largest unwired surface; prioritize /api/platform/auth|config|tenants |
| agricultural-service | 217 | `/api/v1/regulatory/cbn-sectors` | wire into admin UI |
| branch-manager-service | 59 | `/api/v1/staff` | wire into admin UI |
| internal-auditor-service | 55 | `/api/v1/plans/{plan_id}` | wire into admin UI |
| treasury-service | 54 | `/api/v1/liquidity/position` | wire into admin UI |
| risk-manager-service | 52 | `/api/v1/credit-risk` | wire into admin UI |
| chart-of-accounts-service | 44 | `/accounts/{id}/balance` | wire into admin UI |
| mortgage-service | 36 | `/api/v1/mortgages/applications` | wire into admin UI |
| erpnext-integration-service | 34 | `/api/v1/connections` | wire into admin UI |
| credit-service | 31 | `/v1/scores` | wire into admin UI |
| relationship-manager-service | 31 | `/api/v1/customers/{customer_id}` | wire into admin UI |
| merchant-service | 25 | `/api/v1/merchants/{merchant_id}/settlements/calculate` | wire into admin UI |
| fraud-service | 23 | `/api/v1/fraud/opensearch/reindex` | wire into admin UI |
| billing-service | 22 | `/dashboard/extended` | wire into admin UI |
| education-loan-service | 22 | `/applications/:id/underwrite` | wire into admin UI |
| account-service | 21 | `/balance-trend` | wire into admin UI |
| search-service | 19 | `/bootstrap` | wire into admin UI |
| ml-service | 18 | `/bootstrap` | wire into admin UI |
| gamification-service | 17 | `/gamification/points/award` | wire into admin UI |
| business-service | 16 | `/business/kyb/complete` | wire into admin UI |
| customer-engagement-py | 15 | `/v1/engagement/messages` | wire into admin UI |
| esusu-service | 15 | `/api/v1/esusu/groups/{id}/start` | wire into admin UI |
| security-service | 14 | `/api/v1/fraud/check` | wire into admin UI |
| connectivity-service | 13 | `/connectivity/image/optimize` | wire into admin UI |
| verification-service | 12 | `/countries` | wire into admin UI |
| mobile-bff | 11 | `/api/v1/accounts/:id/transactions` | wire into admin UI |
| nfiu-ctr-str-filing-py | 11 | `/api/intake/transaction-event` | wire into admin UI |
| credit-facility-go | 10 | `/v1/alerts` | wire into admin UI |
| escrow-go | 10 | `/v1/alerts` | wire into admin UI |
| fx-service | 10 | `/api/v1/fx/rates` | wire into admin UI |
| treasury-liquidity-py | 10 | `/v1/treasury/forecasts` | wire into admin UI |
| auth-service | 9 | `/validate` | wire into admin UI |
| chatbot-service | 9 | `/chatbot/chat` | wire into admin UI |
| dapr-sidecar-go | 9 | `/v1/alerts` | wire into admin UI |
| finance-service | 9 | `/api/v1/finance/invoices` | wire into admin UI |
| kafka-broker-go | 9 | `/v1/alerts` | wire into admin UI |
| kafka-schema-registry-go | 9 | `/v1/alerts` | wire into admin UI |
| kafka-streaming-go | 9 | `/v1/alerts` | wire into admin UI |
| notification-service | 9 | `/bootstrap` | wire into admin UI |
| platform-hardening-rs | 9 | `/v1/enhancement/21-test-coverage` | wire into admin UI |
| *204 other services* | 686 | — | triage per the same rules (wire into admin UI / open-banking docs / deprecate) |

## Policy

No mass deletion. Deprecation requires: (1) codemod-crud class, (2) no backing table in the service schema, (3) no gateway route reference, (4) a deprecation note in the service README for one release before removal.

Generated by W35-C; machine-readable source: /mnt/agents/output/work/w35c/checkpoint/.
