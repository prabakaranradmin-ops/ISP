# Handoff — state of play

Rewritten 2026-08-16, after the Phase 4A/4B close-out. The previous version
was written on 2026-08-12 and every number in it had drifted — it claimed 22
migrations against an actual 34, 13/13 wiring against 20/20, and "2 known
lint findings" against 116. Re-derive rather than trust if this file is more
than a few sessions old: `go test ./...`, `check_wiring.sh`, `golangci-lint`
and `git log` are the truth, this file is a convenience.

---

## Where the project is

The Jaze-parity roadmap (CRD §1.11, adopted as BO-007) is functionally
complete at **98 of 99 FRs**, with FR-AAA-005 deferred by decision — every
other requirement is implemented. The ledger below is reconciled against the
SRS rather than carried forward.

Phases 1–4 are shipped and pushed. The last two commits closed it out:

| Commit | Delivered |
|---|---|
| `33bfd89` | Phase 4A — captive portal (FR-HSP-001), hotspot CoA enforcement (FR-HSP-003), document archival (FR-DOC-001), NAS management API, **RADIUS accounting repair** |
| `1016d7f` | Phase 4B — report export and scheduling (FR-RPT-002), subscriber portal contract parity (FR-MOB-002) |

**Read the accounting repair before trusting any usage number that predates
it.** `subscriber_session_history` was never written: nothing called
`StartSession`/`StopSession`, and the daemon bound only `:1812` while every
NAS sends accounting to `:1813`. FUP enforcement, CoA targeting, LEA lookups
and the portal's usage history were therefore all reading an empty table
while their own tests passed. Any historical usage data from before
`33bfd89` does not exist, and any conclusion drawn from its absence was
wrong for this reason rather than a business one.

### The FR ledger, reconciled 2026-08-16

**Re-derived 2026-11-23: the SRS holds 143 FRs, not 99.** 138 are
implemented; 5 are not, and all five are now closed out rather than left
reading as pending engineering:

| FR | Disposition (2026-11-23) |
|---|---|
| FR-NET-008 off-machine S3 copy | **Implemented.** `archive.S3Store` behind the existing seam — see below |
| FR-BIL-024 postpaid billing | **Not applicable**, by owner decision: the platform is prepaid by design and there are no postpaid customers |
| FR-AAA-005 CHAP | **Stays deferred**, by owner decision: CHAP needs a recoverable password, and every NAS in use speaks PAP or EAP |
| FR-CAT-005 OTT/IPTV/voice | **Out of scope for v1** — needs an aggregator/middleware contract and its API |
| FR-NET-007 OLT/ONU monitoring | **Out of scope for v1** — needs the deployed OLT vendor and model list; the FR-NET-006 SNMP poller is the seam |
| FR-BIL-025 GST e-invoice IRN | **Out of scope for v1** — needs a GSP/IRP account |

The three out-of-scope ones were left as code-shaped work for months when
each is really waiting on a contract, a vendor list or an account. Writing
them speculatively would produce an IPTV or IRN integration that is wrong in
ways no test here can detect and that looks finished, which is worse than an
honest gap. The "98 of 99" below was measured
on 2026-08-16 against a smaller SRS and has been wrong ever since the
Jaze-parity roadmap landed — 143 has been the count for at least 40 commits.

Measured rather than asserted: 131 of the 143 are cited by id somewhere in
Go, SQL or shell. Of the 12 that are not, seven are implemented and simply
never cited — `FR-CON-001`, `-002`, `-003`, `-004` and `-007` are the console
nav, the dashboard, the subscriber directory, the Sessions screen and the
lead pipeline, all of which you can look at, plus `FR-OBS-001`/`-002`. The
other five are deferred with a reason written into the SRS row itself:
`FR-BIL-024` postpaid billing ("the platform is prepaid by design"),
`FR-BIL-025` GST e-invoice IRN ("needs a GSP/IRP account"), `FR-CAT-005`
OTT/IPTV provisioning, `FR-NET-007` OLT/ONU monitoring ("every OLT make has
its own MIB") and `FR-NET-008` the S3 off-machine copy.

`e2e/screens.capture.ts` renders this table from the SRS at capture time
rather than keeping a second copy, which is what let the number drift this
far unnoticed.

The original 2026-08-16 reckoning, kept because its method is still the right
one:

**98 implemented, 1 deferred (FR-AAA-005), 0 outstanding.**

The SRS contains exactly 99 `FR-*` requirements. Count them with a word
boundary — `grep -oE 'FR-[A-Z]+-[0-9]{3}'` returns 108, because it matches
`FR-AVAIL-001` *inside* `NFR-AVAIL-001`. `grep -oE '\bFR-...'` gives 99, plus
11 genuine NFRs.

Cross-referencing those against every `FR-` citation in Go, SQL and shell —
expanding range notation like `FR-NAS-001..004`, which otherwise matches only
its first id — leaves three unreferenced:

| FR | Status |
|---|---|
| FR-OBS-001 (Prometheus `/metrics`) | Implemented, never cited by id |
| FR-OBS-002 (structured JSON logs, `correlation_id`) | Implemented, never cited by id |
| FR-OBS-005 (alert when RADIUS auth failure rate on any NAS exceeds 20% over 5 min) | Implemented in `internal/radius/authalert.go` |

**FR-AAA-005** (plain CHAP) is the only remaining item, and it is deferred by
decision rather than pending: it requires storing recoverable plaintext
passwords.

FR-OBS-005 needed a new metric before the rule could be expressed at all —
`radius_auth_accept_total` and `radius_auth_reject_total` are unlabelled, so
"on **any NAS**" was not computable from them. `radius_auth_outcome_total`
now carries a `nas` label, and every accept and reject in PAP, EAP and MAB
routes through `authAccepted`/`authRejected` so the labelled and unlabelled
counters cannot drift. Unidentified sources collapse into one `unregistered`
bucket, so a spoofed address cannot mint a series per packet.

Evaluation is in-process because this repository ships no Prometheus and no
Alertmanager; `deploy/prometheus/radius_alerts.yml` carries the same rule in
PromQL, and a test asserts the two thresholds agree. Alerts go to
`logAlerter` — see the open decision below about where they should really go.

Note that FR-AAA-003 was counted complete throughout while being
non-functional until `33bfd89`, so any historical figure overstated reality
by one.

---

## Current numbers (measured 2026-08-16)

| | |
|---|---|
| Go packages | 35 total; **24 have tests** |
| Wiring check | **33/33** components have a production caller (2026-11-21) |
| Migrations | **75** applied (`001`–`075`) |
| Browser tests | **182**, all passing with **0 skipped** (2026-11-23) — `e2e/staff.spec.ts`, `e2e/portal.spec.ts`, `e2e/console-logs-catalogue.spec.ts`, `e2e/accessibility.spec.ts`, `e2e/mobile-accessibility.spec.ts`. Needs `ARCHIVE_DIR` set, or the FR-DOC-003 archival test skips itself |
| Lint | **0** on default tags and **0** with `--build-tags=integration` (2026-11-23), from 155 and 116. `golangci-lint config verify` is the check that matters: `run` ignores an invalid config section silently, which is how the project's exclusions were dead for months |
| DB integration suite | ~700s in Docker, **1000-1500s on the bundled native cluster**; carry `-timeout 45m` |
| NFR-PERF-001 (RADIUS auth p99 ≤15ms) | **PASS at 13.224ms**, 5,000 req/s, 30s, 0 errors — `run_nfr_tests.sh`, 2026-08-16 |
| NFR-PERF-002 (API p99 ≤200ms) | **PASS**, 49.01ms at 500 VUs |
| NFR-BIZ-001 (unbilled query ≤60s @20k subs) | **PASS**, 12.2ms |
| NFR-SEC-002 (no plaintext PII) | **PASS** |
| NFR-DUR-002, NFR-SEC-003, NFR-PERF-004 (archival, portal rate-limit, report export) | Merged into the SRS 2026-08-16, all with real code/tests behind them. Report-export threshold (4.5s p99) is set at 2.5× a measured empirical baseline — collection report, worst of the three, ran p99 1.69s over 30 iterations against a seeded 20,000-subscriber/430k-invoice 120-month dataset |

**`run_nfr_tests.sh` and the demo stack cannot run at the same time on this
machine.** The demo stack is 11 containers (Postgres, a 3-node Redis Sentinel
cluster with two replicas, the API, radiusd, the reverse proxy, Gotenberg);
the NFR harness spins up its own isolated set. Sharing this host's 12 CPUs
between both turned a genuine 13ms p99 into a false 20ms failure on
2026-08-16 — the daemon's own histogram showed 99.4% of requests under 15ms
while the client measured a 20ms tail, and the rate sweep was non-monotonic
(1,000 req/s scored worse than 3,000 req/s), both signatures of scheduling
contention rather than slow code. `docker compose stop` before running the
NFR suite, `docker compose start` after.

They no longer fight over the AES key store, though. Until 2026-08-17 both
`run_nfr_tests.sh` and `smoke_test.sh` wrote and then deleted
`config/keys/aes_keys.json` — the file `demo_up.sh` owns. That crash-looped the
demo API (fatal there by design: the key store encrypts KYC data at rest, so
`cmd/api` refuses to start without it, unlike `radiusd` where it is optional
and only enables multi-vendor NAS support) and silently re-keyed anything
encrypted under the previous key. Each script now writes
`config/keys/aes_keys.<run>-<pid>.json` and removes only its own.

The lint figure is not a regression — the integration-tagged count has been
that high for some time and simply was never measured before. It is mostly
`noctx` in tests (`httptest.NewRequest` cannot take a context until the
module moves past go1.22). It matters because 116 findings is enough noise
to hide a real one.

A correction to the lint row, and a caution about counting tests by grep. The
previous version's "2 known gosec findings" is now 6 and 116; that is a
measurement, not a regression.

The browser count is 45 and always was. Do not count these with
`grep -c 'test('` — that gives 37, because `staff.spec.ts` generates one test
per role from a matrix loop rather than declaring each. `npx playwright test
--list` is the only count worth quoting. This file briefly claimed 37 for
exactly that reason, which is a small example of the rule at the bottom of
this document: the grep looked authoritative and was wrong, and running it
settled the question in seconds.

---

## UI readiness, assessed and closed 2026-11-23

Asked whether the UI was ready for launch. The console was; the subscriber
portal was not, and nothing in 171 passing browser tests said so because
every one of them ran at the default desktop viewport.

Decisions taken by the product owner, recorded here because the code now
depends on them:

| Question | Answer |
|---|---|
| Readiness bar | **Public launch** |
| Several ISPs on one deployment | **Separate deployment per ISP** — no tenant model, no code |
| Subscriber portal on phones | **Full mobile pass** |
| WCAG 2.1 AA | **Required** — full audit and remediation |
| Languages | **English only for now** |
| Directory paging | **Real paging**, not a 500-row cap |
| Ledger Phase 2 auto-posting | **In scope**; chart of accounts to be drafted for review |

**The tenancy answer is the one to remember.** "Multi-tenant" was first
answered as several ISP organisations sharing one database, which this schema
does not support in any form: no tenant table, no tenant column anywhere
across 93 tables, only `franchise_id` on 15 of them — and franchises are
sub-units inside one ISP. Four global `UNIQUE` constraints would collide
outright between two ISPs (`subscribers.username`, `subscribers.caf_number`,
`staff_users.username`, `nas_devices.ip`), so two of them could not both have
a customer called `ramesh` or a router at `10.0.0.1`. Estimated at 2-3 weeks
with PostgreSQL row-level security, because enforcing isolation in the
database is the only version of this worth shipping — a missed predicate in
one of several hundred queries is a cross-customer data breach, not a bug.
Separate deployment per ISP needs no code and is what the schema was designed
around. **If this is ever revisited, it is an architecture project and not a
UI one.**

What was done:

- **The portal was unusable on a phone.** Every page was 610px wide in a
  390px viewport. The cause was the navigation — six links and a logout
  button in a flex row with no wrap, 541px — and not the data tables anyone
  would suspect. `portalui.css` had no media queries at all where the console
  had two. All five tables (one inside an htmx partial) now scroll in their
  own box, since a table row split across lines means nothing.
- **WCAG 2.1 AA: zero axe-core violations** across 39 console sections, the
  360 view, the portal signed in and out, and the portal again at 390px.
  Seven colour tokens were below 4.5:1, four controls had no accessible name,
  two `role="tablist"` elements held plain links, and the captive portal's
  own muted text was at 3.11:1 — that last one is read by customers on their
  own phones, not only in the console's preview.
- **Paging** replaced the 500-row cap, at 50 a page.
- **Both skipped browser tests now run**: `ARCHIVE_DIR` must be set for
  FR-DOC-003, and `seed_local.sql` now puts `lapsed_user` on the ground
  tech's collection round for FR-COL-001. **182 passing, 0 skipped.**

Three things worth keeping:

1. **A desktop-only suite cannot see a mobile defect.** 171 tests passed
   while every portal page overflowed. The new specs run at 390x844 on
   purpose; without the viewport they could not fail.
2. **Check a colour against the background it is actually painted on.**
   `--warn` reads 3.19:1 on white and looks like a near miss; on the
   `#fef3c7` badge it is really on, it is 2.86:1. The dashboard's active tile
   does the same thing with `--muted` on its own lighter `#e6f0f7`.
3. **A sample of a dozen screens found nothing.** Widening the axe sweep to
   all 39 immediately found five real violations. The fix for the tables also
   introduced one — a scroll box with no keyboard access — which only the
   390px sweep could catch.

**Not claimed: full AA conformance.** axe-core covers the mechanical third to
half of WCAG — contrast, names, ARIA, landmarks. It cannot judge focus order,
whether link text means anything out of context, or whether an error message
tells somebody how to recover. A clean run is a floor. What remains for a
conformance claim is manual: keyboard-only walkthroughs of the main journeys,
screen-reader passes, and an accessibility statement or VPAT if a tender asks
for one.

Still open from the same assessment: **79 lint findings in the UI packages**
(28 `noctx` in tests, 20 `revive`, 6 `gosec`), untriaged; and **i18n**, which
is cheaper to decide before the console grows past 53 templates than after.

---

## Open decisions that need a person, not a sprint

1. ~~**L6-004 Sentinel failover target.**~~ **Nothing to decide — removed
   2026-11-23.** This asked for a decision that had already been taken and
   then stopped applying, and it sat here for months reading as live.

   The recommendation it proposed — `down-after-milliseconds` 500 and the
   budget moved from 3s to 8s — was adopted and live-verified on
   **2026-08-18**: 2913ms election against the 8s budget, 5784ms auth resume,
   17,998 requests with no errors in flight. `DOD_STATUS_REPORT.md` recorded
   that under "Post-v1.0.0 Update" while its own summary table and findings
   list went on calling L6-004 a FAIL, so the document contradicted itself;
   both are corrected now.

   And it is moot twice over, because **Redis is gone from the system
   entirely**. `1ae0232` replaced Asynq with the PostgreSQL-backed job queue,
   `a1477d6` took the tier out of Docker, and `config/redis/sentinel.conf`
   and `scripts/run_sentinel_failover_test.sh` went with them — which is why
   neither the config nor the reproduction command in the old text exists any
   more. Verified: no Redis client in `go.mod`, no Redis service in either
   compose file. The one thing still claiming otherwise was a vestigial
   `health.RedisQuerier` interface, satisfied by a PostgreSQL store and now
   named `health.SessionQuerier`.

   The PostgreSQL HA story is Patroni and etcd (`docker-compose.pg-ha.yml`,
   `scripts/pg_failover_drill`), and it is a separate question from this one.

2. ~~**The lint backlog needs triage.**~~ **Closed 2026-11-23: 0 findings on
   both tag sets**, down from 155 and 116. Most of the count was a config
   that had been silently inert since the golangci-lint v2 migration — the
   exclusions sat under `issues:` where v1 wanted them, and `run` ignores the
   unknown key without complaining while `config verify` rejects it. The
   triage also turned up three real defects, which is the argument against
   having suppressed the lot: the console's ledger ignored its own date
   filter, the FUP auto-revert sweep had no test at all, and a
   missing-subscriber plan change was never exercised. Each suppression that
   remains says why at the site. See commit `4813b5a`.

   The original note, for the record: 6 findings on default tags, 116 with
   the integration tag. Confirmed not introduced by recent work — the method
   is a `git worktree` at the previous HEAD, lint both, and diff the finding
   sets with line numbers stripped; that is more reliable than `git stash`,
   which re-CRLFs files and creates phantom `gofmt` findings. The ones worth
   a real decision rather than a suppression: G705 in
   `internal/api/invoices.go`, G710 in `internal/staffui/screens.go`, G117 in
   `internal/partner/dispatch.go`, and the missing cookie attributes in
   `internal/tr069/acs.go`.

3. **Alerts have nowhere to go but the log.** `logAlerter` is shared by the
   dead-letter monitor, the SLA scanner and now the per-NAS auth failure
   monitor (FR-OBS-005), and it writes a log line. That satisfies "emit an
   alert" literally, and satisfies nobody at 3am. Deciding the destination —
   Alertmanager, a webhook, the notification service that already sends
   WhatsApp — is a real choice nobody has made, and `staff_users` carries no
   contact details to route to.

4. **`staff_users` has no MFA, no lockout, no password rotation, and no
   account-creation screen** (accounts come from the seed). Migration 021
   added a new authentication surface and none of this was ever specified,
   so these are open decisions rather than omissions.

---

## Known gaps worth knowing about

- **Closed 2026-11-21 (FR-DOC-003): archived documents can now be retrieved
  and verified.** This entry used to say the archive `Store` had `Put`/
  `Delete` only and no way to read a document back. `Store.Get` and
  `Archiver.Retrieve` — which hashes what it read and refuses bytes that
  disagree with the recorded checksum — were in fact added with FR-DOC-001.
  What stayed missing until now was a caller: only `cmd/radiusd` built an
  `Archiver`, and only the purge sweep used it, so the archive could delete
  documents and never read one back. An auditor still could not be shown
  that a specific document was intact without hashing the file by hand.
  `cmd/api` now builds one, invoices are archived when their PDF renders,
  and the console's Documents screen verifies on every read.
  `scripts/check_wiring.sh` tracks the retrieval path so it cannot lose its
  caller again — which is the lesson here: a capability with no caller is
  indistinguishable from an absent one, and this gap survived three months
  of the code to close it already existing.
- **`scripts/seed_local.sql` publishes demo credentials.** Bcrypt hashes for
  five staff accounts, with the password named in `TESTERS_MANUAL.md`
  (`staffpassword`). Same category as the existing `testpassword` subscriber
  hashes. Fine for a localhost demo, but this is a public repo — those
  accounts must never exist in a real deployment.
- **The 1-hour soak (L6-005) has never been run.**
  `./scripts/run_soak_test.sh` is committed and validated on a 90s run.
  Needs one uninterrupted hour on a machine that will not sleep.
- **Voucher data caps end the session rather than throttling it.** Not a gap,
  but a decision worth knowing: `hotspot.QuotaScanner` (migration 035)
  disconnects an exhausted voucher instead of dropping it to a slower profile,
  because a voucher is prepaid for a fixed volume and a crawl afterwards reads
  as a broken network rather than a spent voucher. Subscriber-backed hotspot
  grants are deliberately excluded from that scan — they are metered in
  `subscriber_session_history` and throttled by the FUP scanner, and enforcing
  them in both places would disconnect somebody the other path only slowed.
- **The captive portal does not complete MikroTik's own login.** It issues a
  grant and relies on the NAS retrying MAC authentication, which needs
  `login-by=mac` on the hotspot profile and produces the "turn Wi-Fi off and
  on" instruction on the success page. The native flow — POSTing to
  `$(link-login-only)` so the router authenticates immediately — is the
  smoother path and is not built. Also note the walled garden must allow the
  portal host, or a client cannot reach the sign-in page at all.
- **A session is its router and its session id together (2026-11-29).**
  Everything matched accounting on Acct-Session-Id alone, which is only
  unique per router, and MikroTik's is reported (forum, RouterOS 6.x era)
  to coincide between routers and to restart after a reboot. A second
  router issuing an id already open here had its session dropped as a
  "retransmit"; its usage then landed on the first router's subscriber and
  its Stop closed that subscriber's session. Shown against a real database
  before the fix. Now:
  - Starts, interim updates, Stops, the live-session cache and "no such
    session" closes all match on router and id. A router that names itself
    differently from record to record (no NAS-IP-Address, and a source
    address that changes) still reaches its session: when the router named
    has no open row with the id, the record's own subscriber's row is
    taken, by User-Name, and never another subscriber's;
  - a router reissuing an id still open here for another subscriber or
    device closes the old row (`terminate_cause = 'session-id-reused'`);
  - the console's Disconnect sends the row's router; the API takes an
    optional `?nas_ip=` on `/sessions/{id}/disconnect` and
    `/fup-override`, and answers 409 `ERR_SESSION_AMBIGUOUS` rather than
    guess when an id is open on more than one router.
  If `radius_acct_unmatched_total` climbs after deploying this, look first
  at a hotspot (MAB) router whose address varies: a MAB record's User-Name
  is a MAC, so those sessions have no fallback.
- **A voucher's session ends when the voucher does (2026-11-29).** A
  grant's `expires_at` only refused the next MAC login. Nothing ended a
  session already running, and the MAB Accept carried no
  `Session-Timeout`, so a device that never dropped stayed online past its
  voucher for as long as it stayed connected: a MikroTik hotspot user
  profile's `session-timeout` defaults to `0s`, and RADIUS
  `Session-Timeout` "overrides session-timeout in the default
  configuration" (RouterOS 7.25 manual). Shown with a real MAC
  Access-Request over UDP before the fix: Accept, no Session-Timeout. Now
  `AuthorizeMAC` returns the grant's seconds left, counted by the
  database's clock, and `handleMAB` sends them as `Session-Timeout`
  unless the plan's own is sooner; registered devices get none. Covers
  subscribers' portal sign-ins as well as vouchers. **Not verified on
  hardware**, and there is no server-side backstop: a NAS that ignores the
  attribute, or a session that signed in before the deploy, still runs on
  until it drops (the MikroTik guide §4.3 says to clear active hotspot
  hosts once after upgrading).
- **A voucher's data cap counts every session, not only the current one
  (2026-11-29, migration 079).** `RecordGrantUsage` assigned each record's
  running total to the grant. Right within a session, wrong across them: a
  device holds a grant for hours and reconnects whenever its Wi-Fi drops or
  the phone sleeps (and the success page tells it to), and each new session
  counts from zero. Every reconnection reset the voucher, so a 1 GB voucher
  never ran out while no single session reached 1 GB. Shown through real
  accounting over UDP and the real quota scan before the fix: 700 MB then
  400 MB read as 400 MB. Usage was also written to every live grant of the
  MAC, so a second voucher redeemed on top was spent on the first one's
  traffic. Now each session's highest total is kept in
  `hotspot_grant_sessions` against the one grant that authorised it, and
  `bytes_used` is their sum; a session's first record makes it the
  disconnect target, so a late record from an ended session does not. The
  migration carries over what grants had already counted.
- **An Interim-Update puts back a live row that was lost (2026-11-29).**
  Only an Accounting-Start ever wrote a `live_sessions` row. One removed by
  the staleness sweep after 30 minutes without updates (a backhaul outage,
  radiusd or PostgreSQL down that long), lost to a restore, or never
  written because the write at Start failed stayed gone while the session
  ran on. The subscriber read as offline on every screen until they
  reconnected, though the restore runbook said rows rebuild by themselves.
  Now an Interim-Update that matches an open history row and no live row
  rebuilds it as Start would, dated from Acct-Session-Time
  (`radius_live_sessions_restored_total`).
- **A disconnect or CoA for an offline subscriber is done, not a page
  (2026-11-29).** Both handlers answered "no open session" with
  `jobqueue.ErrSkipRetry`, which the queue dead-letters, and the dead-letter
  monitor pages on any dead network command. The dunning scanner queues a
  disconnect for every subscriber it hard-suspends whether or not they are
  online, so suspending an offline one paged the operator (shown through the
  real queue, handlers and store before the fix: both tasks dead). The same
  branch caught every lookup error, so a database blip dropped a real
  disconnect unretried. Now `db.FUPStore` wraps `fup.ErrNoOpenSession`,
  which is done; any other lookup error is retried; and a CoA whose every
  session the NAS reports gone is done too.
- **A status or plan change reaches a session the live cache has lost
  (2026-11-29).** PATCH and bulk status changes, IP-pool moves, approved
  terminations and both plan-change paths (the API's and a renewal's)
  queued their disconnect or CoA only if `live_sessions` said the
  subscriber was online, and a live row ages out 30 minutes after its last
  accounting update while the session itself can still be up. With no
  interim updates (the entry below) that was every session older than half
  an hour, so a hard suspension left it at full service. When the cache
  says offline they now ask session history (`FUPStore.HasOpenSession`),
  which the tasks resolve their sessions from anyway, and an unreadable
  history counts as a session. `scripts/check_wiring.sh` tracks the
  renewal scanner's setter; the API's is a `HandlerDeps` field
  (`OpenSessions`) and is not tracked.
- **Every Access-Accept now asks for interim accounting (2026-11-29).**
  Nothing did before, and a MikroTik set up as the integration guide said
  sends none: `/ppp aaa interim-update` defaults to `0s`, and a hotspot
  profile's `radius-interim-update` defaults to `received` (MikroTik's
  manual, RouterOS 7.25). Every session then reported usage only when it
  ended. Fair use never saw an always-on line's traffic until it dropped,
  and every live session read as offline 30 minutes in, which is also when
  a suspension stopped sending its disconnect. The Accept now carries
  `Acct-Interim-Interval` 300 (`radius.AcctInterimInterval`) unless the
  plan sets its own. **Not verified on hardware.** Sessions that
  authenticated before the deploy keep their old terms until they
  reconnect. After deploying, watch `radius_acct_processed_total{status="interim"}`
  rise; if it does not, check `/ppp aaa print` on a router.
- **A subscriber on two connections stays online when one ends (2026-11-29,
  migration 078).** `live_sessions` was keyed on the subscriber, so their
  second connection's Start overwrote the first's row and its Stop deleted
  the row. A subscriber whose phone left the hotspot then read as offline on
  the dashboard, the directory, the Sessions screen, the portal and the
  health endpoint while their home line ran on. "Online" is what a status
  change (PATCH, bulk change, IP-pool move) and a plan-change CoA check
  before they queue anything, so a hard suspension of that subscriber sent
  no disconnect and left the home line at full service. The table now has
  a row per session, keyed like session history on router and session id;
  a new session from the same device on the same router replaces that
  device's row, which is what the subscriber key used to do for a router
  redialling after a lost Stop. Readers show the newest connection, and the
  Sessions screen lists every connection with its own Disconnect.
  `scripts/demo_up.sh` and `scripts/refresh_e2e_session.sh` upserted on the
  old key and were updated with it.
- **Live sessions are no longer closed by the hourly sweep (2026-11-29).**
  `CloseSupersededSessions` closed a subscriber's open row whenever they had
  a newer session on the same router. That closed the home router's live
  session when their phone joined the same MikroTik's hotspot, and the first
  of two paid lines when the second dialled. From then on the live session's
  usage stopped counting (its interim updates matched nothing), throttles
  and disconnects did not reach it, and it fell out of the connection count.
  The sweep now needs the same device dialling the same router again; a row
  from before migration 077 (no device) still closes on any newer login
  there while the subscriber pays for one connection. Separately, a router's
  Accounting-On or -Off now closes every session it held, where before every
  subscriber on a router that lost power stayed open in history for good
  (`radius_acct_nas_restart_sessions_closed_total`). Whether RouterOS sends
  Accounting-On at boot is not documented by MikroTik and is untested here:
  reboot one router and watch that counter (or `radius_acct_processed_total`
  with status "on") before relying on it.
- **Connection limits ship in report mode (2026-11-28, migration 077).**
  One account used to be able to run any number of PPPoE logins at once.
  Every plan now includes one connection; each unit of a recurring product
  marked "Adds a connection" (Products screen) allows one more and is billed
  monthly by the ordinary renewal. Registered hotspot devices (MAB) never
  count, and a router redialling its own dropped session is recognised by
  its Calling-Station-Id and let back in. `CONNECTION_LIMIT_MODE=report`, the
  default, refuses nobody: the Sessions screen's "Over connection limit" tab
  lists who is over, with a per-session Disconnect. Set `enforce` in app.env
  and restart radiusd when that list is clean; refusals then show in the
  auth log as "Over their connection limit" and in
  `radius_connection_limit_refused_total`. Things to know before enforcing:
  - sessions opened before migration 077 carry no device, so their router
    is not recognised as redialling; they clear as those sessions end;
  - a router that sends no Calling-Station-Id is never recognised as
    redialling;
  - a check that fails lets the login through
    (`radius_connection_limit_check_failed_total`), since this is a
    commercial rule;
  - a stale open row (lost Accounting-Stop) counts until it is cleared:
    by the router restarting, if it sends Accounting-On (every session it
    held is closed),
    by the same device dialling the same router again (the hourly sweep), or
    by disconnecting it from the report, since the router answers "no such
    session" and the row is closed.
  A static address now goes to one connection only: a second line gets a
  dynamic address, and hotspot devices never get it.
- **Soft suspension needs router rules to restrict anything (2026-11-28).**
  Until then it restricted nothing: RADIUS accepted a soft-suspended login
  like an active one, though the dunning screen said "Browsing redirected to
  the payment page". RADIUS now puts the session on the MikroTik address list
  `isp-suspended` (PAP, EAP and MAB alike), and every move into or out of soft
  suspension ends the live session so the redial picks up the new terms. The
  rest is deployment:
  - run `deploy/mikrotik/walled-garden.rsc` on every MikroTik router, after
    setting its four values;
  - set `WALLED_GARDEN_ADDR` and `WALLED_GARDEN_REDIRECT_URL` on the API
    server and open that port to the routers.
  The dunning screen says whether the redirector is on. Decisions worth
  knowing: on a non-MikroTik NAS a soft-suspended login is *refused*, counted
  in `radius_walled_garden_refused_total`, because no walled garden is built
  for those vendors; it covers IPv4 only; HTTPS outside the garden is reset
  rather than redirected; and payment pages outside Razorpay's own hosts
  (net banking, some 3-D Secure, UPI apps on the same Wi-Fi) need adding to
  the script's list. The script follows RouterOS v6.45/v7 syntax but has not
  been run on a router from this repository. Try it on a lab router first.
- **Document archival is local-filesystem only.** The `archive.Store`
  interface is the seam for S3 or SFTP; neither is implemented, and a copy on
  the same machine is not disaster recovery.
- **`ARCHIVE_DIR` unset disables archival and its retention purge** — both
  say so at startup rather than failing silently, but a deployment that skips
  it has no document retention at all.

- **Closed 2026-11-22 (migration 074): an announcement's reach can no longer
  widen to everybody.** A NULL segment means "no restriction", so anything
  that left an announcement with no segment and no list addressed it to the
  whole base. Three routes did:
  - **Bulk "Notify these" with the portal banner ticked** was returned to
    *every* subscriber by the banner read — it checked only the segment, and
    a list announcement has none: a payment reminder for three customers was
    a banner for all. Latent only because no subscriber could fetch banners
    at all (the endpoint checked the staff signing key — see the next
    entry); it would have gone live the day that was fixed.
  - **A list announcement whose recipients were deleted** —
    `announcement_recipients` cascades, and "no recipient rows" was taken to
    mean "segment announcement", so a draft would send to everybody.
  - **Deleting a targeted plan or franchise** nulled the segment
    (`ON DELETE SET NULL`), including on sent announcements. "Remove demo
    data" deletes demo plans, so this was reachable from the console — and a
    *draft* aimed at a demo plan, sent after removal, went to everybody.

  `announcements.addressed_to_list` now records which kind an announcement
  is, backfilled from existing recipient rows; the portal, the fan-out and
  the console list all decide by it. The two segment keys are `RESTRICT`,
  like `segment_group_id`; demo removal deletes the announcements addressed
  to its demo plans itself. An announcement already widened before 074 is
  indistinguishable from one addressed to everyone and was not repaired.

  Verified by execution, not review: the five reach tests in
  `internal/db/announcement_reach_integration_test.go` pass against a real
  cluster at migration 74, and each of the six guards was broken deliberately
  and confirmed to fail on the assertion it is there for — the portal's list
  clause, the list/segment decision, each of the two `RESTRICT` keys, the
  CHECK, demo removal's own delete, and the console's two.

  **One of those controls did not fire, and that was the real finding.**
  Removing the list/segment decision from `listExplicitRecipients` left every
  reach test green — and silently made *every segment announcement reach
  nobody*, which is the opposite failure and a worse one. Nothing caught it
  because every subtest in
  `TestFR_ANN_001_SegmentAddressesExactlyTheIntendedSubscribers` passes
  announcement id **0** on purpose, so that no recipient row can match and
  the segment query alone is under test; the cost is that no test resolved an
  announcement that exists, which is where the decision is made. pgx scans
  the empty recipient array into a non-nil empty slice rather than nil, so
  the fall-through to the segment filters never happened and the fan-out
  returned zero. `TestAnnouncementReach_ASegmentAnnouncementStillReachesItsSegment`
  now resolves real ids in both directions and is the test that fails. The
  comment at that id-0 constant also cited
  `TestFR_ANN_001_ExplicitRecipientsOverrideSegmentFilters` as covering the
  other path; no such test has ever existed. Both are corrected.

  Also visible only by running it: without the console's guard, the send
  confirmation for a three-recipient list read "Send ... to about 42
  subscribers?" — the operator was told the wrong number at the one moment
  they could still stop.

  **Closed 2026-11-23: "Remove demo data" now survives a walkthrough.** The
  note that used to sit here said removal might fail if a walkthrough left a
  row in a table that does not cascade, and that it was unverified whether
  loading demo data alone produced one. Both halves are now answered.

  Loading alone is safe: it writes only a ticket and an invoice, both of
  which were already handled, so load-then-remove always worked. **Using**
  the demo data was not. Removal deletes from `subscribers`, `invoices`,
  `tickets`, `wallet_ledgers`, `plans` and `nas_devices`, and 21 tables hold
  a blocking (`NO ACTION`/`RESTRICT`) reference into one of those; three were
  handled. Loading the demo data and issuing one credit note against its
  invoice — an obvious thing to show a prospect — made removal fail for good,
  with the console reporting only "check the server log" and five fabricated
  subscribers, two plans and a router left in the system with no way out
  through the UI. Reproduced through the real console, not inferred.

  The credit note did not even fail on a reference to the subscriber: it
  failed on `approval_requests.invoice_id`. The dependency list therefore
  follows every row `Remove` deletes, not only the subscribers, which is why
  it is 21 tables and not 12.

  Two deliberate non-deletions, because tidying a demo must not destroy real
  data: a lead converted during the walkthrough keeps its row and loses
  `converted_subscriber_id` (it may have been a real lead before somebody
  demonstrated conversion on it), and a real subscriber's
  `subscriber_status_history` keeps its audit row and loses `plan_id`. And
  one deliberate refusal: a real subscriber **on** a demo plan cannot be
  resolved automatically — deleting the customer is absurd and deleting the
  plan under them is impossible — so removal refuses with
  `staffui.ErrDemoDataInUse` and the console says to move them to a real plan
  first. The sentinel lives in `staffui` because `internal/db` imports that
  package for `DemoStatus` and the reverse would cycle.

  `TestDemoRemovalCoversEveryBlockingReference` derives the blocking set from
  the live schema, so a migration adding a 22nd table fails the test instead
  of shipping. It also fails when its own query stops matching the schema and
  would otherwise assert nothing. Verified live end to end: load, credit
  note, remove ("Demo data removed", nothing left, all four real subscribers
  intact), then the refusal path and recovery — move a real subscriber onto a
  demo plan, get the advice and nothing deleted, move them back, removal
  succeeds.

- **Closed 2026-11-22: subscribers can read portal banners and register push
  tokens.** `GET /api/v1/announcements/portal` and `POST /api/v1/push-tokens`
  were wrapped in `api.RegisterRoutes`'s `auth`, which verifies against
  `JWT_SECRET`, while subscriber tokens from `POST /portal/login` are signed
  with `PORTAL_JWT_SECRET` — and every deployment path makes those differ
  (`cmd/bootstrap` generates both; `config.Load` derives the portal one as
  `JWT_SECRET + "_portal"` when unset, so it can never be equal). Both routes
  therefore 401'd every real subscriber, and FR-ANN-002's banner and
  FR-NOTIF-013's push registration had never worked on any deployment. The
  tests passed throughout by minting tokens with whichever secret the route
  checked, and the banner feed had no route-level test at all — its only
  consumer in the whole repo was the 401-walled route, so the feature was
  reachable by no client by any path.

  The two routes now verify the portal key, which `cmd/api` passes as
  `HandlerDeps.PortalJWTSecret`. That is a new dep rather than a second
  argument to `RegisterRoutes` on purpose: the signature has 86 test call
  sites, and making each pass a secret twice would have rebuilt the same
  blind spot by letting the harness use one key for both audiences.
  `itPortalJWTSecret` is deliberately **not** `itJWTSecret`, and a control
  that collapses them fails
  `TestFR_ANN_002_APortalSignedTokenReachesTheBannerFeed`.

  **This was also a live replay hole, not only a dead feature.** Under the
  old wiring a subscriber-role token signed with the *staff* key was accepted
  by the banner feed — exactly what the comment at `config.Load` says the
  split exists to prevent ("a leaked staff token cannot be replayed against
  subscriber endpoints, and vice versa"). Confirmed by negative control
  (200 before, 401 now) and against a running server.

  A missing portal secret now refuses these routes with
  `ERR_PORTAL_AUTH_UNCONFIGURED` instead of being handed to the verifier: an
  empty HMAC key verifies a token anybody can mint, and a control proved it
  — with the guard removed, a token signed with the empty string got 200 on
  a subscriber's feed. `cmd/api` cannot reach that state today, because
  `JWT_SECRET` is `RequiredSecret` for the api service and the portal key
  derives from it, so the guard is defence in depth rather than a live fix.
  Note that the handler also answers 503 when its store is nil, so the test
  asserts the error *code*, not the status.

  Verified against a running server with the two secrets deliberately
  different, which is the only check that proves `cmd/api` passes the right
  config field — the unit tests drive the handler directly and would pass
  either way. A real `test_user` token: 200 from `/portal/me` (as before),
  and now 200 from both previously-401 routes. A staff-signed token and a
  subscriber-role token forged with the staff key both get 401.

  The same run closed migration 074 end to end, in production rather than in
  a test: a broadcast banner and a list banner addressed only to subscriber 4
  were both sent, and subscriber 1 saw **only** the broadcast while
  subscriber 4 saw both. Checking the recipient too is what makes that
  meaningful — a check that only confirmed subscriber 1's absence would have
  passed just as well had the banner reached nobody at all, which is the
  shape of the captive-portal anti-oracle defect in the list below.

- **The subscriber-facing surface was swept 2026-11-23 and is otherwise
  clean.** After the portal-token fix above, every subscriber-reachable route
  was driven with one real `test_user` token against a running server: 9
  `portal` JSON routes, 17 `portalui` HTML routes (cookie session + CSRF from
  the form), the 2 `api` subscriber-role routes and the 5 unauthenticated
  `hotspot` routes. No second instance of the defect. Every anomaly was the
  sweep's own input, which is worth recording so the next person does not
  re-investigate them: `/portal/renew` wants `{"amount":"..."}` and not an
  invoice id (422 otherwise; 503 with the right body, because no Razorpay key
  is set, which is the documented behaviour); `/ui/static/app.css` does not
  exist and the assets are `portalui.css` and `htmx.min.js`; `/hotspot/logo`
  404s correctly when no logo has been uploaded.

  Cross-audience isolation was checked in **both** directions, which is the
  part that generalises the bug: a portal token gets 401 on the staff API —
  including `POST /api/v1/subscribers/{id}/terminate` and
  `/api/v1/subscribers/bulk/credit` — identical to presenting no token, and a
  staff token gets 401 on every subscriber route. Note that a first pass
  recorded 404/405 for several staff routes, which proves nothing at all:
  the path or method had not matched, so the auth middleware never ran. Only
  the retest with methods the mux actually has is evidence.

  `TestSubscriberRoutesVerifyThePortalKey` now guards the thing the sweep
  could not: a *third* subscriber route wired to `auth` would 401 every
  customer with nothing failing anywhere, since the handler, the role gate
  and its own tests would all be correct. It reads `routes.go` and requires
  every `RequireRole("subscriber")` to be wrapped in `subscriberAuth`, the
  same shape as `TestEveryPageTemplateIsRegistered` and for the same reason —
  the registry was the blind spot, not the behaviour. It fails on all three
  ways this can rot: the staff-key wiring, a role gate wrapped in neither
  wrapper, and the role string being renamed so the check matches nothing and
  asserts nothing.

- **The general ledger posts automatically, and did before anybody said so.**
  Worth stating plainly because two code comments and a handoff note all said
  the opposite. `internal/staffui/ledger.go` said auto-posting was "Phase 2,
  not implemented" and `internal/api/ledger.go` said it was "not authorized
  by the design this implements". Both were narrowly true — no button and no
  route posts on behalf of anything — and both led a reader to conclude
  nothing did. Three event kinds have been posting for months, from the paths
  that handle the events:

  | source_type | Written by | Accounts |
  |---|---|---|
  | `wallet_ledger` | `internal/db/billing.go` | 1000/1200/4000/5200/1300, with the GST output split to 2200 |
  | `purchase_order` | `internal/db/procurement.go` | 5100 debit, 2000 credit |
  | `lco_commission` | `internal/db/revenue.go` | 5000 debit, 2100 credit |

  **What genuinely does not post is an invoice being raised**, which makes the
  automated side cash-basis: revenue reaches 4000 when money moves through the
  wallet, not when the invoice is issued, and that is why the chart has no
  Accounts Receivable. For a GST-registered company that is a real accounting
  question rather than a missing feature, and it is the only one that blocks
  code — moving to accrual changes the working wallet posting, or revenue
  would be counted twice. See `docs/ledger_phase2_posting_rules_DRAFT.md`.

- **Closed 2026-11-23 (migration 075): a ledger posting happens once per
  source event.** `gl_journal_entries` has carried `source_type`/`source_id`
  since 043 and nothing enforced uniqueness, so a retried job could double
  the books — the kind of wrong nobody notices until a trial balance is held
  against a bank statement. A partial unique index on
  `(source_type, source_id) WHERE source_id IS NOT NULL` now refuses it, and
  the store maps the violation to `ledger.ErrAlreadyPosted` so a handler
  treats a retry as done instead of retrying into the dead-letter queue.
  Partial on purpose: manual entries carry no `source_id` and an operator may
  post the same correction twice. Verified on a real cluster first — three
  `('manual', NULL)` rows are accepted and a second `('wallet_recharge', 7)`
  is refused.

  **Adding it broke five billing tests, and that was the harness, not the
  index.** `gl_journal_entries` was not in the harness's `truncateOrder`
  while `wallet_ledgers` was, so journal entries survived between tests while
  `RESTART IDENTITY` sent ledger ids back to 1 — and the next test's first
  recharge collided with a previous test's posting. The table is listed now,
  with `chart_of_accounts` deliberately left out: migration 043 seeds it, and
  truncating it would leave every posting unable to resolve an account, which
  is the `sla_policies` mistake in a different table. The lesson generalises:
  **a unique index over a table the harness does not truncate will fail the
  next test rather than the one at fault.**

- **The project now needs Go 1.26, and that arrived as a side effect.**
  `go.mod` said 1.23 until minio-go was added for FR-NET-008; `go get` raises
  the `go` directive when a dependency requires a newer toolchain, so the
  floor moved to 1.26.0 without anybody writing that change. It is a real
  constraint on anyone building this — flagging it because a dependency that
  quietly raises the minimum toolchain is easy to add and awkward to discover.

  Everything that names a Go version now derives it: the CI workflow reads
  `go-version-file: go.mod`, and `internal/spec` fails if a Dockerfile or
  `demo_up.sh` falls behind it. That pin has drifted three times — 1.20
  against 1.22 in CI, 1.22 against 1.23 in the images (which is what made the
  demo stack unbuildable from 2026-11-16, serving months-old code rather than
  failing), and now 1.23 against 1.26, which would have failed every CI job
  on the next push. The Docker images are back in step at `golang:1.26`,
  though Docker was down here so they have not been rebuilt.

- **Off-machine archival (FR-NET-008) is implemented but has never written to
  a real bucket.** `archive.S3Store` speaks S3 through minio-go and is chosen
  by `ARCHIVE_S3_BUCKET`, which takes precedence over `ARCHIVE_DIR` — a copy
  on the same disk as the database is not disaster recovery, which is the
  whole point of the requirement. Works against AWS S3, Wasabi, Backblaze B2
  or MinIO.

  It is tested against a server that speaks S3's HTTP API rather than a
  mocked client, so the verbs, keys and bytes on the wire are what is
  asserted — the same approach as `internal/nastraffic/snmptest`. That is
  what let it be built while the bucket is still an open question, and it is
  also the limit: **no real bucket has ever been written to.** What a live
  run would add is credentials, TLS to a real endpoint, and the first
  multi-megabyte object.

  Two things worth knowing before that run. The upload buffers the document
  in memory (capped, default 64 MiB) because `Store` requires the size and
  checksum *as written* and a single-request PUT wants a length up front —
  streaming an unknown length means a multipart upload, which leaves parts
  behind on an interruption, exactly the partial visibility the interface
  forbids. And over plain HTTP the client signs the body with a streaming
  signature that wraps it in `aws-chunked` framing; over TLS it does not.
  Anything inspecting the request has to account for that, which is why the
  test serves TLS.

- **FR-NET-006 has never polled a real router.** This machine has no router
  and no SNMP agent, so the poller is proven only against
  `internal/nastraffic/snmptest`, an agent built on the same library's encoder.
  That proves the OIDs, the paged walks, the 64-bit handling, the timeouts and
  the whole path into the database; it cannot prove how a real agent behaves.
  On the first real deployment, check against one router before trusting the
  graphs:
  - its interfaces appear with the names shown on the router (`ifName`), and
    PPPoE sessions do **not** appear (they are skipped as IANA ifType 23 —
    if this RouterOS version reports them otherwise, the cap of 256 is all that
    stops them filling the table);
  - an uplink's rate matches what the router's own traffic monitor shows over
    the same five minutes;
  - a wrong community produces "No answer … check the community" within a
    minute, and fixing it clears it on the next poll.
  `snmpwalk -v2c -c <community> <router> 1.3.6.1.2.1.31.1.1.1` from this
  server is the quickest way to see what the router actually reports.

  Known limits of the same feature: SNMPv2c only, so the community crosses the
  network in clear text and the router should accept it only from this
  server's address on a management network; no per-interface "don't graph
  this" toggle; with many routers that do not answer, a cycle can run long
  enough (eight workers, up to a minute each) that intervals exceed the
  fifteen-minute gap rule and show as holes. Every radiusd instance polls, so
  two instances double the SNMP load on each router; the compare-and-swap
  only stops them double-recording.

- **Captive-portal branding is one per deployment, not one per venue.**
  FR-HSP-004 asked for per-deployment branding and migration 072 holds a single
  row. An operator running hotspots for several venues off one deployment gets
  the same name and logo on all of them. If that is needed, the shape is a table
  keyed by `nas_id` that falls back to the singleton, chosen from the `nasid`
  the NAS already puts in its redirect — not a second singleton.

  Two smaller limits of the same feature. The console's preview shows what is
  *saved*, not the form's unsaved edits, so an operator saves to see a change.
  And on a deployment with more than one API instance, an instance that did not
  take the save shows the old branding for up to `hotspot.BrandingCacheTTL`
  (30 s); only the instance that saved is invalidated at once.

- **The FR-INV-004 vendor backfill is a guess, and the evidence for undoing
  it is the column that now looks redundant.** Migration 071 merged the three
  free-text vendor columns into one master by matching names
  case-insensitively with runs of whitespace collapsed. It deliberately does
  not merge on punctuation, so “Sri Balaji Cables” and “Sri Balaji, Cables
  Division” are two suppliers — which is right if they are, and leaves a
  duplicate to clean up if they are not. The reverse mistake is the dangerous
  one: if two spellings that were merged turn out to be different companies,
  one company's spend and input tax credit are now attributed to the other.
  The `vendor` text column on `cpe_device_types`, `cpe_purchases` and
  `purchase_orders` is retained for exactly this: it still holds what each row
  originally said, and it is the only way to split a wrong merge back apart.
  Do not drop those columns to tidy up. They are commented in the database to
  say so.

- **The vendor master may contain manufacturers as well as suppliers, and
  nothing can tell them apart.** `cpe_device_types.vendor` was free text that
  operators used for both — sometimes the distributor a model is bought from,
  sometimes its make (“MikroTik”, “TP-Link”). Migration 027's own comment
  calls it the supplier default, so FR-INV-004 links it to the master like the
  other two, but the backfill creates a master row from whatever was typed. A
  deployment may therefore open the Vendors screen and find manufacturer names
  sitting beside real suppliers, with no GSTIN and no purchases behind them.
  That is a faithful reflection of what the data said, not a migration defect,
  and it is a cleanup an operator does by retiring the rows that are not
  companies they pay. If the distinction ever needs to be held properly, it is
  a `manufacturer` column on `cpe_device_types` separate from `vendor_id`, not
  a second kind of row in `vendors`.

- **A ticket rating has no history: re-rating overwrites.** FR-SUP-004 keeps
  the score, its timestamp and its comment as columns on `tickets`, so
  changing a rating replaces it and there is no record of what it was before.
  That was a deliberate trade for not adding a join to the queue, the
  subscriber's list and the helpdesk summary to store one row per ticket. It
  is fine while the rating is read as current feedback; it would not be fine
  if the business ever wanted to show that support pressured a customer into
  changing one. If that day comes, the change is a `ticket_ratings` table
  with the current values kept on `tickets` as a cache, not a migration of
  the columns away.

  Related: nothing stops staff *asking* a customer to re-rate. What is
  prevented is staff entering a rating themselves — there is no console path
  that writes one, and `RateTicket` takes the subscriber id from the portal
  session.

- **An immediate plan change leaves no history row.** Migration 031's
  trigger is `AFTER UPDATE OF status ... WHEN (OLD.status IS DISTINCT FROM
  NEW.status)`, so changing a subscriber's plan without changing their status
  writes nothing to `subscriber_status_history` — and there is no
  plan-change-history table. `scheduled_plan_changes` records only changes
  that went through the *scheduled* path (FR-BIL-023), with its own
  from/to/effective/status columns.

  FR-RPT-004's plan-change-history report is therefore built on
  `scheduled_plan_changes` and says so on the screen. Immediate changes are
  recoverable only from the owner-only `staff_audit_log`, and that was
  deliberately not pulled into the report: it would widen a record *about the
  staff* to every role that can read a report, and the audit detail is JSON
  that would have to be parsed per row. Making the history complete means
  either a `plan_change_history` table written by both paths, or widening
  migration 031's trigger to fire on `plan_id` as well — the second is
  cheaper and is probably the right answer, but it changes what an existing
  table means, so it is its own change.

- **The invoice register has no paid/unpaid column, and cannot.** `invoices`
  carries no status: this schema settles an invoice by debiting the wallet,
  so "paid" is a property of the wallet's balance and ledger over time rather
  than of the invoice row. Any per-invoice status would have to be inferred
  (wallet balance at the time? a matching debit within N days?) and would be
  wrong often enough to be worse than absent. The register reports what was
  raised; what was collected is the two collection reports. Said on the
  screen so nobody looks for the column.

- **The four aggregate reports cannot be filtered by subscriber group.** Plan
  mix, growth, ticket resolution and collection read pre-aggregated views —
  `mv_ticket_resolution` is materialised — so no individual subscriber
  survives in them to match against a group membership. FR-GRP-001 delivers
  the group filter as a fifth report (`subscribers`, a roster) and *refuses*
  the filter on the other four with a 422 rather than dropping it silently.
  Making them group-aware means rewriting each view against the underlying
  tables, with a refresh decision for the materialised one.

---

## Things a fresh session will not know

### Running anything

```bash
./scripts/demo_up.sh                     # full stack; generates .env secrets
export COMPOSE_PROJECT_NAME=isp_bss_demo # demo_up.sh hardcodes this
```

Without that variable every `docker compose` command silently targets a
different project and reports containers as not running.

### PostgreSQL HA is opt-in, not the default

The base `docker-compose.yml` runs one Postgres, same as it always has.
The Patroni/etcd HA topology is an overlay:

```bash
docker compose -f docker-compose.yml -f docker-compose.pg-ha.yml up -d
```

`demo_up.sh` and the whole test suite run against the single-node stack.
Note that `docker-compose.pg-ha.yml` uses fixed `container_name` values, so
it cannot run side-by-side with the demo stack on one machine without a
name/port override.

### Docker on this machine

- Docker Desktop drops out mid-session. Recover:
  `powershell -Command "Start-Process 'C:\Program Files\Docker\Docker\Docker Desktop.exe'"`
  then poll `until docker info; do sleep 3; done`.
- Registry pulls have failed with certificate errors when the host clock
  drifts (the cert reads as not-yet-valid). Cached images still work; do not
  "fix" it by changing the system clock.

### Running the DB suite with Docker down

`scripts/run_db_tests.sh` needs Docker. When the daemon is not running, the
suite can go against a throwaway cluster built from the PostgreSQL that
ships with the product, on a port of its own:

```bash
PGBIN="/c/Program Files/ISP BSS/pgsql/bin"
D=<a scratch dir>/pgtest
echo postgres > "$D.pw"
"$PGBIN/initdb.exe" -D "$D/data" -U postgres --pwfile="$D.pw" -A trust -E UTF8
"$PGBIN/pg_ctl.exe" -D "$D/data" -l "$D/server.log" \
    -o "-p 55432 -c listen_addresses=127.0.0.1" start   # blocks under MSYS; it
                                                        # has started anyway —
                                                        # confirm with pg_isready
"$PGBIN/createdb.exe" -h 127.0.0.1 -p 55432 -U postgres isp_bss_oss
export MSYS_NO_PATHCONV=1
export TEST_DB_DSN="postgres://postgres:postgres@127.0.0.1:55432/isp_bss_oss?sslmode=disable"
go run github.com/pressly/goose/v3/cmd/goose@v3.19.2 -dir ./migrations postgres "$TEST_DB_DSN" up
go test -tags=integration -count=1 -p 1 -timeout 25m \
    ./internal/db/... ./internal/cache/... ./internal/fup/... \
    ./internal/reporting/... ./internal/jobqueue/...
```

Two things that will bite:

- **The database must be named `isp_bss_oss`.** Migration 019 hard-codes that
  name in its `GRANT CONNECT ON DATABASE` — any other name fails at 019 with
  `database "isp_bss_oss" does not exist`, which reads as a connection
  problem and is not one.
- **Never point `TEST_DB_DSN` at the live `ISPBSSPostgres` service on 5432.**
  The harness `TRUNCATE`s the tables it owns; against the installed system
  that is the operator's real data. Hence a separate cluster on 55432 rather
  than another database inside the running one.

`pg_ctl stop` the cluster and delete its directory when done.

### Paths and Docker

`MSYS_NO_PATHCONV=1` is required for most `docker run` arguments, but it
means POSIX paths reach the Windows Docker binary unconverted. A `/tmp/...`
path becomes `D:\tmp\...` and silently fails. Use `pwd -W` for any `-v` mount
or `-f` file argument. This exact bug produced two sessions' worth of wrong
measurements.

### Line endings

This repo has `core.autocrlf=true`. Any `git stash`/`pop` round-trip
re-CRLFs the files it touches, which makes `gofmt -l` flag entire files as
unformatted even though nothing semantic changed. Fix with
`sed -i 's/\r$//' <file>`; do not change the git config.

### The demo stack keeps serving old code until you rebuild it

`docker compose up -d` reuses the existing image. A stack left running across
a few sessions serves whatever was built when it started, so new routes
answer 404 and a fix appears not to work — which is indistinguishable from
having written it wrong. Check what you are actually talking to:

```bash
docker ps --format '{{.Names}}\t{{.Status}}'   # "Up 20 hours" is the warning
docker compose build api_service aaa_core_daemon && \
  docker compose up -d api_service aaa_core_daemon
```

Note the API container publishes only `9101` (metrics). Application traffic
goes through the reverse proxy, so probe `https://localhost/...` with
`curl -k`, not `localhost:8080`.

### The demo stack's seeded Redis session expires

`demo_up.sh` seeds `session:active:{id}` with a 24h TTL. A stack left running
longer than that fails the two Playwright tests that check the "online"
dashboard state, for reasons unrelated to whatever you just changed. Reseed
with the same `redis-cli SET ... EX 86400` command from `demo_up.sh`.

This is not hypothetical: it happened again on 2026-08-16. The two failures
are `portal.spec.ts` "live usage" and `staff.spec.ts` "the 360 view". Confirm
it is the seed and not your change before debugging anything —
`redis-cli TTL session:active:1` returning `-2` means the key is gone, and
reseeding makes both tests pass again in seconds.

### `-race` needs a C compiler

`go test -race` requires cgo. In the Git-Bash shell used for recent sessions
`gcc` was not on `PATH`, so those runs were without `-race`. Use a shell
where `gcc` resolves if race detection matters for what you are changing.

---

## Verification that keeps finding real bugs

```bash
gofmt -l internal/ cmd/ && go build ./... && go vet -tags=integration ./...
go test -count=1 ./...                      # 31 packages with tests
bash scripts/run_db_tests.sh -timeout 45m   # ~700s in Docker, up to 1500s native
                                            # (Docker down? see "Running the
                                            #  DB suite with Docker down")
golangci-lint run --build-tags=integration ./...   # 116 known, none recent
./scripts/check_wiring.sh                   # 33/33 wired
npx playwright test e2e/staff.spec.ts e2e/portal.spec.ts     e2e/console-logs-catalogue.spec.ts      # 145 browser tests
```

**Run `scripts/refresh_e2e_session.sh` before a browser suite.** Eight tests
assert the "online" state — the portal's live-usage panel, the console's
Online tile, and the Sessions screen including its disconnect — and all read
`live_sessions`, whose reads filter `updated_at` against a 30-minute TTL. The
row goes stale two ways: time passing (this machine suspends, and a seed from
last night is nine hours old by morning), and the disconnect test itself,
which closes the accounting row it disconnected and leaves nothing for the
next run. Both fail with "element(s) not found", which reads exactly like a
broken page. The script reseeds the live row and reopens the accounting row;
it is idempotent, so run it whenever that cluster of eight fails together.

**The DB suite is now close to its own timeout.** `internal/db` measured
2539s against `-timeout 45m` (2700s) on 2026-11-20, with builds and unit
tests running against the same machine throughout. Left alone it is nearer
1300s. If a run reports a bare `FAIL internal/db` with a duration in the
2600s range, check whether anything else was using the machine before
looking for a defect — and consider `-timeout 60m` for a run you cannot
babysit.

**Stop the Playwright API server before running the DB integration suite.**
The harness TRUNCATEs about a hundred tables per test, which needs ACCESS
EXCLUSIVE, and a leftover `api_e2e.exe` keeps idle connections whose
background scanners (FUP every 10s, renewal, the purges) take ACCESS SHARE on
those same tables every few seconds — enough to starve the TRUNCATE
indefinitely. The suite then hangs in `truncateAll` and is killed at the
timeout, reported as a bare `FAIL internal/db 2700.182s` with a goroutine
dump naming whichever test was unlucky, which reads exactly like that test
deadlocking. `powershell -NoProfile -Command "Stop-Process -Name api_e2e
-Force"`, then check `SELECT count(*) FROM pg_stat_activity WHERE
datname='isp_bss_oss'` is zero. It inflates runs that do finish, too: 1848s
and 1697s with the server up against 1289s without.

**Never run the DB integration suite and Playwright against the same
cluster.** The `internal/db` harness TRUNCATEs its tables, so an integration
run wipes `staff_users` and every browser test then fails at sign-in with no
server-side error — about 5.5s per test, which reads exactly like a newly
broken screen rather than a missing seed. This cost two full browser runs on
2026-11-20. Reset between them with `DROP DATABASE` + `goose up` +
`scripts/seed_local.sql`, never with a `TRUNCATE` loop: truncating everything
also removes the reference data migrations seed (`sla_policies` and
`category_priority_defaults` from 023), and ticket creation then fails for
every subscriber, because `resolveTicketSLA` refuses to file a ticket it
cannot attach an SLA to. The specs also hardcode subscriber 1, so the seed
has to run against reset sequences or `test_user` lands on a different id and
a dozen tests assert against the wrong subscriber.

The DB suite **must** carry a generous `-timeout`. Go's 10-minute default
kills it partway, and so does 25m on the native cluster.

`internal/db` alone measured 920s, 1035s, 1146s, 1169s and then **1500s**
across one session as tests were added — the bundled-PostgreSQL cluster
(see "Running the DB suite with Docker down") is roughly 2x slower than the
Docker one the old 25m figure was chosen for, and the suite only grows.
`-timeout 45m` is the current recommendation.

**A timeout looks exactly like a test failure and is not one.** Go reports
it as a bare `FAIL <package> <duration>s` with no failing test named, and
the duration is the giveaway: `FAIL internal/db 1500.271s` under
`-timeout 25m` is the timeout firing at 1500s, not an assertion. Check the
duration against the timeout before hunting for a defect.

Two things that make a timeout more likely, both avoidable:

- **Do not run other work against the machine while the suite runs.**
  Builds, `go test ./...`, goose and psql all contend for the same CPU and
  the same database, and the suite is what loses.
- **Do not filter the suite's output through `grep` when you need to
  diagnose a failure.** `grep -E "^(ok|FAIL|---)"` discards the panic line
  a timeout prints and the `--- FAIL` lines a real failure prints, which
  turns a 25-minute run into two. Redirect to a file and grep the file.

`check_wiring.sh` exists because three components once shipped complete,
tested, and never called. It is a grep, not a test, and it caught what the
suite could not. It has since caught a fourth: RADIUS accounting persistence
was the canonical case — written, tested, correct, and called by nothing.
When adding a long-running component, add it there too, and prefer tracking
the call that proves it is *mounted* (`handler.RegisterRoutes`) over the one
that proves it was merely constructed.

### The pattern that keeps working

**Run it, don't read it.** Defects that passed code review and failed
execution, across several sessions:

- an endpoint served subscriber IPs unauthenticated while every auth test passed
- the NFR harness reported a 100% error rate that was a daemon which never started
- a TLS test reported a downgrade that never happened
- a Sentinel config override silently never applied
- three components were built, tested, and never wired
- Patroni's bootstrap silently did not create the application database
  (found by running migrations against a real cluster, not by reading docs)
- RADIUS accounting acknowledged every record and stored none, with the
  accounting port unbound, while four features quietly read an empty table
- an accounting dedup test that passed while asserting the *wrong attribute*
  (NAS-Identifier as the session key) — the test and the bug agreed
- a captive-portal anti-oracle test that could not fail, because it compared
  two refusals that shared a MAC
- document retention of `8 * 365 * 24h`, two days short of eight calendar
  years, deleting GST records early in a way nobody would ever notice
- the JWT middleware answering `text/plain` while every handler answered
  JSON, making token expiry the one error a mobile client could not parse
- "Remove demo data" handling 3 of the 21 tables that can block it, so the
  first walkthrough action touching any of the other 18 wedged it for good —
  found by loading the demo data and clicking through it as a salesperson
  would, not by reading the SQL, which looked complete and had a comment
  explaining why those three were the ones that mattered
- two subscriber-facing routes that verified the *staff* JWT secret while
  every real portal token is signed with the portal one, so FR-ANN-002's
  banner feed and FR-NOTIF-013's push registration 401'd every customer on
  every deployment and had never once worked. Their tests passed by minting
  tokens with whichever key the route checked: a harness that uses one secret
  for two audiences cannot tell a route that checks the right key from one
  that checks the wrong one
- seventeen integration tests that had been failing since the vendor master
  landed (`aa0fc57`), because it made `CreateDeviceType` and `RecordPurchase`
  require a `VendorID` and nobody updated the callers still passing a
  free-text `Vendor:`. Nothing caught it for days: the `internal/db` suite
  takes twenty minutes, so it is run rarely, and the cost of running it is
  exactly why the breakage survived. Fixing them by call shape missed six —
  the multi-line literals and the `Purchase` ones — so the sweep was redone
  by *type*, which is the version that found all seventeen
- two code comments and a handoff note all saying the general ledger's
  auto-posting was "Phase 2, not implemented" while three event kinds had
  been posting for months. Each statement was narrowly true about its own
  file — no button, no route — and together they described a system that did
  not exist. I repeated the claim in a design document before checking, which
  is the part worth remembering: `grep "INSERT INTO gl_journal"` would have
  settled it in one command
- an open decision asking a person to choose a Redis Sentinel timeout, which
  had already been chosen and verified three months earlier and then stopped
  applying altogether when Redis was deleted from the system. The status
  report said both things at once — closed in one section, FAIL in its own
  summary table. A stale question costs more than a stale answer: somebody
  was going to spend a day reproducing it with a script that no longer exists
- a whole family of fan-out tests that pinned the announcement id to `0` so
  the segment query alone was under test, and in doing so could not fail when
  the list-or-segment decision broke and every segment announcement reached
  nobody. The id that makes a test precise can be the id that makes it blind;
  cover the real one too
- a console screen (Products & Charges, FR-BIL-022) whose handler, routes,
  role gate and template file were all correct and whose name was missing
  from `staffui.pageNames`, so the page answered 500 while the whole Go
  suite compiled and passed. `TestEveryPageTemplateIsRegistered` now
  compares the registry against the embedded `templates/` directory in both
  directions, which is the check that could not have been fooled

When a check could plausibly pass for the wrong reason, break it
deliberately and confirm it fails. And check *which* assertion the control
fired on: a control that fails on the first of several assertions has said
nothing about the rest.

The audit trail's append-only test (FR-OBS-006) ran four privilege checks
in one transaction. A failed statement aborts a Postgres transaction, so
once the UPDATE was denied, the DELETE and TRUNCATE assertions were passing
on "current transaction is aborted" rather than on "permission denied" —
and the negative control passed too, because it tripped the first check and
never reached them. Each statement now gets its own transaction and each
assertion requires the error text to say `permission denied`. Every negative control run so far has
found something — including two of the entries above, which were *test*
defects found only because the control was run.

---

## Where things are

| | |
|---|---|
| Roadmap and phasing | `specification_docs_v2/01_CRD_...` §1.11 |
| All 99 FRs | `specification_docs_v2/02_SRS_...` |
| Module designs | `specification_docs_v2/04_MDS_...` (§4.11 NAS, §4.12 PG HA, §4.13 SLA, §4.23 hotspot, §4.24 archival) |
| Captive portal | `internal/hotspot` → `/hotspot` (unauthenticated by design) |
| RADIUS accounting | `internal/radius/accounting.go` → `:1813` |
| Document archival | `internal/archive` → purge scanner in `cmd/radiusd` |
| Report export | `internal/reporting` → `/api/v1/reports` |
| Schema | `specification_docs_v2/06_DBD_...` |
| Infrastructure / HA topology | `specification_docs_v2/08_IDD_...` §8.2a |
| Incident runbook | `specification_docs_v2/12_OPS_...` |
| DoD scorecard, findings | `DOD_STATUS_REPORT.md` |
| Running/testing per persona | `TESTERS_MANUAL.md` |
| Subscriber portal | `internal/portalui` → `/ui` |
| Operations console | `internal/staffui` → `/staff` |
| Browser tests | `e2e/portal.spec.ts`, `e2e/staff.spec.ts` |
