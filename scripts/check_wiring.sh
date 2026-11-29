#!/usr/bin/env bash
# check_wiring.sh — every long-running component must be reachable from a
# binary, not just from tests.
#
# This exists because three components shipped complete, correct and fully
# tested with no caller anywhere outside tests:
#
#   TransitionDunning   nobody was reminded to pay, nobody was ever suspended
#   ReconcileJob        no revenue snapshot, no ledger variance, ever
#   TMPL-002..007       templates registered, nothing dispatched them
#
# None of that failed a test, because nothing was wrong — there was simply
# nothing there to fail. The suite was green, coverage was reported, and the
# features did not run. A checklist item that reads "is it tested" cannot
# catch this; only asking "is it called" can.
#
# Usage:
#   ./scripts/check_wiring.sh          # report and exit non-zero on findings
#   ./scripts/check_wiring.sh --list   # list what is checked, then report
#
# Exit 0 = every tracked component has a production caller.

set -uo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$REPO_ROOT"

RED='\033[0;31m'; GREEN='\033[0;32m'; YELLOW='\033[0;33m'; BOLD='\033[1m'; NC='\033[0m'
FAILURES=0

pass() { printf "${GREEN}[WIRED]${NC}  %s\n" "$1"; }
fail() { printf "${RED}[UNWIRED]${NC} %s\n" "$1"; FAILURES=$((FAILURES + 1)); }
info() { printf "${YELLOW}[....]${NC}  %s\n" "$1"; }

# Constructors and entry points that only make sense if something runs them.
# A component belongs here when "nobody calls it" is a silent production
# outage rather than dead code a linter would flag.
COMPONENTS=(
    "NewScanner:FUP scanner (throttles subscribers over quota)"
    "NewDeadLetterMonitor:dead-letter monitor (surfaces stuck tasks)"
    "NewDunningScanner:dunning scanner (reminders and suspensions)"
    "NewRecurringBillingScanner:auto-renewal scanner (charges from wallet balance)"
    "NewReconcileScheduler:nightly revenue reconciliation"
    "NewDunningNoticeHandler:dunning notification worker"
    "NewPaymentReceiptHandler:payment receipt worker"
    "NewWarningHandler:80% FUP warning worker"
    "NewUpdateHandler:ticket status-change notification worker"
    "NewCoAHandler:CoA worker (applies rate limits)"
    "NewPoDHandler:PoD worker (disconnects sessions)"
    "NewVerifierCache:RADIUS fast-verifier cache"
    "NewSubscriberCache:RADIUS subscriber cache"
    "NewResolver:multi-vendor NAS attribute/secret resolver"
    "NewSLAScanner:SLA breach scanner (helpdesk deadlines)"
    "NewRefreshScanner:reporting view refresh (keeps mv_ticket_resolution current)"
    # Tracks the mount, not the constructor. Constructing the handler proves
    # nothing on its own — an unmounted captive portal is built, tested, and
    # serves no route, which is this script's whole subject. Matching the
    # method call covers both, since it can only be called on a handler that
    # was constructed. It does depend on the variable's name in cmd/api, which
    # is the right direction to be brittle in: a rename fails loudly here
    # rather than passing silently while nothing is served.
    "hotspotHandler.RegisterRoutes:captive portal (walled-garden voucher and login pages)"
    # Not merely a dependency of the above: with no limiter constructed, every
    # redemption answers 503 by design, so an unwired limiter is a silently
    # dead captive portal rather than an unmetered one.
    "hotspot.NewLimiter:captive-portal attempt limiter (bounds voucher guessing)"
    # The canonical instance of what this script is for. StartSession,
    # UpdateSessionOctets and StopSession were written, tested and correct, and
    # nothing called them — so subscriber_session_history stayed empty and FUP
    # enforcement, CoA targeting, LEA lookups and portal usage all read no rows
    # while their own tests passed.
    "daemon.SetAccountingStore:RADIUS accounting persistence (writes subscriber_session_history)"
    # Retention that nothing enforces is worse than none: retain_until would
    # record the date each document should have been deleted while it sat there,
    # which under the DPDP Act is a violation the system documented against
    # itself.
    "archive.NewPurgeScanner:document retention purge (deletes archives past retain_until)"
    # FR-NET-008's off-machine copy. Tracked because a storage backend nobody
    # selects is the same failure this file exists for: the S3 driver could be
    # complete and tested while every deployment silently kept writing to the
    # local disk, which is not disaster recovery. NewStore is what chooses,
    # so it is the call that proves the backend is reachable at all.
    "archive.NewStore:archival backend selection, local or S3 (FR-NET-008)"
    # data_cap_bytes sat unread for a release: a voucher sold as "1 GB" was
    # limited only by its duration. Nothing else can enforce it, because
    # voucher sessions have no subscriber row for the FUP scanner to find.
    "hotspot.NewQuotaScanner:voucher data-cap enforcement (ends exhausted hotspot sessions)"
    # FR-OBS-005. The requirement is a proactive alert, so a monitor nobody
    # runs satisfies nothing at all.
    "NewAuthFailureMonitor:per-NAS RADIUS auth failure alerting (FR-OBS-005)"
    # A setter, not a component, and tracked for the reason the Sentinel
    # config override is a cautionary tale: unset, the auto-renewal scanner
    # falls back to billing.DefaultHomeState ("TN") and silently taxes every
    # invoice line of a non-Tamil-Nadu operator as interstate. The total is
    # identical either way, which is exactly why nobody would notice — only
    # the destination of the money is wrong, and only on the GST return.
    #
    # Qualified with the variable in cmd/radiusd, like
    # daemon.SetAccountingStore above, and necessarily so: the exclusion
    # below is `func <symbol>(`, which does not match a *method*
    # declaration (`func (s *RecurringBillingScanner) SetGSTHomeState(`).
    # Unqualified, the declaration itself counts as a caller and the check
    # passes with nothing wired — confirmed by deleting the call and
    # watching it still report WIRED.
    "autoRenewalScanner.SetGSTHomeState:supplier state for per-line GST on renewals (FR-BIL-022)"
    # FR-BIL-023. A renewal that moves a subscriber to a new plan has to
    # drop their cached auth record, or RADIUS keeps serving the plan they
    # just left until the entry expires — the upgrade they paid for simply
    # not arriving, with nothing anywhere reporting a problem.
    "autoRenewalScanner.SetSubscriberCache:auth-cache invalidation after a scheduled plan change (FR-BIL-023)"
    # Unset, a plan change asks only the live-session cache whether there
    # is a session to re-rate, and a session the cache has aged out (a NAS
    # sending no interim updates, a backhaul outage) keeps the old plan's
    # speed until it reconnects. Nothing reports that either.
    "autoRenewalScanner.SetOpenSessions:session history for the plan-change CoA (FR-BIL-023)"
    # FR-OBS-006. Unwired, middleware.Audit keeps writing its log line and
    # the append-only table stays empty — the feature looks present (the
    # screen renders, the migration applied) and records nothing. Nothing
    # fails, which is exactly why this needs a wiring check rather than a
    # test.
    "middleware.SetAuditSink:audit persistence to the append-only trail (FR-OBS-006)"
    # FR-NET-004. Two halves, both silent if unwired: without the logger
    # the daemon authenticates exactly as before and records nothing, and
    # without the purge the table grows until it is the largest thing in
    # the database. Neither failure announces itself.
    "daemon.SetAuthLogger:authentication attempt logging (FR-NET-004)"
    "NewAuthLogPurgeScanner:bounded retention for the authentication log (FR-NET-004)"
    # FR-PAY-001. The webhook side is wired through HandlerDeps and would
    # fail a compile if absent; the portal's order side is a setter, and
    # unwired it silently records nothing — so a subscriber who could not
    # pay leaves no trace, which is the case the log exists for.
    "portalHandler.SetGatewayLogger:gateway order logging from the portal (FR-PAY-001)"
    # Bandwidth profiles (FR-CAT-002). The console screen and the API service
    # layer both compile with no store wired, and the screen then answers a
    # readable 503 — so an unwired store is a feature that looks present and
    # does nothing, which is exactly what this script is for.
    "CreateBandwidthProfile:bandwidth profile management from the console (FR-CAT-002)"
    # Per-plan reply attributes (FR-CAT-004). The resolver loads these on its
    # periodic refresh, and if that load were dropped the attributes would
    # still be creatable, listable and validated against the dictionary while
    # reaching no router at all — which is the exact shape of defect this
    # script exists to catch.
    "ListEnabledReplyAttributes:per-plan RADIUS reply attribute loading (FR-CAT-004)"
    # Multi-tier fair-use policies (FR-CAT-003). The console screen and the
    # API service layer both compile with no store wired and the screen then
    # answers a readable 503, so an unwired store is a feature that looks
    # present and does nothing. The scanner's own side is covered by the
    # FUPQuerier interface, which will not compile without it.
    "SaveFUPPolicy:fair-use policy management from the console (FR-CAT-003)"
    # Field payment collection (FR-COL-001). The screen and the API service
    # layer both compile with no store wired and the screen answers a
    # readable 503, so an unwired store is a round nobody can work. The
    # scoped-write check lives behind the same store, so losing it would
    # also lose the assignment-as-permission rule.
    "ListCollectionRound:field collection rounds from the console (FR-COL-001)"
    # Archived-document retrieval (FR-DOC-003). This is the component the
    # check exists for: internal/archive has had Retrieve with verify-on-read
    # since FR-DOC-001, fully unit-tested, and it had no production caller at
    # all — NFR-DUR-002's gap stayed open while the code to close it sat
    # there. Only the purge sweep was wired, so the archive could delete
    # documents and never read one back.
    "RetrieveSubscriberDocument:archived document retrieval with checksum verification (FR-DOC-003)"

    # Named subscriber groups (FR-GRP-001). Three entries rather than one,
    # because the requirement is that a group filters lists, announcements
    # AND reports, and each of those is a separate call site. A group that
    # could be created and never used as a filter would satisfy none of
    # them while every unit test passed.
    "ListSubscriberGroups:named subscriber groups offered as a filter (FR-GRP-001)"
    "AddToGroup:subscribers placed in a named group (FR-GRP-001)"
    "SubscriberRoster:the group-filterable subscriber roster report (FR-GRP-001)"

    # The report catalogue (FR-RPT-004). Two entries stand in for the nine
    # new reports: Catalogue() is what the console groups and filters, so a
    # catalogue nobody reads would mean the screen had been built some other
    # way, and one query from the set proves the reports are reachable rather
    # than only defined. The rest are held to the catalogue by
    # TestFR_RPT_004_EveryCatalogueEntryIsServedByEveryPath, which is a
    # stronger guarantee than a caller grep: it checks every entry, not
    # whether one symbol is mentioned. Areas rather than Catalogue: the
    # console reaches the table through Areas/InArea, and Catalogue's own
    # callers are inside the package where this grep (which looks for the
    # qualified "reporting.X(") cannot see them.
    "reporting.Areas:the report catalogue grouping the console index (FR-RPT-004)"
    "ExpiringSubscribers:the renewal call list, as one of the nine new reports (FR-RPT-004)"

    # Subscriber ticket ratings (FR-SUP-004). The write path only: the read
    # side is a column on a row every ticket query already fetches, so it
    # cannot be unwired without the queries themselves failing. The write is
    # the part that could exist with no caller — a rating form nobody can
    # reach is a feature that looks built and collects nothing.
    "RateTicket:subscribers rating their own resolved tickets (FR-SUP-004)"

    # The shared vendor master (FR-INV-004). Three symbols, because the
    # requirement has three halves that can each be built and left
    # unreachable, and two of them would look finished from the other.
    #
    # AddVendor is the console and API write path: without a caller, the
    # master exists and nothing can be put in it.
    #
    # PickableVendors is the dropdown the Inventory and Procurement forms
    # read. This is the one that would hide: a vendor master nobody can pick
    # from leaves those forms with an empty select and no way to record a
    # purchase at all, while every vendor test still passes.
    #
    # ResolveVendorByName is the JSON API's compatibility path for a client
    # still sending a vendor name. Unwired, such a client gets "vendor_id is
    # required" and no amount of testing the resolver notices.
    "AddVendor:adding a supplier to the shared vendor master (FR-INV-004)"
    "PickableVendors:the supplier dropdown on the Inventory and Procurement forms (FR-INV-004)"
    "ResolveVendorByName:resolving a legacy vendor name against the master (FR-INV-004)"

    # Captive-portal branding (FR-HSP-004). NewBrandingCache is what puts the
    # saved branding in front of the portal: without a caller the console
    # saves, the audit trail records it, and every visitor still sees the
    # default page — the failure the screen's own preview would not reveal,
    # since the preview reads the store directly. RenderPreview is that
    # preview, which is the operator's only way to check their work before a
    # customer sees it.
    "NewBrandingCache:the saved branding reaching the captive portal (FR-HSP-004)"
    "RenderPreview:the console's preview of the branded captive portal (FR-HSP-004)"

    # NAS interface traffic (FR-NET-006). The poller is the half nothing in
    # the console would reveal missing: the screens, the settings form and
    # every store test work with no poller at all, and every router would
    # simply sit at "waiting for first poll" forever. buildChart is the graph
    # itself, which the requirement names.
    "nastraffic.NewPoller:the SNMP poller recording NAS interface traffic (FR-NET-006)"
    "buildChart:the interface traffic graph on the console (FR-NET-006)"
)

if [ "${1:-}" = "--list" ]; then
    printf "${BOLD}Components checked for a production caller:${NC}\n"
    for entry in "${COMPONENTS[@]}"; do
        printf "  %-26s %s\n" "${entry%%:*}" "${entry#*:}"
    done
    echo ""
fi

printf "${BOLD}== Wiring check ==${NC}\n"

for entry in "${COMPONENTS[@]}"; do
    symbol="${entry%%:*}"
    description="${entry#*:}"

    # A caller counts only if it is production code: not a _test.go file, not
    # the declaration itself, and not a doc comment mentioning the name.
    #
    # The optional `(receiver)` group matters: without it, `func <symbol>(`
    # misses a *method* declaration, so an entry naming a method without a
    # receiver variable counted its own declaration as a caller and
    # reported WIRED with nothing wired at all. Found by deleting a real
    # call and watching the check still pass.
    callers=$(grep -rn --include="*.go" "\b${symbol}(" cmd/ internal/ 2>/dev/null \
        | grep -v "_test\.go:" \
        | grep -vE ":[0-9]+:\s*//" \
        | grep -vE "func (\([^)]*\) )?${symbol}\(" \
        | wc -l)

    if [ "$callers" -gt 0 ]; then
        pass "$(printf '%-26s %s' "$symbol" "$description")"
    else
        fail "$(printf '%-26s %s' "$symbol" "$description")"
        # Show where it IS referenced, which is usually tests only — that is
        # the shape of the bug and makes the report actionable rather than
        # merely accusatory.
        grep -rn --include="*.go" "\b${symbol}(" cmd/ internal/ 2>/dev/null \
            | grep -vE "func ${symbol}\(" | head -3 | sed 's/^/           /'
    fi
done

echo ""
if [ "$FAILURES" -eq 0 ]; then
    printf "${GREEN}WIRING OK${NC} — every tracked component has a caller outside tests\n"
    exit 0
fi
printf "${RED}WIRING FAIL${NC} — %d component(s) are built and tested but never run\n" "$FAILURES"
printf "Add the caller, or delete the component. A third option — leaving it\n"
printf "wired to nothing while its tests pass — is what this check exists to stop.\n"
exit 1
