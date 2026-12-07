# 54Bank Core Banking — Services Index

## Marketplace Service (`marketplace-service-go`)

A general-purpose banking marketplace module for partner/merchant onboarding, product listings, order management, and settlement processing.

### Endpoints

| Method | Path | Description |
|--------|------|-------------|
| POST | `/v1/marketplace/partners` | Partner/merchant onboarding (KYC fields, status=pending) |
| GET | `/v1/marketplace/partners` | List partners (tenant-scoped, paginated) |
| POST | `/v1/marketplace/partners/{id}/approve` | Approve partner (maker-checker) |
| POST | `/v1/marketplace/listings` | Create listing (price in minor units, status=draft) |
| POST | `/v1/marketplace/listings/{id}/submit` | Submit listing for approval |
| POST | `/v1/marketplace/listings/{id}/approve` | Approve listing → status=live |
| POST | `/v1/marketplace/listings/{id}/suspend` | Suspend live listing |
| GET | `/v1/marketplace/listings` | Browse listings (filters: category, status=live default) |
| POST | `/v1/marketplace/orders` | Create order (Idempotency-Key required) |
| GET | `/v1/marketplace/orders/{id}` | Get order details |
| POST | `/v1/marketplace/orders/{id}/settle` | Settlement hook (creates payment instruction) |
| POST | `/v1/marketplace/orders/{id}/cancel` | Cancel pending order |
| POST | `/v1/marketplace/orders/{id}/review` | Buyer review (rating 1–5, one per order) |
| GET | `/v1/marketplace/settlements` | List settlement instructions (tenant-scoped) |

### Key Behaviors

- **Fail-closed**: Any PostgreSQL error on a request path returns HTTP 503 with a sanitized error body.
- **Tenant scoping**: Every route requires the `X-Tenant-ID` header (UUID). Missing header returns 400.
- **Idempotency**: `Idempotency-Key` header is required on order creation and settlement. Duplicate keys return the existing entity.
- **Money**: Stored as integer minor units (`BIGINT`) with a `CHAR(3)` currency code (e.g., `NGN`). Order totals are computed server-side from listing prices.
- **Commission engine**: On settlement, commission is computed from `marketplace_commission_rules` using partner override → category default → global default (500 bps = 5%).
- **Maker-checker**: Partner and listing approval endpoints reject requests where the approver is the creator.

### Health Probes

- `GET /healthz` — Service health
- `GET /readyz` — Readiness (includes DB connectivity check)
- `GET /livez` — Liveness
- `GET /metrics` — Prometheus-style metrics

### Configuration

Environment variables:
- `PORT` — HTTP port (default: 8150)
- `DATABASE_URL` — PostgreSQL connection string
- `DB_MAX_CONNS` — Max DB connections (default: 25)
- `DB_MIN_CONNS` — Min DB connections (default: 5)
- `REDIS_URL` — Redis address (optional)
- `CORS_ALLOWED_ORIGINS` — CORS allowlist
