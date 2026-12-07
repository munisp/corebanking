# Runbook: Database Corruption

**Scenario**: PostgreSQL data corruption detected (checksum failures, `pg_controldata` errors, application-level data anomalies).

**Impact**: Tier-0 and tier-1 services may read corrupt data or fail to start.

**RTO Target**: 60 min (tier-1)  
**RPO Target**: 5 min (via PITR to last clean backup + WAL)  
**Recovery Method**: Point-in-Time Recovery (PITR)

---

## 1. Detection & Isolation (0–5 min)

1. Confirm corruption via multiple signals:
   - PostgreSQL logs: `ERROR: invalid page in block`
   - Application errors: `checksum mismatch`, `data inconsistency`
   - `pg_controldata` reports: `Database cluster state: in production` with errors

2. **Isolate the instance immediately** to prevent corrupt data from propagating:
   ```bash
   kubectl scale deployment <affected-service> --replicas=0 -n production
   ```

3. Page DBAs and platform on-call.

---

## 2. Identify Clean Recovery Point (5–15 min)

1. List available base backups:
   ```bash
   ls -lt /var/backups/54bank/pg_basebackup/ | head -10
   ```

2. Check backup verification reports:
   ```bash
   cat /var/reports/dr/verify_*.json | jq -r '. | select(.overall_status=="PASS")'
   ```

3. Identify the latest **verified** backup before corruption timestamp.

4. Check WAL archive continuity from backup time to corruption time:
   ```bash
   ls /var/backups/54bank/wal/ | grep -E '^0[0-9A-F]{24}' | sort | tail -20
   ```

5. Choose recovery target:
   - **Recommended**: 5 minutes before first corruption log entry
   - Command: `--target-time "2024-12-01T14:25:00Z"`

---

## 3. Perform PITR Restore (15–50 min)

1. Run the PITR restore script:
   ```bash
   infrastructure/new/scripts/dr/pg-pitr-restore.sh \
     --backup-label base_20241201_000000 \
     --target-time "2024-12-01T14:25:00Z" \
     --data-dir /var/lib/postgresql/16/main \
     --force
   ```

2. Monitor recovery progress:
   ```bash
   tail -f /var/log/postgresql/postgresql-16-main.log
   ```
   Look for: `redo done at`, `database system is ready to accept connections`

3. If recovery completes but data looks inconsistent, repeat with an earlier target time.

---

## 4. Post-Restore Verification (50–55 min)

1. Verify database is not in recovery mode:
   ```bash
   psql -U postgres -c "SELECT pg_is_in_recovery();"
   ```
   Expected: `f`

2. Run data integrity checks:
   ```bash
   psql -U postgres -d banking54 -c "SELECT COUNT(*) FROM accounts;"
   psql -U postgres -d banking54 -c "SELECT COUNT(*) FROM transactions WHERE created_at > '2024-12-01T14:00:00Z';"
   ```

3. Verify TigerBeetle ledger consistency:
   ```bash
   ./tigerbeetle client --cluster-id=0 --addresses=tigerbeetle:3001 status
   ```

---

## 5. Service Restart (55–60 min)

1. Restart services in dependency order:
   ```bash
   infrastructure/new/scripts/dr/service-failover-order.sh --namespace production
   ```

2. Run tier-0 smoke tests:
   ```bash
   CLUSTER_BASE_URL=https://api.54bank.ng pytest tests/smoke/test_core_payments_smoke.py -v
   ```

---

## 6. Post-Incident

1. Preserve corrupt data directory for forensic analysis:
   ```bash
   mv /var/lib/postgresql/16/main.corrupt /forensics/pg-corrupt-$(date +%s)
   ```

2. Document root cause in incident tracker.

3. Run `backup-verify.sh` to ensure backup chain integrity.

4. Update PITR target retention if corruption was caused by a long-running bad query.
