# Document 12: Operations & Incident Response Runbook
**Version:** 2.2 | **Status:** Draft | **Date:** 2026-08-30 — Redis/Asynq procedures replaced: both were removed from the system (sessions → `live_sessions`, migration 036; task queue → `jobqueue_tasks`, migration 037) but this runbook still instructed on-call to debug them. §12.3.1 repurposed from "Redis Primary Failure" to the task queue's own stall modes; §12.3.3/§12.3.4 rewritten against the real schema; §12.2.3's reference to `scripts/fup_rollback.go` replaced with a working procedure (that script does not exist). §12.3.2 (Patroni) unchanged and still valid — the Docker topology it describes is still present alongside the native Windows install.
**Document ID:** OPS
**Traces From:** [IDD](08_IDD_Infrastructure_Design.md) → [SAD](03_SAD_System_Architecture.md)
**Traces To:** —

---

## 12.1 On-Call Escalation Matrix

| Level | Role | Contact | Response SLA |
|---|---|---|---|
| L1 | NOC Engineer (on-call) | PagerDuty primary rotation | 5 minutes |
| L2 | Senior NOC / Network Lead | PagerDuty escalation | 15 minutes |
| L3 | Platform Engineering | Direct call / Slack `#oncall-eng` | 30 minutes |
| L4 | Engineering Lead | Direct call | 60 minutes (severity 1 only) |

### Incident Severity Definitions

| Severity | Definition | Example |
|---|---|---|
| S1 | Full platform outage; all subscribers disconnected | PostgreSQL primary down; AAA service down |
| S2 | Partial outage; subset of subscribers affected | NAS connectivity loss, FUP CoA failing |
| S3 | Degraded performance; no subscriber impact | High RADIUS latency; task queue depth growing |
| S4 | Minor issue; logged but no immediate action | Single webhook HMAC failure, one failed invoice PDF |

---

## 12.2 Routine Operational Procedures

### 12.2.1 Manually Disconnect a Subscriber (PoD)

Use when a subscriber must be force-disconnected (abuse, non-payment override, testing).

```bash
# Via API (preferred — audited)
curl -X POST https://api.yourdomain.com/api/v1/sessions/{session_id}/disconnect \
  -H "Authorization: Bearer {NOC_JWT_TOKEN}"
# Returns 202 Accepted; PoD is asynchronous

# Verify task was enqueued
psql -d isp_bss_oss -c "SELECT id, task_type, status, run_after FROM jobqueue_tasks
                         WHERE queue = 'network_commands' AND status = 'pending'
                         ORDER BY id DESC LIMIT 5;"
```

If the task fails, it retries with backoff and lands in the dead-letter state
(`status = 'dead'`) once retries are exhausted:

```bash
# Dead-letter depth for this queue
psql -d isp_bss_oss -c "SELECT count(*) FROM jobqueue_tasks
                         WHERE queue = 'network_commands' AND status = 'dead';"

# Inspect the failed tasks themselves
psql -d isp_bss_oss -c "SELECT id, task_type, retry_count, last_error, created_at
                         FROM jobqueue_tasks
                         WHERE queue = 'network_commands' AND status = 'dead'
                         ORDER BY id DESC LIMIT 20;"
```

To retry a dead task, set it back to `pending` and release any stale lease — a
worker picks it up on the next dequeue:

```bash
psql -d isp_bss_oss -c "UPDATE jobqueue_tasks
                           SET status = 'pending', retry_count = 0, run_after = now(),
                               locked_by = NULL, lease_expires_at = NULL
                         WHERE id = {TASK_ID};"
```

### 12.2.2 Manually Apply / Remove FUP Throttle

Use when FUP was incorrectly applied or needs to be manually enforced.

```bash
# Apply FUP throttle
curl -X POST https://api.yourdomain.com/api/v1/sessions/{session_id}/fup-override \
  -H "Authorization: Bearer {NOC_JWT_TOKEN}" \
  -H "Content-Type: application/json" \
  -d '{"action": "apply"}'

# Remove FUP throttle (restore full speed)
curl -X POST https://api.yourdomain.com/api/v1/sessions/{session_id}/fup-override \
  -H "Authorization: Bearer {NOC_JWT_TOKEN}" \
  -H "Content-Type: application/json" \
  -d '{"action": "remove"}'
```

### 12.2.3 Emergency FUP Policy Rollback Across All Live Sessions

Use when a plan configuration error has incorrectly triggered FUP throttling across a subscriber cohort.

> **No bulk rollback tool exists.** There is no single command for this — the
> procedure below is a loop over the same audited per-session endpoint
> § 12.2.2 uses. Do not clear `subscribers.fup_active` directly in SQL: that
> changes the flag without sending any CoA, so the NAS keeps enforcing the
> throttle it was last told about and the database then disagrees with the
> live network.

```bash
# Step 1: Count and list the affected live sessions
psql -d isp_bss_oss -c "SELECT count(*) FROM live_sessions WHERE fup_throttled;"

psql -d isp_bss_oss -At -F ' ' -c \
  "SELECT l.session_id, l.nas_ip
     FROM live_sessions l
     JOIN subscribers s ON s.id = l.subscriber_id
    WHERE l.fup_throttled AND s.plan_id = {PLAN_ID};" > /tmp/fup_sessions.txt

# Step 2: Remove the throttle per session (audited, and each enqueues its own
# restoring CoA). Paced deliberately — a few hundred at once floods the
# network_commands queue and the NAS with simultaneous CoA-Requests.
# The NAS goes with the id: a session id is unique only per NAS, and one
# that two NASes have open is refused with 409 when the NAS is not named.
while read -r sid nas; do
  curl -fsS -X POST "https://api.yourdomain.com/api/v1/sessions/$sid/fup-override?nas_ip=$nas" \
    -H "Authorization: Bearer {NOC_JWT_TOKEN}" \
    -H "Content-Type: application/json" \
    -d '{"action": "remove"}' || echo "FAILED: $sid"
  sleep 0.2
done < /tmp/fup_sessions.txt

# Step 3: Confirm the queue drains rather than backing up or dead-lettering
psql -d isp_bss_oss -c "SELECT status, count(*) FROM jobqueue_tasks
                         WHERE queue = 'network_commands' GROUP BY status;"
```

### 12.2.4 Extend Grace Period for a Subscriber

```bash
# Requires billing_admin or isp_owner (the route's own gate), not any staff token.
curl -X PATCH https://api.yourdomain.com/api/v1/subscribers/{id} \
  -H "Authorization: Bearer {BILLING_OR_OWNER_JWT}" \
  -H "Content-Type: application/json" \
  -d '{"plan_expiry": "2026-02-15T23:59:59Z"}'
```

Confirm it actually applied — the response echoes the subscriber, so check
the field rather than trusting the 200:

```bash
curl -s ... | grep -o '"plan_expiry":"[^"]*"'
```

> This procedure was documented for some time before the endpoint supported
> it. `plan_expiry` was not among the fields the handler decoded, and unknown
> JSON fields were silently discarded — so the call returned 200 with the
> subscriber unchanged, and an operator following this runbook would believe
> a grace period had been extended for a customer who then got suspended on
> schedule anyway. The field is now supported, and the handler rejects
> unknown fields with a 400 rather than ignoring them, so a future
> divergence of this kind fails loudly instead of silently.

---

## 12.3 Infrastructure Incident Procedures

### 12.3.1 Background Task Queue Stalled

> Replaces this document's former "Redis Primary Failure" procedure. There is
> no Redis in this system: the task queue moved into PostgreSQL
> (`jobqueue_tasks`, migration 037) and live session state with it
> (`live_sessions`, migration 036). A datastore failure is now a PostgreSQL
> failure — § 12.3.2 — and this section covers the queue's own stall modes
> instead.

**Symptoms:** CoA/PoD requests accepted (202) but never take effect on the
NAS; dead-letter alert firing; `pending` depth climbing without draining.

**Response:**

1. Get the shape of the queue before changing anything:
   ```bash
   psql -d isp_bss_oss -c "SELECT queue, status, count(*) FROM jobqueue_tasks
                            GROUP BY queue, status ORDER BY queue, status;"
   ```

2. **`pending` climbing, nothing in `processing`** — no worker is consuming.
   The worker pool lives in the AAA service, so check it is actually running:
   ```powershell
   Get-Service ISPBSSAaaCore
   Get-Content "C:\Program Files\ISP BSS\logs\ISPBSSAaaCore.log" -Tail 50
   ```
   A healthy start logs `radiusd: task workers started`. If the service is
   stopped, `Start-Service ISPBSSAaaCore`.

3. **Rows stuck in `processing`** — a worker died mid-task. These recover on
   their own: the lease expires and the row returns to the pool, which is
   what `lease_expires_at` exists for. Confirm leases are actually expiring
   rather than being held by a live-but-wedged worker:
   ```bash
   psql -d isp_bss_oss -c "SELECT id, task_type, locked_by, lease_expires_at, now()
                            FROM jobqueue_tasks WHERE status = 'processing'
                            ORDER BY lease_expires_at LIMIT 20;"
   ```
   Only intervene if `lease_expires_at` is well in the past *and* the row has
   not been reclaimed — that indicates the reclaim path itself is stuck, which
   is an L3 escalation, not something to fix by hand-editing rows.

4. **Rows in `dead`** — retries were exhausted. Read `last_error` before
   retrying anything; a CoA that dead-lettered because the NAS is unreachable
   will simply dead-letter again. Retry procedure is in § 12.2.1.

**Escalate to L3 if:** the pool is running and leases are expiring, but
`pending` still does not drain — that points at the dequeue path rather than
at any individual task.

### 12.3.2 PostgreSQL Primary Failure

**Symptoms:** API 500 errors; Grafana `pg_up` = 0.

**This procedure assumes `docker-compose.pg-ha.yml` is deployed (IDD §8.2a,
NFR-AVAIL-002).** A deployment running only the base `docker-compose.yml`
has one Postgres container with no automated failover at all — restart is
the only lever, and an unrecoverable primary there means restore-from-backup
(§12.4), not promotion. Confirm which topology is actually running
(`docker compose ps | grep postgres`; three `postgres_*` containers means
the overlay is applied) before assuming automation exists.

**With the pg-ha overlay — automated path (try first):**

Patroni promotes a synchronous standby automatically, typically within
`ttl` (30s, `config/postgres/patroni.yml`) of the primary becoming
unreachable — no operator action needed for the promotion itself.

1. Confirm a promotion already happened rather than assuming one is needed:
   ```bash
   curl -s bss_postgres_standby_1:8008/primary   # 200 = this node is now primary
   curl -s bss_postgres_standby_2:8008/primary
   ```
2. If a standby has already been promoted, the applications need no DSN
   change — `DB_DSN` already lists all three hosts with
   `target_session_attrs=read-write` (IDD §8.2a), so `pgx` finds the new
   primary on its own for any *new* connection. Watch for a burst of
   `db_connection_retry_total` / `nas_...` — actually watch
   `radius_auth_duration_seconds` and API error rate — as pooled
   connections still pointed at the old primary hit SQLSTATE `25006` and
   get recycled; this should self-resolve within one pool cycle, not
   require a restart.
3. If self-resolution is not visible within a few minutes, restart the
   application containers to force a clean pool:
   ```bash
   docker compose -f docker-compose.yml -f docker-compose.pg-ha.yml \
     up -d --force-recreate aaa_core_daemon api_service
   ```
4. Once the failed node recovers, Patroni rejoins it as a standby
   automatically (`use_pg_rewind: true`) — no manual `pg_basebackup` needed
   in the common case.

**Escalate to manual promotion if:** Patroni has not promoted anything
within 2 minutes (check `docker logs bss_postgres_primary` and
`bss_postgres_standby_1/2` for etcd connectivity — a lost etcd quorum, not
just a lost primary, is the failure mode that leaves Patroni unable to act).

**Manual fallback (automation itself is degraded, or no HA overlay is
deployed with a replica you provisioned by hand):**

```bash
# On the healthiest standby
docker exec bss_postgres_standby_1 patroni ctl -c /etc/patroni/patroni.yml \
  failover --candidate postgres_standby_1 --force
# or, if Patroni itself is unreachable, the raw promotion it would have run:
docker exec bss_postgres_standby_1 psql -U postgres -c "SELECT pg_promote();"
```

Update `DB_DSN` only if the manual `pg_promote()` path was used (Patroni's
own failover does not require a DSN change — see step 2 above).

**RPO/RTO:** RPO ≈ 0 in the common case (`synchronous_mode: true`), degrading
to seconds of possible loss if the synchronous standby was already
unreachable before the primary failed (`synchronous_mode_strict: false` —
IDD §8.2a explains why that trade-off is deliberate: a single dead standby
must not stall every write on an otherwise-healthy primary). Target RTO: under
1 minute for the automated Patroni path; 15 minutes for the manual fallback,
unchanged from before this section existed.

### 12.3.3 Dead-Letter Queue Non-Empty

**Symptoms:** PagerDuty alert `dead_letter_queue_non_empty`; Grafana `dead_letter_queue_depth` > 0.

**Response:**

1. Identify the dead tasks and, crucially, *why* they died — `last_error`
   carries the failure the final retry hit:
   ```bash
   psql -d isp_bss_oss -c "SELECT id, task_type, retry_count, last_error, created_at
                            FROM jobqueue_tasks
                            WHERE queue = 'network_commands' AND status = 'dead'
                            ORDER BY id DESC LIMIT 20;"
   ```
2. Read `last_error` before retrying anything. The common causes divide
   cleanly: a NAS that is unreachable (timeouts) versus a request the NAS
   actively refused (NAK) — the first is worth retrying once the device is
   back, the second will fail identically no matter how many times it runs.
3. **If the NAS is reachable**, return the tasks to the pool:
   ```bash
   psql -d isp_bss_oss -c "UPDATE jobqueue_tasks
                              SET status = 'pending', retry_count = 0, run_after = now(),
                                  locked_by = NULL, lease_expires_at = NULL
                            WHERE queue = 'network_commands' AND status = 'dead';"
   ```
4. **If the NAS is unreachable**, do not retry — escalate to the network team.
   Affected subscribers stay in their current state until the device recovers.
   Retrying against a down NAS just re-exhausts the retries and refills this
   queue.
5. Once the NAS recovers, run step 3.
6. For tasks that can never succeed (a subscriber since deleted, a session
   long gone), record why in the incident, then mark them completed so the
   alert clears and genuinely new failures stay visible:
   ```bash
   psql -d isp_bss_oss -c "UPDATE jobqueue_tasks SET status = 'completed', completed_at = now()
                            WHERE id IN ({TASK_IDS});"
   ```

### 12.3.4 High RADIUS Authentication Latency

**Symptoms:** Grafana `radius_auth_duration_seconds` p99 > 15 ms.

**Response:**

1. Check the subscriber auth cache hit rate. This cache is in-process
   (`internal/cache`, one map per running service — there is no external cache
   tier to check), so a collapsed hit rate means entries are being invalidated
   or expiring faster than they are reused:
   ```bash
   # Prometheus: radius_subscriber_cache_hits_total
   #             radius_subscriber_cache_misses_total
   # A miss rate climbing toward 100% sends every auth to PostgreSQL.
   ```
2. Check the RADIUS worker queue and whether anything is being shed:
   ```bash
   # radius_worker_queue_depth / radius_worker_queue_capacity
   #   Sustained utilisation above ~50% means the pool is not keeping up.
   #   Depth is the leading indicator — it rises before anything is dropped.
   #
   # radius_packets_dropped_total{listener="auth"|"acct"}
   #   Non-zero means the daemon is over capacity NOW and is shedding.
   #   This is deliberate (the NAS retransmits) but it is never normal.
   #
   # radius_verifier_cache_hit_total
   #   A hit rate collapsing toward zero means every authentication is
   #   paying bcrypt cost-12 (~280ms of CPU each). On a 2-vCPU host that
   #   caps throughput near 7 auths/sec regardless of queue tuning — see
   #   step 5.
   ```

   **If drops are non-zero but the kernel counters in step 5 are clean**, the
   daemon is shedding load it genuinely cannot serve. That is capacity, not
   configuration: the fix is CPU or a warm verifier cache, not tuning.
3. Check PostgreSQL for slow queries — with the cache in-process, PostgreSQL
   is the only tier behind it, so a slow `GetSubscriberByUsername` shows up
   directly in auth latency:
   ```sql
   SELECT query, mean_exec_time, calls
   FROM pg_stat_statements
   ORDER BY mean_exec_time DESC
   LIMIT 10;
   ```
4. Confirm `idx_sub_auth (username, status)` is still being used by the auth
   lookup — this index is what holds NFR-PERF-001's 15 ms budget:
   ```sql
   EXPLAIN ANALYZE
   SELECT s.id FROM subscribers s JOIN plans p ON p.id = s.plan_id
    WHERE s.username = 'known_user';
   ```
   A sequential scan here is the finding; a restart will not fix it.

5. **Check for loss the application cannot see.** Packets discarded by the
   kernel never reach the daemon, so no Prometheus metric will ever show
   them. A dashboard that looks entirely healthy while subscribers cannot
   authenticate is this, and it is the most misleading state the system has.
   ```bash
   nstat -az | grep -i udp        # RcvbufErrors / InErrors: socket buffer overflow
   netstat -su                    # same, on hosts without nstat
   cat /proc/sys/net/netfilter/nf_conntrack_count \
       /proc/sys/net/netfilter/nf_conntrack_max
   dmesg | grep -i conntrack      # "table full, dropping packet"
   ```
   - **RcvbufErrors rising** — the socket receive buffer is too small for
     the burst. The daemon requests 4 MiB per listener but the kernel caps
     it at `net.core.rmem_max`; it logs the size it was actually granted at
     startup, so check that line before assuming the request took effect.
     `deploy/gcp/provision.sh` writes the sysctl.
   - **conntrack near max** — when that table fills the kernel drops *new
     flows host-wide*, including the SSH session you are diagnosing from.
     `deploy/gcp/docker-compose.gcp.yml` puts the daemon on host networking
     specifically so RADIUS creates no conntrack entries at all.

6. **After a restart, expect a cold verifier cache.** The daemon logs
   `verifier cache warmed` with a count at startup (migration 046). A count
   of zero after a restart means every reconnecting subscriber will pay full
   bcrypt — check that the persistent tier is reachable, because this is the
   difference between a recovery measured in seconds and one measured in
   tens of minutes.

`scripts/storm_test_radius.sh` runs all of the above as a single measured
cold-vs-warm comparison, and is the right way to establish a baseline for
this host *before* an incident rather than during one.

### 12.3.5 Monthly Partitions Exhausted

**Symptoms:** `DatabasePartitionCoverageLow` or `DatabasePartitionMissing` in
Alertmanager; or, with no Prometheus, `db: partition coverage is nearly
exhausted` in the radiusd log. Once coverage reaches zero, writes fail with
`no partition of relation "subscriber_session_history" found for row`
(SQLSTATE 23514).

**What is actually broken:** `subscriber_session_history`,
`cgnat_allocations` and `flow_records` are RANGE partitioned by month with no
default partition, deliberately — a default partition would absorb every row
and quietly defeat the partitioning. A row whose timestamp falls outside every
partition is refused outright.

**Why this is worse than it looks:** authentication is unaffected.
Subscribers get online, the console works, nothing in the customer-facing
system degrades. What stops is the *recording*: session history, CGNAT
port-block allocations and NetFlow flow records. The first person to notice is
whoever has to answer a lawful-interception request for a period with no data
in it. Those rows cannot be reconstructed afterwards.

**Response:**

1. Confirm the coverage, as the database owner:
   ```sql
   SELECT p.relname AS parent,
          max((regexp_match(pg_get_expr(c.relpartbound, c.oid),
                            'TO \(''([^'']+)''\)'))[1]::timestamptz) AS covered_until
     FROM pg_class p
     JOIN pg_inherits i ON i.inhparent = p.oid
     JOIN pg_class c ON c.oid = i.inhrelid
    WHERE p.relkind = 'p'
    GROUP BY p.relname;
   ```
2. Provision immediately, **connected as `postgres`**. Idempotent and safe to
   run at any time. Derived from the catalogue rather than naming the three
   tables, because an older instance may not have all of them — the
   hand-written version errors on the first one that does not exist and then
   provisions nothing:
   ```sql
   DO $$
   DECLARE r RECORD;
   BEGIN
     FOR r IN SELECT p.relname FROM pg_class p
                JOIN pg_partitioned_table pt ON pt.partrelid = p.oid
                JOIN pg_namespace n ON n.oid = p.relnamespace AND n.nspname = 'public'
               WHERE pt.partstrat = 'r' ORDER BY p.relname
     LOOP
       PERFORM create_monthly_partitions(r.relname, 3);
       RAISE NOTICE 'provisioned %', r.relname;
     END LOOP;
   END $$;
   ```
   Writes resume as soon as this commits. Nothing needs restarting.

   As `postgres`, not as the application role: `bss_app` does not own the
   partitioned parents and has no CREATE on `public`, so on any instance
   predating migration 076 this fails with "permission denied for schema
   public". Confirmed against a real installation, where
   `has_schema_privilege('bss_app','public','CREATE')` is false.
3. Then find out why the automatic roll-forward did not do it. radiusd runs a
   pass at start and every 24 hours (`internal/db.PartitionScanner`), so
   coverage only falls if that is failing:
   - `radiusd: partition roll-forward started` missing from the log — the
     service is not running, or is an older build that predates migration 076.
   - `could not provision monthly partitions ... permission denied for
     function` — migration 076 has not been applied to this database.
     Re-run migrations as the owner.
   - `permission denied for schema public` — the function exists but is
     `SECURITY INVOKER`. The application connects as `bss_app`, which does not
     own the partitioned parents and cannot create a partition on its own.
     Migration 076 is what makes it `SECURITY DEFINER`; check it was not
     reverted by a later hand-edit.

**Do not** add a default partition as a workaround. It would stop the errors
and start silently mixing every future month into one unpartitioned heap,
which is unrecoverable without a full rewrite of the table.

**Retention is a separate question and is not automated.** Nothing drops old
partitions, so these tables grow without bound. That is deliberate — dropping
a partition destroys CGNAT and session evidence, and the retention period is a
licence and DPDP question rather than an engineering one. When that period is
decided, dropping the partitions below it is the cheap part.

---

---

## 12.4 Backup & Restore Procedures

### Taking a backup

```powershell
# Nightly, unattended. Registers a scheduled task running as SYSTEM;
# keeps the newest 14 complete backups and prunes the rest.
.\scripts\windows\schedule_backup.ps1 -OutRoot E:\isp-backups

# Or once, by hand.
.\scripts\windows\backup.ps1 -OutRoot E:\isp-backups
```

**A database dump on its own is not a backup of this system.** KYC (Aadhaar,
PAN) is encrypted in `kyc_verifications`, and the keys that open it are a JSON
file on disk under `<config>\keys`, written by `bootstrap.exe`. `pg_dump`
cannot see it. A database-only backup restores cleanly, reports success, and
leaves every KYC value permanently unreadable — with no error at restore time
and none afterwards, until somebody opens a subscriber record, possibly during
the audit or the lawful-interception request that is the reason KYC is
retained at all. `backup.ps1` captures the database, the key store and
`app.env` together for that reason, and refuses to write a backup if the key
store is missing or empty.

The backup folder therefore holds live encryption keys and credentials. It is
exactly as sensitive as the database.

`backup.ps1` connects as `postgres`, not as the role in `DB_DSN`. `bss_app`
cannot read `lea_audit_log` or `goose_db_version` (migration 019), and
`pg_dump` stops with "permission denied for table" on the first table it
cannot read. A backup taken as the application role is not a partial backup;
it is no backup.

### Restoring, and proving a backup is one

```powershell
# Restores into a scratch database and checks it, without touching the
# live installation. Run this after the FIRST backup, and after any
# change to the schema, the key store or the backup job.
.\scripts\windows\verify_restore.ps1 -BackupDir E:\isp-backups\isp-bss-20261124-023000
```

It checks four things, and the fourth is the one that fails on a
database-only backup: the dump restores; row counts match the manifest; the
schema is at the migration version the application expects; and KYC decrypts
using the backed-up key store.

A real restore onto the live database:

```powershell
# 1. Stop both services. They are Windows services, not containers.
Stop-Service aaa_core_daemon, api_service

# 2. Restore. --clean --if-exists so a half-populated database does not
#    merge with the dump.
& 'C:\Program Files\ISP BSS\pgsql\bin\pg_restore.exe' `
    -h 127.0.0.1 -p 5432 -U postgres -d isp_bss_oss `
    --clean --if-exists --jobs=4 E:\isp-backups\isp-bss-20261124-023000\database.dump

# 3. Put the key store back, or KYC stays unreadable.
Copy-Item E:\isp-backups\isp-bss-20261124-023000\keys 'C:\ProgramData\ISP BSS\config\keys' -Recurse -Force

# 4. Start the services and check what the manifest said should be there.
Start-Service aaa_core_daemon, api_service
```

### Point-in-time recovery

Nightly dumps put the recovery point at the last backup: up to 24 hours of
recharges, payments and session records. Continuous WAL archiving moves it to
the last committed transaction, and lets a restore stop at a chosen instant
— "the state at 14:05, just before the bad import".

**It is off until you turn it on:**

```powershell
# Elevated. Put the archive on a different disk from the database.
.\scripts\windows\enable_wal_archiving.ps1 -ArchiveRoot E:\isp-wal
```

That writes the config, restarts PostgreSQL, forces a WAL switch and checks the
segment actually lands before reporting success. Then base backups on a
schedule, because **WAL replays on top of a base backup and restores nothing on
its own**:

```powershell
.\scripts\windows\basebackup.ps1 -ArchiveRoot E:\isp-wal -KeepLast 2
```

`basebackup.ps1` also prunes the archive, and it prunes against the *oldest
base backup it is keeping* rather than by age. "Delete WAL older than 30 days"
is the rule that quietly deletes the segment a 31-day-old base backup needs,
and nothing reports it until the restore.

#### Restoring to an instant

Onto a scratch cluster first, never over the live one. Everything below was
executed before it was written down.

```powershell
# 1. A copy of a base backup to recover into.
Copy-Item E:\isp-wal\base\base-20261127-020000 D:\restore-probe -Recurse
Remove-Item D:\restore-probe\postmaster.pid -ErrorAction SilentlyContinue

# 2. Tell it where the WAL is and when to stop.
#
#    The backslashes below are DOUBLED, and that is not a typo.
#    postgresql.conf processes escapes inside a single-quoted value, so a
#    backslash followed by digits is read as an OCTAL escape and silently
#    becomes a different character. A path containing \475 became "=" during
#    the rehearsal and the archiver failed twelve times against a directory
#    that does not exist — reported as "The system cannot find the file
#    specified", which reads like a missing segment.
#
#    Forward slashes are not the way out: `copy` is a cmd builtin and will not
#    READ a forward-slash path, though it will happily write to one. That
#    asymmetry makes archiving look correct while restoring fails.
Add-Content D:\restore-probe\postgresql.conf @'
port = 55999
archive_mode = off
restore_command = 'copy "E:\\isp-wal\\wal\\%f" "%p"'
recovery_target_time = '2026-11-27 14:05:00+05:30'
recovery_target_action = 'promote'
'@

# 3. recovery.signal is what makes this a recovery rather than a normal start.
New-Item -ItemType File D:\restore-probe\recovery.signal | Out-Null

# 4. Start it and watch the log, not the exit code.
& 'C:\Program Files\ISP BSS\pgsql\bin\pg_ctl.exe' -D D:\restore-probe -l D:\restore-probe\recover.log start
Get-Content D:\restore-probe\recover.log -Wait -Tail 20
```

What a working recovery looks like in that log:

```
LOG:  starting point-in-time recovery to 2026-11-27 14:05:00+05:30
LOG:  restored log file "000000010000000000000003" from archive
LOG:  recovery stopping before commit of transaction 755, time ...
LOG:  archive recovery complete
```

`recovery stopping before commit` is the line that matters: it means the target
was reached. Its absence, with
`FATAL: recovery ended before configured recovery target was reached`, means
the archive is missing segments — in practice a broken `restore_command`
path, not a lost segment.

Then check what came back, which is the only thing that settles it:

```sql
-- A row you know was committed before the target must be present; one
-- committed after it must not.
SELECT max(created_at) FROM wallet_ledgers;
```

#### What this does not cover

`recovery_target_action = 'promote'` ends recovery and opens the cluster for
writes on a new timeline. That is right for a scratch probe. Promoting a
restore into production is a separate decision: the old timeline's WAL is
still in the archive, and a second restore to a different instant has to pick
the timeline explicitly with `recovery_target_timeline`.

#### Rehearse it

Executed end to end on a throwaway cluster on 2026-11-27: a row committed
after the base backup and before the chosen instant came back, and a row
committed two seconds after that instant did not. Both Windows traps above
were found that way and not by reading the documentation.

Rehearse it again after any change to the archive location, the PostgreSQL
version, or the backup schedule. A recovery procedure nobody has run is a
hypothesis.

### Live Session State — Nothing to Restore

There is no separate cache tier to restore. Live session state is the
`live_sessions` table (migration 036) inside the same PostgreSQL the restore
above covers, so it comes back with the database.

It also does not *need* restoring to be correct. The table is a read surface
for the health endpoint and the portal's usage panel, not the accounting
record of truth — that is `subscriber_session_history`. A session open in
history whose row is missing gets it back from its next
Accounting-Interim-Update (every 5 minutes; `radius_live_sessions_restored_total`
counts them), and a stale row is reclaimed by the staleness sweeper after
`SessionTTL` (30 minutes). After a restore, expect the portal to briefly
report subscribers as offline who are in fact online; it self-corrects on the
next accounting round without operator action. (Until 2026-11-29 nothing
rebuilt a row: only an Accounting-Start wrote one, and a subscriber whose
row was lost stayed offline on every screen until they reconnected.)

---

## 12.5 Scheduled Maintenance Checklist (Monthly)

```
□ Review and rotate RADIUS shared secrets on all NAS devices
□ Verify the PII re-encryption job completed successfully (check encryption_keys table)
□ Review dead-letter queue archive — any recurring failures indicate code or infra issues
□ Test PostgreSQL replica promotion procedure in staging
□ Confirm TLS certificate expiry dates (auto-renewal should trigger 30d before expiry)
□ Review Prometheus alert firing history — tune thresholds if noisy
□ Run database VACUUM ANALYZE on high-write tables
□ Rotate JWT signing secret (coordinate with all API consumers)
□ Confirm completed task rows are being reaped (jobqueue_tasks retention_until);
  investigate rather than hand-delete if the table is growing without bound
□ Confirm monthly partition coverage is still three months ahead
  (db_partition_months_ahead, or the query in §12.3.5). radiusd rolls this
  forward daily, so this is a check that the automation is alive, not a task
  to perform — but it is the one item on this list whose failure is invisible
  until a regulator asks for data that was never recorded
```

---

## 12.6 Key Dashboard URLs

| Dashboard | URL |
|---|---|
| RADIUS Performance | `https://grafana.internal/d/radius` |
| Network Commands (CoA/PoD) | `https://grafana.internal/d/network_cmds` |
| Billing & Wallet | `https://grafana.internal/d/billing` |
| Infrastructure Health | `https://grafana.internal/d/infra` |
| Task Queue Depths | `https://grafana.internal/d/jobqueue` |
