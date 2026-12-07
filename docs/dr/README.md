# 54Bank Disaster Recovery & Business Continuity

This directory contains step-by-step DR runbooks for the 54Bank core banking platform.
All procedures are aligned with CBN guidelines and the machine-readable policy defined
in `infrastructure/new/k8s/dr/dr-policy.yaml`.

## Quick Reference

| Scenario | RTO Target | RPO Target | Primary Runbook |
|----------|-----------|-----------|-----------------|
| Region loss (primary DC failure) | 30 min (tier-0) | 5 min | [region-loss.md](region-loss.md) |
| Database corruption | 60 min (tier-1) | 5 min | [db-corruption.md](db-corruption.md) |
| Kafka cluster loss | 15 min | 5 min | [kafka-loss.md](kafka-loss.md) |
| APISIX gateway loss | 5 min | 0 | [apisix-loss.md](apisix-loss.md) |

## Service Tiers

- **Tier-0 (Money Paths)**: `core-payments`, `core-deposits`, `ledger-gl`, `tigerbeetle`, `payments-hub-go`
  - RPO &le; 5 min, RTO &le; 30 min
  - Synchronous replication where possible
  - Manual approval required for failover

- **Tier-1 (Core Banking)**: `core-lending`, `core-cards`, `customer-management`, `kyc-aml-screening-py`, `auth-service`
  - RPO &le; 15 min, RTO &le; 60 min

- **Tier-2 (Operations)**: `eod-processor-go`, `batch-processing-py`, `analytics-engine-py`
  - RPO &le; 60 min, RTO &le; 4 h

- **Tier-3 (Support)**: `notification-service`, `channels-*`, `admin-service`
  - RPO &le; 4 h, RTO &le; 24 h

## DR Scripts

All scripts are located in `infrastructure/new/scripts/dr/`:

| Script | Purpose |
|--------|---------|
| `pg-basebackup-wal.sh` | Automated pg_basebackup + WAL archiving |
| `pg-pitr-restore.sh` | Point-in-time recovery procedure |
| `backup-verify.sh` | Nightly restore + checksum drill |
| `pg-replica-promote.sh` | Promote standby replica to primary |
| `service-failover-order.sh` | Ordered service restart by tier |
| `kafka-recovery.sh` | Kafka broker recovery & MM2 failover |
| `redis-recovery.sh` | Sentinel failover & RDB/AOF restore |
| `dr-drill-harness.sh` | Automated DR drill measurement |

## DR Site Topology

```
Lagos (Primary)                    Abuja (DR Standby)
├─ postgres-primary                ├─ postgres-standby (streaming repl)
├─ redis-master + 2 replicas       ├─ redis-sentinel (3 nodes)
├─ kafka (3 brokers)               ├─ kafka (3 brokers) + MM2
├─ tigerbeetle (3 replicas)        ├─ tigerbeetle (3 replicas)
├─ apisix + openappsec             ├─ apisix + openappsec
└─ 629 microservices               └─ 629 microservices (warm standby)
```

## Contact

- **On-call Platform**: `#platform-oncall`
- **DR Lead**: `#dr-coordination`
- **Business Continuity**: `#business-continuity`
- **Regulatory (CBN)**: compliance@54bank.ng
