package radius

import (
	"context"
	"net"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/rs/zerolog/log"
	"layeh.com/radius"
	"layeh.com/radius/rfc2865"
	"layeh.com/radius/rfc2866"
	"layeh.com/radius/rfc2869"
	"layeh.com/radius/rfc3162"
	"layeh.com/radius/rfc4818"
)

// RADIUS accounting — FR-AAA-003 | DDS §5.2.
//
// This is what writes subscriber_session_history, and almost everything that
// reads usage depends on it existing: the FUP scanner finds over-quota sessions
// there (FR-FUP-001), the CoA sender resolves which Acct-Session-Id to re-shape
// (FR-FUP-002), LEA answers "who held this IP at this time" from it
// (FR-OBS-003), and the subscriber portal draws its usage history from it.
//
// Until this file existed the daemon acknowledged Accounting-Requests and threw
// them away, so every one of those features read an empty table — each was
// individually correct and collectively inert.

var (
	radiusAcctProcessed = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "radius_acct_processed_total",
		Help: "Accounting requests persisted, by status type and outcome",
	}, []string{"status", "outcome"})
	// A session that stops or updates without a matching open row: the daemon
	// was down when it started, or the NAS is accounting for a session this
	// system never authorised. Either way the usage is lost, so it is worth a
	// number an operator can alert on rather than a silent no-op.
	radiusAcctUnmatched = promauto.NewCounter(prometheus.CounterOpts{
		Name: "radius_acct_unmatched_total",
		Help: "Interim/Stop records with no matching open session",
	})
	radiusAcctRestartClosed = promauto.NewCounter(prometheus.CounterOpts{
		Name: "radius_acct_nas_restart_sessions_closed_total",
		Help: "Sessions closed because their NAS sent Accounting-On or Accounting-Off",
	})
	radiusLiveSessionsRestored = promauto.NewCounter(prometheus.CounterOpts{
		Name: "radius_live_sessions_restored_total",
		Help: "Live-session rows put back by an Interim-Update for a session open in history",
	})
)

// NASRestartCloser closes the sessions a NAS held when it restarted.
// Optional, found on the AccountingStore by type assertion, so a store
// without it still records sessions. Satisfied by *db.FUPStore.
type NASRestartCloser interface {
	// CloseNASSessions closes every open session on nasIP that started at
	// or before by, recording by as when it stopped and cause as why, and
	// reports how many it closed.
	CloseNASSessions(ctx context.Context, nasIP string, by time.Time, cause string) (int64, error)
}

// AccountingStore persists the session lifecycle. Satisfied by *db.FUPStore.
//
// A session is named by its NAS and its Acct-Session-Id together. The id
// alone names nothing: RFC 2866 asks only that it match a session's Start
// to its Stop, MikroTik's is reported to restart after a reboot and to
// coincide between routers, and FreeRADIUS hashes the NAS into its own key
// for the same reason. Keyed on the id alone, a second NAS's session with
// the same id was never recorded, its usage was added to the first's
// subscriber, and its Stop closed their session.
type AccountingStore interface {
	// OpenSession must be idempotent on the NAS and session id: a NAS
	// retransmits an unacknowledged Start, and a duplicate open row would be
	// double-counted by the FUP scanner's SUM over open sessions.
	OpenSession(ctx context.Context, s SessionStart) error
	UpdateSessionOctets(ctx context.Context, ref SessionRef, inputOctets, outputOctets int64) (bool, error)
	StopSession(ctx context.Context, ref SessionRef, inputOctets, outputOctets int64, cause string) (bool, error)
}

// SessionRef names the session an Interim-Update or Stop is about.
//
// The NAS and the session id are the key. Username is the fallback for a
// NAS that names itself differently in different records (no
// NAS-IP-Address, and a source address that changed mid-session): when the
// NAS has no open row with the id, the record's own subscriber's open row
// with it is taken, and nobody else's, so a coinciding id on another NAS
// can still never be reached. A MAB session's User-Name is a MAC, which
// names no subscriber, so those match on the NAS alone.
type SessionRef struct {
	NASIP     string
	SessionID string
	Username  string
}

// SessionStart is what an Accounting-Start records about a session.
type SessionStart struct {
	SubscriberID int
	SessionID    string
	NASIP        string
	AssignedIP   string
	IPv6Prefix   string
	// DeviceMAC is the device behind the session, normalised
	// (NormaliseMAC): the MAC that authenticated, for MAC Auth Bypass, and
	// the Calling-Station-Id otherwise, which on PPPoE is the subscriber's
	// router. Empty when the NAS sent nothing MAC-shaped. It is what lets a
	// deactivated hotspot device's session be found and ended, and a router
	// redialling its own dropped session be told apart from a second
	// connection (migration 077).
	DeviceMAC string
	// MAB marks a session authenticated by MAC rather than by password.
	// Those are a subscriber's registered hotspot devices and do not count
	// towards their connection limit.
	MAB bool
}

// requestDeviceMAC is the Calling-Station-Id of a request, normalised, or
// "" when it is absent or not a MAC.
func requestDeviceMAC(r *radius.Request) string {
	mac, ok := NormaliseMAC(rfc2865.CallingStationID_GetString(r.Packet))
	if !ok {
		return ""
	}
	return mac
}

// GrantUsageDB meters a voucher-backed hotspot session.
//
// Separate from AccountingStore because these sessions cannot be written to
// subscriber_session_history at all: its subscriber_id is NOT NULL with a
// foreign key, and a voucher grant has no subscriber by design
// (chk_grant_has_exactly_one_source, migration 034). Without this the usage
// was simply discarded, which is why a voucher's data cap went unenforced.
//
// Satisfied by *db.HotspotStore.
type GrantUsageDB interface {
	RecordGrantUsage(ctx context.Context, mac, sessionID, nasIP string, bytesUsed int64) (bool, error)
}

// SetGrantUsageDB enables voucher-session metering (FR-HSP-001). Optional:
// without it, voucher sessions authenticate and are simply not metered, which
// is the behaviour before migration 035.
func (d *RadiusDaemon) SetGrantUsageDB(g GrantUsageDB) { d.grantUsageDB = g }

// SetAccountingStore enables session persistence.
//
// Optional, and its absence is loud rather than silent: without a store the
// daemon still acknowledges accounting (a NAS that gets no reply retransmits
// forever and eventually stops accounting altogether) but records nothing, and
// says so at startup.
func (d *RadiusDaemon) SetAccountingStore(s AccountingStore) { d.acctDB = s }

// handleAccounting persists one Accounting-Request.
//
// The NAS is acknowledged in every path, including failures. RADIUS accounting
// has no "try again later" response: a NAS whose Accounting-Request goes
// unanswered retransmits, and on repeated failure many implementations drop the
// record entirely or stop the session. Nothing recoverable is gained by
// withholding the ACK, so persistence problems are logged and counted here
// rather than pushed back onto the NAS.
//
// FR: FR-AAA-003 | DDS §5.2
func (d *RadiusDaemon) handleAccounting(ctx context.Context, w radius.ResponseWriter, r *radius.Request) {
	defer func() {
		w.Write(r.Response(radius.CodeAccountingResponse)) //nolint:errcheck,gosec
	}()

	statusType := rfc2866.AcctStatusType_Get(r.Packet)
	status := acctStatusLabel(statusType)

	// Accounting-On/Off carry no session: they say the NAS has booted, or is
	// about to go down, and so holds none of the sessions it had.
	if statusType == rfc2866.AcctStatusType_Value_AccountingOn ||
		statusType == rfc2866.AcctStatusType_Value_AccountingOff {
		d.acctNASRestart(ctx, r, statusType, status)
		return
	}

	// The real Acct-Session-Id (RFC 2866, attribute 44). An earlier version of
	// this handler read NAS-Identifier here — a per-device string, not a
	// per-session one — so every session on one NAS shared a key.
	sessionID := rfc2866.AcctSessionID_GetString(r.Packet)
	if sessionID == "" {
		// Without it there is nothing to key a session on, and guessing would
		// mean attributing usage to the wrong row.
		radiusAcctProcessed.WithLabelValues(status, "no_session_id").Inc()
		log.Warn().Str("nas", accountingNASIP(r)).
			Msg("radius: accounting request with no Acct-Session-Id — ignored")
		return
	}

	// Deduplication keyed on what actually identifies a retransmit: the same
	// session on the same NAS, the same record type, the same counters. The
	// previous key used NAS-Identifier — a per-device string, not a
	// per-session one — so two subscribers on one NAS could suppress each
	// other's records; and without the NAS, two NASes issuing one session id
	// could too, every Start carrying the same zero counters.
	//
	// Checked before the store, because a retransmit is a property of the packet
	// stream rather than of what happens to be persisting it: keeping the order
	// the other way made the dedup counter silently depend on whether a store
	// was configured.
	nasIP := accountingNASIP(r)
	inputOctets, outputOctets := acctOctets(r.Packet)
	dedupKey := "acct_dedup:" + nasIP + ":" + sessionID + ":" + status + ":" +
		strconv.FormatInt(inputOctets, 10) + ":" + strconv.FormatInt(outputOctets, 10)
	if d.acctDedup != nil {
		if isNew := d.acctDedup.TrySet(dedupKey, struct{}{}, 30*time.Second); !isNew {
			radiusDedupSkipped.Inc()
			return
		}
	}

	if d.acctDB == nil {
		radiusAcctProcessed.WithLabelValues(status, "no_store").Inc()
		return
	}

	// A voucher-backed hotspot session is metered on its grant instead, since
	// it has no subscriber row for session history to reference. Checked first
	// because for these the subscriber path below can only fail.
	if d.meterVoucherSession(ctx, r, sessionID, statusType, status, inputOctets+outputOctets) {
		return
	}

	ref := SessionRef{NASIP: nasIP, SessionID: sessionID, Username: rfc2865.UserName_GetString(r.Packet)}
	switch statusType {
	case rfc2866.AcctStatusType_Value_Start:
		d.acctStart(ctx, r, sessionID, status)
	case rfc2866.AcctStatusType_Value_InterimUpdate:
		d.acctUpdate(ctx, r, ref, status, inputOctets, outputOctets)
	case rfc2866.AcctStatusType_Value_Stop:
		d.acctStop(ctx, r, ref, status, inputOctets, outputOctets)
	default:
		radiusAcctProcessed.WithLabelValues(status, "ignored").Inc()
	}
}

// meterVoucherSession records usage against a voucher grant, reporting whether
// it took ownership of the record.
//
// Total octets rather than the two directions separately: a voucher's cap is a
// single volume, and splitting it would invite the question of which direction
// the cap applies to when the answer is both.
func (d *RadiusDaemon) meterVoucherSession(ctx context.Context, r *radius.Request,
	sessionID string, statusType rfc2866.AcctStatusType, status string, totalOctets int64,
) bool {
	if d.grantUsageDB == nil {
		return false
	}
	mac, isMAC := NormaliseMAC(rfc2865.UserName_GetString(r.Packet))
	if !isMAC {
		return false
	}
	// Only sessions with no subscriber behind them. A MAB session for a
	// registered device belongs to a subscriber and is metered the ordinary
	// way, so that FUP throttles it rather than this path disconnecting it.
	if d.mabDB != nil {
		nasID := 0
		if d.nasResolver != nil {
			nasID = d.nasResolver.ResolveAddr(r.RemoteAddr).ID
		}
		sub, err := d.mabDB.AuthorizeMAC(ctx, mac, nasID)
		if err != nil {
			return false
		}
		if sub != nil && sub.ID != 0 {
			return false
		}
	}

	matched, err := d.grantUsageDB.RecordGrantUsage(ctx, mac, sessionID, accountingNASIP(r), totalOctets)
	if err != nil {
		radiusAcctProcessed.WithLabelValues(status, "error").Inc()
		log.Error().Err(err).Str("mac", mac).Msg("radius: voucher session metering failed")
		return true
	}
	if !matched {
		// No live grant for this MAC. For an Interim-Update or Stop that is
		// not evidence of a voucher session at all: nothing authorises the
		// MAC *now*, which is also what a subscriber's own device looks like
		// after its registration is deactivated, or after their captive-portal
		// grant expires, mid-session. Those sessions are in session history,
		// keyed by Acct-Session-Id, and claiming the record here used to drop
		// every update and the Stop: the row stayed open for good, the
		// subscriber looked online forever, and the device's usage stopped
		// counting towards their fair-use cap. The session-id path decides
		// instead, and counts it unmatched itself if it has no row either.
		if statusType != rfc2866.AcctStatusType_Value_Start {
			return false
		}
		// A Start for a MAC with no live grant: the voucher expired or was
		// revoked before the session began. Counted rather than silently
		// dropped, since a rising number here means sessions are outliving
		// their authorisation.
		radiusAcctUnmatched.Inc()
		radiusAcctProcessed.WithLabelValues(status, "unmatched").Inc()
		return true
	}
	radiusAcctProcessed.WithLabelValues(status, "metered_voucher").Inc()
	return true
}

func (d *RadiusDaemon) acctStart(ctx context.Context, r *radius.Request, sessionID, status string) {
	sub, mabMAC, ok := d.resolveAccountingSubscriber(ctx, r)
	if !ok {
		radiusAcctProcessed.WithLabelValues(status, "unresolved_subscriber").Inc()
		return
	}

	start := sessionStart(r, sub, mabMAC, sessionID)
	if err := d.acctDB.OpenSession(ctx, start); err != nil {
		radiusAcctProcessed.WithLabelValues(status, "error").Inc()
		log.Error().Err(err).Str("session_id", sessionID).Int("subscriber_id", sub.ID).
			Msg("radius: accounting start persist failed")
		return
	}
	radiusAcctProcessed.WithLabelValues(status, "persisted").Inc()

	// Live session tracking (DDS §5.9, IDD §8.4) is a read surface for the
	// health endpoint and the portal's live-usage panel, not the accounting
	// record of truth — a failure here is logged, not retried or treated as
	// the accounting request failing.
	if d.liveSessions != nil {
		if err := d.liveSessions.Put(ctx, liveSession(sub, start, time.Time{})); err != nil {
			log.Warn().Err(err).Str("session_id", sessionID).Msg("radius: live session tracking failed")
		}
	}
}

// sessionStart is what an Accounting-Start, or an Interim-Update restoring a
// live row, says about the session.
func sessionStart(r *radius.Request, sub *Subscriber, mabMAC, sessionID string) SessionStart {
	start := SessionStart{
		SubscriberID: sub.ID, SessionID: sessionID, NASIP: accountingNASIP(r),
		AssignedIP: framedIP(r.Packet), IPv6Prefix: framedIPv6Prefix(r.Packet),
		DeviceMAC: requestDeviceMAC(r),
	}
	if mabMAC != "" {
		// The MAC that authenticated is the device, whatever else the NAS
		// put in Calling-Station-Id.
		start.DeviceMAC, start.MAB = mabMAC, true
	}
	return start
}

// liveSession is the live-session row for a session; a zero startedAt means
// now.
func liveSession(sub *Subscriber, start SessionStart, startedAt time.Time) LiveSession {
	const bytesPerGB = 1024 * 1024 * 1024
	return LiveSession{
		SessionID:    start.SessionID,
		SubscriberID: sub.ID,
		NasIP:        start.NASIP,
		AssignedIP:   start.AssignedIP,
		BytesTotal:   int64(sub.VolumeGB) * bytesPerGB,
		SpeedProfile: sub.RateLimitStr,
		FUPThrottled: sub.FUPActive,
		DeviceMAC:    start.DeviceMAC,
		MAB:          start.MAB,
		StartedAt:    startedAt,
	}
}

func (d *RadiusDaemon) acctUpdate(ctx context.Context, r *radius.Request, ref SessionRef, status string, in, out int64) {
	sessionID := ref.SessionID
	matched, err := d.acctDB.UpdateSessionOctets(ctx, ref, in, out)
	if err != nil {
		radiusAcctProcessed.WithLabelValues(status, "error").Inc()
		log.Error().Err(err).Str("session_id", sessionID).Msg("radius: interim update persist failed")
		return
	}
	if !matched {
		radiusAcctUnmatched.Inc()
		radiusAcctProcessed.WithLabelValues(status, "unmatched").Inc()
		return
	}
	radiusAcctProcessed.WithLabelValues(status, "persisted").Inc()

	if d.liveSessions != nil {
		found, err := d.liveSessions.UpdateOctets(ctx, ref, in, out)
		if err != nil {
			log.Warn().Err(err).Str("session_id", sessionID).Msg("radius: live session update failed")
			return
		}
		if !found {
			d.restoreLiveSession(ctx, r, ref, in, out)
		}
	}
}

// restoreLiveSession puts back the live row of a session that session
// history has open (the Interim-Update matched it) and the live table does
// not.
//
// Nothing else would: a row is only ever written at Accounting-Start. One
// goes missing while its session runs on when the staleness sweep removes it
// after 30 minutes without updates (a backhaul outage between a NAS and this
// server, or radiusd or PostgreSQL down that long), when a restore brings
// back an older table, or when the write at Start failed. The subscriber
// then read as offline on the dashboard, the directory, the Sessions screen
// and the portal until they reconnected, which on always-on PPPoE can be
// weeks. The row is rebuilt as Start builds it, dated from Acct-Session-Time
// when the NAS sends one.
func (d *RadiusDaemon) restoreLiveSession(ctx context.Context, r *radius.Request, ref SessionRef, in, out int64) {
	sub, mabMAC, ok := d.resolveAccountingSubscriber(ctx, r)
	if !ok {
		return
	}
	startedAt := time.Time{}
	if secs, err := rfc2866.AcctSessionTime_Lookup(r.Packet); err == nil {
		startedAt = time.Now().Add(-time.Duration(secs) * time.Second)
	}
	if err := d.liveSessions.Put(ctx, liveSession(sub, sessionStart(r, sub, mabMAC, ref.SessionID), startedAt)); err != nil {
		log.Warn().Err(err).Str("session_id", ref.SessionID).Msg("radius: live session restore failed")
		return
	}
	if _, err := d.liveSessions.UpdateOctets(ctx, ref, in, out); err != nil {
		log.Warn().Err(err).Str("session_id", ref.SessionID).Msg("radius: live session restore failed")
		return
	}
	radiusLiveSessionsRestored.Inc()
}

func (d *RadiusDaemon) acctStop(ctx context.Context, r *radius.Request, ref SessionRef, status string, in, out int64) {
	sessionID := ref.SessionID
	matched, err := d.acctDB.StopSession(ctx, ref, in, out, terminateCause(r.Packet))
	if err != nil {
		radiusAcctProcessed.WithLabelValues(status, "error").Inc()
		log.Error().Err(err).Str("session_id", sessionID).Msg("radius: accounting stop persist failed")
		return
	}
	if !matched {
		radiusAcctUnmatched.Inc()
		radiusAcctProcessed.WithLabelValues(status, "unmatched").Inc()
		return
	}
	radiusAcctProcessed.WithLabelValues(status, "persisted").Inc()

	if d.liveSessions != nil {
		if err := d.liveSessions.DeleteBySessionID(ctx, ref); err != nil {
			log.Warn().Err(err).Str("session_id", sessionID).Msg("radius: live session cleanup failed")
		}
	}
}

// terminateCause names the record's Acct-Terminate-Cause, or "" when it has
// none. The attribute's own String gives "AcctTerminateCause(0)" for a
// missing one, which is what used to be stored, and shown under "Ended
// because", for every Stop that did not say.
func terminateCause(p *radius.Packet) string {
	cause, err := rfc2866.AcctTerminateCause_Lookup(p)
	if err != nil {
		return ""
	}
	return cause.String()
}

// acctNASRestart closes the sessions a NAS had open when it sent
// Accounting-On (it has booted, so it holds none) or Accounting-Off (it is
// going down, so it is about to hold none).
//
// Their Accounting-Stops are never coming, and nothing else closed them, so
// every subscriber on a NAS that lost power stayed open in session history
// for good: the FUP scanner went on summing their last counters, throttles
// and disconnects were sent to sessions that no longer existed, and each row
// counted against the subscriber's connection limit.
//
// Only sessions that started before the NAS sent the record are closed; a
// later one is a session it granted since booting. The NAS's Event-Timestamp
// is not used to tell when that was: Accounting-On goes out at boot, before a
// router with no battery-backed clock has set its time, so it can be years
// out. Acct-Delay-Time, how long the NAS has been trying to deliver the
// record, is relative and does not depend on its clock.
//
// A NAS that sends its sessions' Stops after its Accounting-Off finds them
// closed already: those count as unmatched, and the rows keep their last
// interim counters. Stops normally come first, and closing on Off is what
// FreeRADIUS does too; the alternative, waiting for the next Accounting-On,
// leaves the rows open for as long as the NAS is down.
//
// The live_sessions cache is left alone: its readers ignore a row with no
// update for SessionTTL, and a redial from the same device replaces it.
func (d *RadiusDaemon) acctNASRestart(ctx context.Context, r *radius.Request, statusType rfc2866.AcctStatusType, status string) {
	closer, ok := d.acctDB.(NASRestartCloser)
	if !ok {
		radiusAcctProcessed.WithLabelValues(status, "no_store").Inc()
		return
	}
	nasIP := accountingNASIP(r)
	if nasIP == "" {
		radiusAcctProcessed.WithLabelValues(status, "no_nas").Inc()
		return
	}
	sent := time.Now().Add(-time.Duration(rfc2866.AcctDelayTime_Get(r.Packet)) * time.Second)
	cause := terminateCause(r.Packet)
	if cause == "" {
		// RFC 2866 §5.10's names: Admin-Reboot is "ending service on the NAS,
		// for example prior to rebooting", which is what Accounting-Off says.
		cause = rfc2866.AcctTerminateCause_Value_NASReboot.String()
		if statusType == rfc2866.AcctStatusType_Value_AccountingOff {
			cause = rfc2866.AcctTerminateCause_Value_AdminReboot.String()
		}
	}
	closed, err := closer.CloseNASSessions(ctx, nasIP, sent, cause)
	if err != nil {
		radiusAcctProcessed.WithLabelValues(status, "error").Inc()
		log.Error().Err(err).Str("nas", nasIP).Str("status", status).
			Msg("radius: closing the sessions of a restarted NAS failed")
		return
	}
	radiusAcctProcessed.WithLabelValues(status, "persisted").Inc()
	radiusAcctRestartClosed.Add(float64(closed))
	log.Info().Str("nas", nasIP).Str("status", status).Int64("closed", closed).
		Msg("radius: NAS restarted; closed the sessions it held")
}

// resolveAccountingSubscriber maps the record's User-Name to the subscriber
// it belongs to.
//
// Two shapes arrive, matching the two ways a session can have been authorised.
// A MAC-shaped User-Name came from MAC Auth Bypass (FR-HSP-002) and resolves
// through the same hotspot lookup that authorised it; anything else is an
// ordinary subscriber username. Checking MAC first mirrors handleAuth, so a
// session is accounted against the identity that actually authenticated it.
//
// Returns the full Subscriber, not just its id: acctStart's live-session
// write needs RateLimitStr/FUPActive, and this lookup already has them in
// hand — a second query just to re-fetch fields already read here would be
// wasted work on every Accounting-Start. Also returns the MAC when the
// session was authorised through MAC Auth Bypass, and "" otherwise.
func (d *RadiusDaemon) resolveAccountingSubscriber(ctx context.Context, r *radius.Request) (*Subscriber, string, bool) {
	username := rfc2865.UserName_GetString(r.Packet)
	if username == "" {
		return nil, "", false
	}

	if mac, isMAC := NormaliseMAC(username); isMAC && d.mabDB != nil {
		nasID := 0
		if d.nasResolver != nil {
			nasID = d.nasResolver.ResolveAddr(r.RemoteAddr).ID
		}
		sub, err := d.mabDB.AuthorizeMAC(ctx, mac, nasID)
		if err != nil {
			log.Error().Err(err).Str("mac", mac).Msg("radius: accounting MAC lookup failed")
			return nil, "", false
		}
		// A voucher-backed grant resolves to id 0 by construction: it has no
		// subscriber row (chk_grant_has_exactly_one_source, migration 034), so
		// there is nothing for session history's foreign key to point at. Those
		// sessions are unrecorded, which is also why a voucher's data cap cannot
		// be enforced yet.
		if sub == nil || sub.ID == 0 {
			return nil, "", false
		}
		return sub, mac, true
	}

	sub, err := d.db.GetSubscriberByUsername(ctx, username)
	if err != nil || sub == nil {
		if err != nil {
			log.Error().Err(err).Str("username", username).Msg("radius: accounting subscriber lookup failed")
		}
		return nil, "", false
	}
	return sub, "", true
}

// acctDedupSize reports how many live accounting-dedup entries are held.
// Test-facing: TestFR_AAA_003_RetransmitIsDedupedPerSession asserts one key
// per distinct record, which is the property that broke when the key was
// NAS-Identifier rather than per-session.
func (d *RadiusDaemon) acctDedupSize() int {
	if d.acctDedup == nil {
		return 0
	}
	return d.acctDedup.Len()
}

// acctOctets returns total input and output bytes for the record.
//
// Gigawords are not optional decoration. Acct-Input-Octets is a 32-bit counter
// that wraps every 4 GiB, and the NAS reports each wrap in Acct-Input-Gigawords
// (RFC 2869 §5.1). Reading only the low word makes a subscriber's usage appear
// to reset every 4 GiB — which would break FUP enforcement precisely for the
// heavy users it exists to catch, and in the direction that never triggers it.
func acctOctets(p *radius.Packet) (input, output int64) {
	input = int64(rfc2869.AcctInputGigawords_Get(p))<<32 | int64(rfc2866.AcctInputOctets_Get(p))
	output = int64(rfc2869.AcctOutputGigawords_Get(p))<<32 | int64(rfc2866.AcctOutputOctets_Get(p))
	return input, output
}

// accountingNASIP prefers the NAS-IP-Address the device reports, falling back
// to the source address of the packet.
//
// The attribute is what the NAS calls itself and is what CoA must be sent back
// to; behind NAT the packet's source address may be something else entirely,
// so a CoA aimed at it would arrive nowhere.
func accountingNASIP(r *radius.Request) string {
	if ip := rfc2865.NASIPAddress_Get(r.Packet); ip != nil {
		return ip.String()
	}
	if r.RemoteAddr == nil {
		return ""
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr.String()); err == nil {
		return host
	}
	return r.RemoteAddr.String()
}

// framedIP returns the address assigned to the subscriber, or "" when the NAS
// did not supply one. It is what LEA lookups resolve against, so an absent
// value is left empty rather than guessed.
func framedIP(p *radius.Packet) string {
	if ip := rfc2865.FramedIPAddress_Get(p); ip != nil {
		return ip.String()
	}
	return ""
}

// framedIPv6Prefix returns the IPv6 prefix a NAS reports for this session,
// in CIDR form, or "" when the session is IPv4-only.
//
// Two attributes carry one, and which a NAS sends depends on how it hands
// out addresses. Delegated-IPv6-Prefix (RFC 4818) is the prefix routed to
// the subscriber's own router for it to sub-delegate on the LAN, which on a
// residential broadband service is the one that identifies the customer's
// whole network. Framed-IPv6-Prefix (RFC 3162) is the prefix on the access
// link itself. Delegated is preferred where both appear, because it is the
// range the subscriber's devices actually appear from - the one an
// address in a law-enforcement request would fall inside.
//
// FR-NET-003 | DBD §6.2
func framedIPv6Prefix(p *radius.Packet) string {
	if pfx := rfc4818.DelegatedIPv6Prefix_Get(p); pfx != nil {
		return pfx.String()
	}
	if pfx := rfc3162.FramedIPv6Prefix_Get(p); pfx != nil {
		return pfx.String()
	}
	return ""
}

// acctStatusLabel names a status type for metrics, keeping the label set
// bounded — an unrecognised type from an exotic NAS must not create a new
// time series per value.
func acctStatusLabel(t rfc2866.AcctStatusType) string {
	switch t {
	case rfc2866.AcctStatusType_Value_Start:
		return "start"
	case rfc2866.AcctStatusType_Value_InterimUpdate:
		return "interim"
	case rfc2866.AcctStatusType_Value_Stop:
		return "stop"
	case rfc2866.AcctStatusType_Value_AccountingOn:
		return "on"
	case rfc2866.AcctStatusType_Value_AccountingOff:
		return "off"
	default:
		return "other"
	}
}
