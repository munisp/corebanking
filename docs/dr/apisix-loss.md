# Runbook: APISIX Gateway Loss

**Scenario**: APISIX API gateway failure (all pods crashed, configuration corruption, or upstream dependency cascade).

**Impact**: All external API traffic blocked; mobile app, web banking, partner APIs unreachable.

**RTO Target**: 5 min  
**RPO Target**: 0 (stateless gateway — configuration in etcd/ConfigMap)  
**Recovery Method**: DR gateway activation + DNS update

---

## 1. Detection (0–1 min)

1. Confirm APISIX failure:
   ```bash
   curl -sf http://apisix.lagos.54bank.local:9080/apisix/status || echo "DOWN"
   ```

2. Check Kubernetes:
   ```bash
   kubectl get pods -n production -l app=apisix
   kubectl logs -l app=apisix -n production --tail=50
   ```

3. Verify OpenAppSec (WAF) is also affected or still healthy:
   ```bash
   curl -sf http://openappsec.lagos.54bank.local:8080/health
   ```

---

## 2. Activate DR Gateway (1–3 min)

1. Verify DR APISIX is healthy:
   ```bash
   curl -sf http://apisix.abuja.54bank.local:9080/apisix/status
   ```

2. If DR APISIX is down, restart:
   ```bash
   kubectl rollout restart deployment apisix -n production --context=abuja
   ```

3. Sync latest route configuration:
   ```bash
   # If using GitOps / ConfigMap sync
   kubectl apply -f infrastructure/apisix-resources/routes/ --context=abuja
   ```

---

## 3. Update DNS / Load Balancer (3–4 min)

1. Update DNS A-record or GSLB:
   ```bash
   # Example with Route53 CLI
   aws route53 change-resource-record-sets \
     --hosted-zone-id ZXXXXXXXXXXXXX \
     --change-batch '{
       "Changes": [{
         "Action": "UPSERT",
         "ResourceRecordSet": {
           "Name": "api.54bank.ng",
           "Type": "A",
           "TTL": 60,
           "ResourceRecords": [{"Value": "10.2.1.10"}]
         }
       }]
     }'
   ```
   Where `10.2.1.10` is the Abuja APISIX ingress IP.

2. Or update cloud load balancer backend pool:
   ```bash
   # Example: remove Lagos backends, add Abuja backends
   gcloud compute backend-services update 54bank-api-bs \
     --global --backend-group=abuja-ig
   ```

---

## 4. Verify Traffic Flow (4–5 min)

1. Test external endpoint:
   ```bash
   curl -sf https://api.54bank.ng/healthz
   curl -sf https://api.54bank.ng/core-payments/health
   ```

2. Verify rate limiting is active:
   ```bash
   curl -I https://api.54bank.ng/core-payments/health
   # Check X-RateLimit-* headers
   ```

3. Check OpenAppSec is inspecting traffic:
   ```bash
   kubectl logs -l app=openappsec -n production --tail=20
   ```

---

## 5. Post-Incident

1. Preserve Lagos APISIX logs for root-cause analysis.

2. If configuration was corrupted, restore from Git:
   ```bash
   git checkout HEAD -- infrastructure/apisix-resources/
   ```

3. Verify TLS certificates are valid on DR gateway.

4. Document any routes that were added manually and not in Git.

5. Plan fail-back once Lagos APISIX is restored.
