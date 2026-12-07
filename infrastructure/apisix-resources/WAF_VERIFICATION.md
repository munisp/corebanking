# WAF Verification — wave-34

## OpenAppSec Integration Status

OpenAppSec is configured in `docker-compose.yml` as an in-path reverse proxy in
front of APISIX. The agent:
- Listens on host port `9080` (gateway edge)
- Forwards inspected traffic to `http://apisix:9080`
- Runs in `prevent` mode by default (`OPENAPPSEC_MODE=prevent`)
- Uses the policy at `config/openappsec/policy.json`

## Policy Coverage (config/openappsec/policy.json)

| Protection | Status | Notes |
|------------|--------|-------|
| WebAttacks practice | ENABLED | Covers SQLi, XSS, LFI, RCE, command injection |
| Snort practice | ENABLED | Signature-based intrusion detection |
| Mode | prevent | Blocks malicious requests |
| Triggers | log | Events logged to agent stdout |
| Asset coverage | 644 routes | All `http://apisix:9080/*` paths listed |

## Fail-Closed Topology

1. **Agent down**: host:9080 has no listener → edge fails closed.
2. **Agent up, APISIX down**: `depends_on` prevents proxy to dead upstream.
3. **Inspection errors**: policy mode is `prevent`; verify agent vendor docs for
timeout/error fallback (assumed fail-open at agent layer). BFF middleware
compensates for money paths.

## Verified Integration Points

- [x] docker-compose.yml: openappsec service present, no `profiles:` (starts by default)
- [x] config/openappsec/policy.json: mode=prevent, practices=[WebAttacks,Snort]
- [x] APISIX 9080 no longer published on host directly (only 9443/TLS and 9180/admin)
- [x] BFF gateway env references `OPENAPPSEC_URL: http://openappsec:8080`

## Residual Gaps

- TLS port 9443 still bypasses WAF (tracked for follow-up hardening).
- No custom rule for AI-copilot prompt-injection (mitigated by service-layer
  guardrails in wave-34).
