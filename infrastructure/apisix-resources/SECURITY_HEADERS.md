# Centralized Security Headers (Wave-25)

## Overview

This directory contains a centralized APISIX `ApisixGlobalRule` that applies
strict security headers to **all** service responses in the `54link-dev`
namespace.  The rule replaces per-service security header middleware (e.g.
`securityHeadersMiddleware` in `security-gateway-go` / `security-hardening-go`)
with a single gateway-side canonical configuration.

## Files

| File | Purpose |
|------|---------|
| `global-security-headers.yaml` | `ApisixGlobalRule` manifest — applies `response-rewrite` plugin fleet-wide |
| `verify-security-headers.sh` | Verification script — confirms every route inherits the global rule |
| `apply-routes.sh` | Updated to apply global rules before routes |

## Headers Applied

The global rule sets the following headers on every response:

| Header | Value |
|--------|-------|
| `Content-Security-Policy` | `default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; font-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'self'; form-action 'self'` |
| `Strict-Transport-Security` | `max-age=31536000; includeSubDomains; preload` |
| `X-Frame-Options` | `DENY` |
| `X-Content-Type-Options` | `nosniff` |
| `Referrer-Policy` | `strict-origin-when-cross-origin` |
| `Permissions-Policy` | `accelerometer=(), camera=(), geolocation=(), gyroscope=(), magnetometer=(), microphone=(), payment=(), usb=()` |

## How It Works

APISIX `ApisixGlobalRule` applies its configured plugins to **every**
`ApisixRoute` in the same namespace that shares the same `ingressClassName`.
All 644 routes in `infrastructure/apisix-resources/routes/` use:

- `namespace: 54link-dev`
- `ingressClassName: apisix`

Therefore the `corebanking-security-headers` global rule automatically covers
the entire fleet without any per-route changes.

## Verification

Run the verification script to confirm every route inherits the rule:

```bash
./verify-security-headers.sh
```

Example output:

```
=== APISIX Global Security-Headers Verification ===
Namespace: 54link-dev
GlobalRule: corebanking-security-headers
Routes dir: /path/to/infrastructure/apisix-resources/routes
...
PASS: efass-generator-rs.yaml inherits global security-headers rule
...
==========================
Total routes checked: 644
Checks passed:        644
Checks failed:        0
All routes inherit the global security-headers rule.
```

## Deployment

Global rules are applied automatically by `apply-routes.sh` before individual
routes:

```bash
./apply-routes.sh
```

## Opt-Out

Routes should **not** opt out of the global security headers.  If a specific
route genuinely requires different header values, override the individual
header(s) in that route's `response-rewrite` plugin config rather than
disabling the plugin entirely.  The verification script flags any route that
sets `enable: false` on `response-rewrite` as a failure.
