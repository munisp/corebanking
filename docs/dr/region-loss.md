# Runbook: Primary Region Loss (Lagos DC Failure)

**Scenario**: Complete loss of Lagos primary data center — power, network, or facility failure.

**Impact**: All tier-0 through tier-3 services unavailable.

**RTO Target**: 30 min (tier-0)  
**RPO Target**: 5 min  
**DR Site**: Abuja DC

---

## 1. Detection & Declaration (0–5 min)

1. Confirm failure via multiple monitoring channels:
   - Prometheus alerts: `PrimarySiteDown`
   - PagerDuty high-urgency page
   - Manual health check: `curl -sf https://k8s-api.lagos.54bank.local:6443/healthz`

2. Page the DR coordinator and platform on-call lead.

3. Declare DR event in `#dr-coordination` with incident ID.

4. **Decision gate**: If primary is confirmed unreachable for >5 min, proceed to failover.
   Do NOT fail over if primary may recover within the RTO window.

---

## 2. Database Failover (5–15 min)

1. SSH or kubectl into Abuja DR management host.

2. Verify standby replication lag:
   ```bash
   psql -h postgres-standby.abuja.54bank.local -U postgres -c \
     "SELECT pg_wal_lsn_diff(pg_last_wal_receive_lsn(), pg_last_wal_replay_lsn());"
   ```
   Acceptable: &lt; 1 MB lag. If &gt; 10 MB, warn stakeholders of potential data loss.

3. Promote standby to primary:
   ```bash
   infrastructure/new/scripts/dr/pg-replica-promote.sh \
     --new-primary-host postgres-standby.abuja.54bank.local \
     --old-primary-host postgres-primary.lagos.54bank.local
   ```

4. Verify write capability:
   ```bash
   psql -h postgres-standby.abuja.54bank.local -U postgres -c \
     "CREATE TABLE _dr_test (id serial); INSERT INTO _dr_test DEFAULT VALUES;"
   ```

5. Update DNS / ConfigMaps:
   - Route `postgres.54bank.local` → `postgres-standby.abuja.54bank.local`
   - Patch K8s ConfigMap: `database-config` → `postgres-standby.abuja.54bank.local`

---

## 3. TigerBeetle Ledger Failover (15–20 min)

1. TigerBeetle uses Raft consensus — verify quorum in Abuja:
   ```bash
   kubectl get pods -n production -l app=tigerbeetle
   ```

2. If Abuja TigerBeetle replicas form a majority (&ge; 2 of 3), they auto-elect a new leader.

3. Verify leader:
   ```bash
   kubectl exec -it tigerbeetle-0 -n production -- \
     ./tigerbeetle client --cluster-id=0 --addresses=0.0.0.0:3001 status
   ```

4. Update application connection strings to Abuja TigerBeetle endpoints.

---

## 4. Kafka Failover (20–25 min)

1. Stop MirrorMaker2 on primary (if still running):
   ```bash
   kubectl delete deployment kafka-mirrormaker2 -n kafka 2>/dev/null || true
   ```

2. Activate DR Kafka as primary:
   ```bash
   infrastructure/new/scripts/dr/kafka-recovery.sh \
     --bootstrap-server kafka.abuja.54bank.local:9092 \
     --mode failover --mm2-cluster abuja
   ```

3. Reconfigure consumer groups to point to Abuja Kafka.

4. Verify topic replication:
   ```bash
   kafka-topics --bootstrap-server kafka.abuja.54bank.local:9092 --describe
   ```

---

## 5. Redis Failover (25–27 min)

1. Trigger Sentinel failover to Abuja:
   ```bash
   infrastructure/new/scripts/dr/redis-recovery.sh \
     --sentinels redis-sentinel-0.abuja:26379,redis-sentinel-1.abuja:26379,redis-sentinel-2.abuja:26379 \
     --mode failover
   ```

2. Verify new master:
   ```bash
   redis-cli -h redis-sentinel-0.abuja -p 26379 SENTINEL get-master-addr-by-name mymaster
   ```

---

## 6. Service Restart in Dependency Order (27–30 min)

1. Restart services respecting tier dependencies:
   ```bash
   infrastructure/new/scripts/dr/service-failover-order.sh --namespace production
   ```

2. Verify tier-0 endpoints:
   ```bash
   curl -sf https://api.54bank.ng/healthz
   curl -sf https://api.54bank.ng/core-payments/health
   curl -sf https://api.54bank.ng/ledger-gl/health
   ```

---

## 7. Post-Failover Verification (30–45 min)

1. Run smoke tests against Abuja:
   ```bash
   CLUSTER_BASE_URL=https://api.abuja.54bank.ng pytest tests/smoke/ -x
   ```

2. Notify business stakeholders and CBN via compliance@54bank.ng.

3. Begin root-cause analysis for Lagos failure.

4. Plan fail-back once Lagos is restored.

---

## Rollback

If primary recovers BEFORE service restart completes:
1. Abort promotion (if pg_promote() has not executed).
2. Reconfigure standby to resume replication.
3. Resume normal operations on Lagos.
