# Runbook: Kafka Cluster Loss

**Scenario**: Complete loss of Kafka cluster (all 3 brokers down, unrecoverable disk corruption, or extended network partition).

**Impact**: Event-driven services stop processing; async payment flows halt; audit trail gaps.

**RTO Target**: 15 min  
**RPO Target**: 5 min (via MirrorMaker2 replication)  
**Recovery Method**: MirrorMaker2 failover to DR cluster

---

## 1. Detection (0–2 min)

1. Confirm Kafka outage:
   ```bash
   kafka-broker-api-versions --bootstrap-server kafka.lagos.54bank.local:9092
   ```
   Expected: connection timeout or empty broker list.

2. Check monitoring alerts:
   - `KafkaBrokerDown` (critical)
   - `KafkaUnderReplicatedPartitions` (critical)
   - Consumer lag spikes in Grafana

3. Verify this is not a transient network blip (&gt;2 min unavailability).

---

## 2. Assess MirrorMaker2 Status (2–5 min)

1. Check DR cluster health:
   ```bash
   kafka-broker-api-versions --bootstrap-server kafka.abuja.54bank.local:9092
   ```

2. Verify MM2 is replicating:
   ```bash
   kafka-consumer-groups --bootstrap-server kafka.abuja.54bank.local:9092 \
     --describe --group mirrormaker2-lagos-abuja
   ```
   Look for: low lag, all topics present.

3. If DR cluster is healthy, proceed to failover.

---

## 3. Stop Primary MirrorMaker2 (5–7 min)

1. Stop MM2 on primary (prevent split-brain if primary recovers):
   ```bash
   kubectl scale deployment kafka-mirrormaker2 --replicas=0 -n kafka 2>/dev/null || true
   ```

2. Verify MM2 is stopped:
   ```bash
   kubectl get pods -n kafka -l app=kafka-mirrormaker2
   ```

---

## 4. Promote DR Kafka (7–12 min)

1. Run Kafka failover script:
   ```bash
   infrastructure/new/scripts/dr/kafka-recovery.sh \
     --bootstrap-server kafka.abuja.54bank.local:9092 \
     --mode failover --mm2-cluster abuja
   ```

2. Verify all 54bank topics exist on DR:
   ```bash
   kafka-topics --bootstrap-server kafka.abuja.54bank.local:9092 --list | grep 54bank | wc -l
   ```
   Expected: matches topic count from primary.

3. Verify replication factor:
   ```bash
   kafka-topics --bootstrap-server kafka.abuja.54bank.local:9092 \
     --describe --topic 54bank.payments | grep "ReplicationFactor"
   ```
   Expected: 3 (or available broker count if DR has fewer brokers).

---

## 5. Reconfigure Consumers & Producers (12–15 min)

1. Update application ConfigMaps:
   ```bash
   kubectl patch configmap kafka-config -n production \
     -p '{"data":{"KAFKA_BOOTSTRAP_SERVERS":"kafka.abuja.54bank.local:9092"}}'
   ```

2. Rolling restart of all Kafka-dependent services:
   ```bash
   kubectl rollout restart deployment -l kafka-dependent=true -n production
   ```

3. Verify consumer groups are consuming from DR:
   ```bash
   kafka-consumer-groups --bootstrap-server kafka.abuja.54bank.local:9092 --list
   kafka-consumer-groups --bootstrap-server kafka.abuja.54bank.local:9092 \
     --describe --group payments-consumer
   ```

---

## 6. Post-Failover

1. Monitor for message duplication (MM2 may have delivered some messages twice).
   Implement idempotency checks in consumers if not already present.

2. Document any lost messages or lag gaps.

3. Plan fail-back once primary Kafka is restored:
   - Reverse MM2 direction (Abuja → Lagos)
   - Wait for lag to reach zero
   - Switch consumers back to Lagos
