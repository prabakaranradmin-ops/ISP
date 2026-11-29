package db

import (
	"context"
	"fmt"
	"time"

	"github.com/maaransoft/isp-bss-oss/internal/api"
	"github.com/maaransoft/isp-bss-oss/internal/billing"
	"github.com/maaransoft/isp-bss-oss/internal/fup"
	"github.com/maaransoft/isp-bss-oss/internal/radius"
)

// FUPStore serves the FUP scanner, the CoA/PoD senders, admin session control
// and LEA lookups — all of it reads or writes subscriber_session_history, so
// keeping them on one store avoids splitting closely related queries across
// types for no structural reason.
// Satisfies fup.FUPQuerier, fup.CoAQuerier, api.SessionController,
// api.LEAQuerier and api.LEAAuditRecorder.
type FUPStore struct{ pool dbPool }

var (
	_ fup.FUPQuerier         = (*FUPStore)(nil)
	_ fup.CoAQuerier         = (*FUPStore)(nil)
	_ api.SessionController  = (*FUPStore)(nil)
	_ api.LEAQuerier         = (*FUPStore)(nil)
	_ api.LEAAuditRecorder   = (*FUPStore)(nil)
	_ radius.AccountingStore = (*FUPStore)(nil)
)

// liveSessionUsage aggregates octets across every open session a subscriber has,
// since a reconnect opens a new row while the quota is per billing cycle.
const liveSessionUsage = `
	SELECT h.subscriber_id,
	       MAX(host(h.nas_ip_address)) AS nas_ip,
	       SUM(h.input_octets + h.output_octets) AS bytes_used
	FROM subscriber_session_history h
	WHERE h.stop_time IS NULL
	GROUP BY h.subscriber_id`

// GetSessionsAtWarning returns online subscribers who have crossed pct of their
// quota but have not yet breached it.
//
// The upper bound matters: a subscriber past 100% belongs to the breach path,
// and warning them about approaching a limit they have already hit would be wrong.
func (s *FUPStore) GetSessionsAtWarning(ctx context.Context, pct int) ([]fup.SessionStats, error) {
	if pct <= 0 || pct >= 100 {
		pct = fup.FUPWarningPct
	}
	// The threshold warned against is the plan's policy's FIRST tier
	// (FR-CAT-003), not its hardest and not the plan's legacy column. The
	// first tier is where the subscriber's speed actually changes, so it is
	// the number 80% of means anything; warning at 80% of the hardest tier
	// would arrive long after they had already been throttled twice. A plan
	// with no policy keeps using its own column, as before.
	//
	// Top-ups shift the threshold up, so somebody who has bought their way
	// clear is not warned about a limit they are no longer near.
	const q = `
		WITH usage AS (` + liveSessionUsage + `),
		topups AS (` + topupBytes + `)
		SELECT s.id, s.username, COALESCE(u.nas_ip, ''),
		       eff.threshold_bytes, COALESCE(u.bytes_used, 0), s.fup_active,
		       COALESCE(eff.throttle_rate, '')
		FROM usage u
		JOIN subscribers s ON s.id = u.subscriber_id
		JOIN plans p       ON p.id = s.plan_id
		LEFT JOIN topups t ON t.subscriber_id = s.id
		-- Each branch is parenthesised: an ORDER BY / LIMIT inside an
		-- unparenthesised UNION ALL arm is a syntax error, and PostgreSQL
		-- would otherwise read them as applying to the whole union.
		JOIN LATERAL (
			(SELECT ft.threshold_bytes + COALESCE(t.topped_up, 0) AS threshold_bytes,
			        ft.throttle_rate
			 FROM fup_policy_tiers ft
			 WHERE ft.policy_id = p.fup_policy_id
			 ORDER BY ft.threshold_bytes
			 LIMIT 1)
			UNION ALL
			(SELECT p.fup_threshold_bytes + COALESCE(t.topped_up, 0),
			        COALESCE(p.fup_throttle_string, '')
			 WHERE p.fup_policy_id IS NULL AND p.fup_threshold_bytes > 0)
		) eff ON TRUE
		WHERE eff.threshold_bytes > 0
		  AND s.fup_active = FALSE
		  AND u.bytes_used >= (eff.threshold_bytes * $1) / 100
		  AND u.bytes_used <  eff.threshold_bytes
		  AND s.status IN ('active','grace_period')`

	return s.scanSessionStats(ctx, q, pct)
}

func (s *FUPStore) scanSessionStats(ctx context.Context, q string, args ...any) ([]fup.SessionStats, error) {
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("db: query FUP sessions: %w", err)
	}
	defer rows.Close()

	stats := make([]fup.SessionStats, 0, 16)
	for rows.Next() {
		var st fup.SessionStats
		if err := rows.Scan(&st.SubscriberID, &st.Username, &st.NasIP,
			&st.FUPThreshold, &st.BytesUsed, &st.FUPActive, &st.FUPThrottle); err != nil {
			return nil, fmt.Errorf("db: scan FUP session row: %w", err)
		}
		stats = append(stats, st)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("db: iterate FUP sessions: %w", err)
	}
	return stats, nil
}

// SetFUPActive records that a subscriber is (or is no longer) throttled.
//
// Clearing it also clears fup_applied_rate (FR-CAT-003). Without that, a
// staff member un-throttling somebody would leave the rate the scanner had
// applied in place, and GetSubscriberNASSession — which prefers the applied
// rate — would keep sending it: the un-throttle would appear to succeed and
// change nothing. Setting it leaves the rate alone, because the caller is
// asserting "throttled" without saying to what, and the plan's own throttle
// is the right answer then.
func (s *FUPStore) SetFUPActive(ctx context.Context, subscriberID int, active bool) error {
	const q = `
		UPDATE subscribers
		   SET fup_active = $2,
		       fup_applied_rate = CASE WHEN $2 THEN fup_applied_rate ELSE NULL END
		 WHERE id = $1`

	tag, err := s.pool.Exec(ctx, q, subscriberID, active)
	if err != nil {
		return fmt.Errorf("db: set fup_active for subscriber %d: %w", subscriberID, err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("db: subscriber %d: %w", subscriberID, ErrNotFound)
	}
	return nil
}

// SetSpeedOverride records an owner-triggered temporary rate for a
// subscriber, independent of their billed plan. expiresAt nil means "until
// manually cleared" — GetSubscriberByUsername and GetSubscriberNASSession
// both treat a NULL expiry as never-expired.
func (s *FUPStore) SetSpeedOverride(ctx context.Context, subscriberID int, rateLimit string, expiresAt *time.Time) error {
	const q = `UPDATE subscribers SET speed_override_rate_limit = $2, speed_override_expires_at = $3 WHERE id = $1`

	tag, err := s.pool.Exec(ctx, q, subscriberID, rateLimit, expiresAt)
	if err != nil {
		return fmt.Errorf("db: set speed override for subscriber %d: %w", subscriberID, err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("db: subscriber %d: %w", subscriberID, ErrNotFound)
	}
	return nil
}

// ClearSpeedOverride removes a subscriber's temporary rate, restoring their
// plan (or FUP throttle) rate on the next Access-Accept or CoA.
func (s *FUPStore) ClearSpeedOverride(ctx context.Context, subscriberID int) error {
	const q = `UPDATE subscribers SET speed_override_rate_limit = NULL, speed_override_expires_at = NULL WHERE id = $1`

	tag, err := s.pool.Exec(ctx, q, subscriberID)
	if err != nil {
		return fmt.Errorf("db: clear speed override for subscriber %d: %w", subscriberID, err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("db: subscriber %d: %w", subscriberID, ErrNotFound)
	}
	return nil
}

// ListExpiredSpeedOverrides returns subscriber IDs whose override has
// passed its expiry and still needs clearing — the FUP scanner's expiry
// sweep uses this so it only touches rows that actually need reverting.
func (s *FUPStore) ListExpiredSpeedOverrides(ctx context.Context) ([]int, error) {
	const q = `
		SELECT id FROM subscribers
		WHERE speed_override_expires_at IS NOT NULL AND speed_override_expires_at <= NOW()`

	rows, err := s.pool.Query(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("db: list expired speed overrides: %w", err)
	}
	defer rows.Close()

	var ids []int
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("db: scan expired speed override id: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// GetSubscriberNASSession returns the NAS address, RADIUS session id, the
// rate limit to apply, and the subscriber's plan ID, for building a
// CoA-Request. planID resolves a policy-reference vendor's QoS profile name
// (FR-NAS-001, MDS §4.11) the same way it does for Access-Accept.
//
// The returned rate limit is the throttled profile when the subscriber is
// flagged fup_active, which is what makes the CoA actually reduce their speed.
func (s *FUPStore) GetSubscriberNASSession(ctx context.Context, subscriberID int) (nasIP, sessionID, rateLimit string, planID int, err error) {
	const q = `
		SELECT host(h.nas_ip_address), h.session_id,
		       CASE WHEN s.speed_override_rate_limit IS NOT NULL
		                 AND (s.speed_override_expires_at IS NULL OR s.speed_override_expires_at > NOW())
		            THEN s.speed_override_rate_limit
		            -- The tier the scanner applied (FR-CAT-003). Checked
		            -- before the plan's legacy throttle, which describes
		            -- only one step and would send the wrong rate to a
		            -- subscriber on a policy's second or third tier.
		            WHEN COALESCE(s.fup_applied_rate, '') <> ''
		            THEN s.fup_applied_rate
		            WHEN s.fup_active AND COALESCE(p.fup_throttle_string,'') <> ''
		            THEN p.fup_throttle_string
		            ELSE p.rate_limit_string
		       END,
		       s.plan_id
		FROM subscriber_session_history h
		JOIN subscribers s ON s.id = h.subscriber_id
		JOIN plans p       ON p.id = s.plan_id
		WHERE h.subscriber_id = $1 AND h.stop_time IS NULL
		ORDER BY h.start_time DESC
		LIMIT 1`

	err = s.pool.QueryRow(ctx, q, subscriberID).Scan(&nasIP, &sessionID, &rateLimit, &planID)
	if isNoRows(err) {
		// No live session: the subscriber disconnected before the CoA task ran.
		// Retrying cannot help, so this is reported as not-found rather than a
		// transient failure, and as fup.ErrNoOpenSession, which is how the
		// CoA and disconnect handlers tell it from one.
		return "", "", "", 0, fmt.Errorf("db: no active session for subscriber %d: %w: %w",
			subscriberID, ErrNotFound, fup.ErrNoOpenSession)
	}
	if err != nil {
		return "", "", "", 0, fmt.Errorf("db: get NAS session for subscriber %d: %w", subscriberID, err)
	}
	return nasIP, sessionID, rateLimit, planID, nil
}

// The CoA and disconnect handlers find the lister and the closer by type
// assertion and carry on without them, so a signature drift here would not
// fail anything at run time. It fails the build instead.
var (
	_ fup.SessionLister     = (*FUPStore)(nil)
	_ fup.GoneSessionCloser = (*FUPStore)(nil)
)

var _ radius.ConnectionCounter = (*FUPStore)(nil)

// OpenConnections counts a subscriber's open sessions authenticated by
// password (not MAC Auth Bypass), leaving out those from exceptDevice: a
// router redialling its own dropped session is not a second connection.
// Served by idx_session_active_subscriber (migration 010).
func (s *FUPStore) OpenConnections(ctx context.Context, subscriberID int, exceptDevice string) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `
		SELECT count(*)
		  FROM subscriber_session_history
		 WHERE subscriber_id = $1 AND stop_time IS NULL AND NOT mab
		   AND ($2 = '' OR device_mac IS DISTINCT FROM $2)`, subscriberID, exceptDevice).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("db: open connections for subscriber %d: %w", subscriberID, err)
	}
	return n, nil
}

// StaticAddressHeldElsewhere reports whether one of the subscriber's open
// sessions, from a device other than exceptDevice, already holds address.
func (s *FUPStore) StaticAddressHeldElsewhere(ctx context.Context, subscriberID int, address, exceptDevice string) (bool, error) {
	var held bool
	err := s.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM subscriber_session_history
			 WHERE subscriber_id = $1 AND stop_time IS NULL
			   AND assigned_ipv4 = $2::inet
			   AND device_mac IS DISTINCT FROM $3)`, subscriberID, address, exceptDevice).Scan(&held)
	if err != nil {
		return false, fmt.Errorf("db: who holds %s for subscriber %d: %w", address, subscriberID, err)
	}
	return held, nil
}

// ListOverConnectionLimit lists the subscribers holding more
// password-authenticated connections than they pay for, most over first,
// with the sessions they hold: the console's report, which is what an
// operator works through before the limit is enforced.
func (s *FUPStore) ListOverConnectionLimit(ctx context.Context) ([]radius.OverLimitSubscriber, error) {
	rows, err := s.pool.Query(ctx, `
		WITH open AS (
			SELECT h.subscriber_id, h.session_id, host(h.nas_ip_address) AS nas_ip,
			       COALESCE(host(h.assigned_ipv4), '') AS assigned_ip,
			       COALESCE(h.device_mac, '') AS device_mac, h.start_time
			  FROM subscriber_session_history h
			 WHERE h.stop_time IS NULL AND NOT h.mab
		), counted AS (
			SELECT subscriber_id, count(*) AS n FROM open GROUP BY subscriber_id
		), limited AS (
			SELECT c.subscriber_id, c.n,
			       $1::int + COALESCE((
			           SELECT SUM(sp.quantity)
			             FROM subscriber_products sp
			             JOIN products pr ON pr.id = sp.product_id
			            WHERE sp.subscriber_id = c.subscriber_id AND sp.status = 'active'
			              AND pr.adds_connections), 0)::int AS lim
			  FROM counted c
			 WHERE c.n > $1::int
		)
		SELECT l.subscriber_id, s.username, l.lim,
		       o.session_id, o.nas_ip, o.assigned_ip, o.device_mac, o.start_time
		  FROM limited l
		  JOIN subscribers s ON s.id = l.subscriber_id
		  JOIN open o        ON o.subscriber_id = l.subscriber_id
		 WHERE l.n > l.lim
		 ORDER BY (l.n - l.lim) DESC, s.username, o.start_time DESC
		 LIMIT 2000`, billing.IncludedConnections)
	if err != nil {
		return nil, fmt.Errorf("db: list subscribers over their connection limit: %w", err)
	}
	defer rows.Close()

	var out []radius.OverLimitSubscriber
	for rows.Next() {
		var (
			id, limit int
			username  string
			c         radius.OpenConnection
		)
		if err := rows.Scan(&id, &username, &limit,
			&c.SessionID, &c.NasIP, &c.AssignedIP, &c.DeviceMAC, &c.StartedAt); err != nil {
			return nil, fmt.Errorf("db: scan over-limit session: %w", err)
		}
		if n := len(out); n == 0 || out[n-1].SubscriberID != id {
			out = append(out, radius.OverLimitSubscriber{SubscriberID: id, Username: username, Limit: limit})
		}
		out[len(out)-1].Sessions = append(out[len(out)-1].Sessions, c)
	}
	return out, rows.Err()
}

// CloseGoneSession closes the open row for a session the NAS has answered a
// CoA or Disconnect-Request for with "no such session" (RFC 5176
// Error-Cause 503). See fup.GoneSessionCloser for why that matters. The
// terminate cause says how it was closed, so nobody mistakes it for an
// Accounting-Stop. Only an open row: one an Accounting-Stop already closed
// keeps the time and cause the NAS reported. Only that NAS's row: another
// NAS may have a live session with the same id.
func (s *FUPStore) CloseGoneSession(ctx context.Context, nasIP, sessionID string) error {
	if _, err := s.pool.Exec(ctx, `
		UPDATE subscriber_session_history
		   SET stop_time = NOW(), terminate_cause = 'nas-reports-no-session'
		 WHERE session_id = $1 AND nas_ip_address = $2::inet AND stop_time IS NULL`, sessionID, nasIP); err != nil {
		return fmt.Errorf("db: close gone session %s: %w", sessionID, err)
	}
	return nil
}

var _ radius.NASRestartCloser = (*FUPStore)(nil)

// CloseNASSessions closes every session left open on a NAS that has sent
// Accounting-On or -Off (radius.NASRestartCloser), as of by, the moment it
// sent the record: the latest any of them can still have been alive. A
// session that started after by is one the NAS granted since booting and
// stays open. Matched on the address the sessions were recorded under,
// which is how the restart record names its NAS too (accountingNASIP).
func (s *FUPStore) CloseNASSessions(ctx context.Context, nasIP string, by time.Time, cause string) (int64, error) {
	tag, err := s.pool.Exec(ctx, `
		UPDATE subscriber_session_history
		   SET stop_time = $2, terminate_cause = $3
		 WHERE nas_ip_address = $1::inet AND stop_time IS NULL AND start_time <= $2`, nasIP, by, cause)
	if err != nil {
		return 0, fmt.Errorf("db: close the sessions NAS %s held: %w", nasIP, err)
	}
	return tag.RowsAffected(), nil
}

// ListSubscriberNASSessions returns every session the subscriber has open,
// newest first, so a CoA or a disconnect reaches all of them
// (fup.SessionLister). GetSubscriberNASSession above stays the source of
// the rate and the plan; this only says where the sessions are.
func (s *FUPStore) ListSubscriberNASSessions(ctx context.Context, subscriberID int) ([]fup.NASSession, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT host(nas_ip_address), session_id
		  FROM subscriber_session_history
		 WHERE subscriber_id = $1 AND stop_time IS NULL
		 ORDER BY start_time DESC`, subscriberID)
	if err != nil {
		return nil, fmt.Errorf("db: list sessions for subscriber %d: %w", subscriberID, err)
	}
	defer rows.Close()
	var out []fup.NASSession
	for rows.Next() {
		var sess fup.NASSession
		if err := rows.Scan(&sess.NasIP, &sess.SessionID); err != nil {
			return nil, fmt.Errorf("db: scan session for subscriber %d: %w", subscriberID, err)
		}
		out = append(out, sess)
	}
	return out, rows.Err()
}

// HasOpenSession reports whether the subscriber has a session open in
// session history: what a status or plan change asks before queueing a
// disconnect or CoA when the live-session cache says they are offline
// (api.OpenSessionChecker, billing.OpenSessionChecker). Served by
// idx_session_active_subscriber (migration 010).
func (s *FUPStore) HasOpenSession(ctx context.Context, subscriberID int) (bool, error) {
	var open bool
	if err := s.pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM subscriber_session_history
		                WHERE subscriber_id = $1 AND stop_time IS NULL)`, subscriberID).Scan(&open); err != nil {
		return false, fmt.Errorf("db: open sessions for subscriber %d: %w", subscriberID, err)
	}
	return open, nil
}

var (
	_ api.OpenSessionChecker     = (*FUPStore)(nil)
	_ billing.OpenSessionChecker = (*FUPStore)(nil)
)

// StartSession records a new RADIUS session at Accounting-Start.
//
// Idempotent on the NAS and session_id: a NAS retransmits an Accounting-Start it never saw
// acknowledged, and a second open row for one session would be counted twice by
// the FUP scanner, which sums octets across every open session a subscriber
// has. That would throttle a subscriber at half their real quota.
//
// Enforced with WHERE NOT EXISTS rather than a unique index because the table is
// partitioned by start_time (migration 010), and PostgreSQL requires the
// partition key in any unique constraint — session_id alone cannot carry one.
// Two Starts racing at the same instant could still both insert; the daemon's
// Redis dedup covers the retransmit window where that is actually possible.
// ipv6Prefix is the CIDR the NAS delegated for this session, empty for an
// IPv4-only one. Stored because an IPv6 subscriber's traffic appears from
// that prefix and nothing else recorded here identifies them: a
// law-enforcement request naming an IPv6 address could not be answered
// against assigned_ipv4 at all. The column has existed since migration
// 010; until now nothing wrote it (FR-NET-003, DBD §6.2).
func (s *FUPStore) StartSession(ctx context.Context, subscriberID int, sessionID, nasIP, assignedIP, ipv6Prefix string) error {
	return s.OpenSession(ctx, radius.SessionStart{
		SubscriberID: subscriberID, SessionID: sessionID, NASIP: nasIP,
		AssignedIP: assignedIP, IPv6Prefix: ipv6Prefix,
	})
}

// OpenSession is StartSession with the device behind the session
// (radius.SessionStart): its MAC, and whether it authenticated by MAC
// (migration 077). The radius daemon calls this one.
//
// A Start is a retransmit, and records nothing, when the same NAS already
// has the session id open for the same subscriber and device. It used to be
// one whenever any NAS had the id open, so a second NAS issuing the same id
// opened no row at all (radius.AccountingStore says why ids coincide).
//
// The same NAS reissuing an id that is still open here for someone else, or
// from another device, cannot be a retransmit: the old session ended
// without a Stop (MikroTik restarts its ids after a reboot), and the NAS has
// given the id to a new one. The old row is closed as of now, the latest it
// can have been alive, so the new one's updates and Stop find their own row.
func (s *FUPStore) OpenSession(ctx context.Context, in radius.SessionStart) error {
	// Every parameter is cast where it is used: several appear both in the
	// SELECT list, where nothing constrains their type, and in comparisons
	// against typed columns, and PostgreSQL refuses a parameter it deduces
	// two types for (SQLSTATE 42P08).
	//
	// The INSERT's NOT EXISTS reads the snapshot from before the CTE's
	// UPDATE, so it must not count the reused row: it matches only a row
	// that is this same session.
	const q = `
		WITH reused AS (
			UPDATE subscriber_session_history
			   SET stop_time = NOW(), terminate_cause = 'session-id-reused'
			 WHERE session_id = $2::varchar AND nas_ip_address = $3::inet AND stop_time IS NULL
			   AND (subscriber_id <> $1::int
			        OR device_mac IS DISTINCT FROM NULLIF($6::varchar,''))
		)
		INSERT INTO subscriber_session_history (
			subscriber_id, session_id, nas_ip_address, assigned_ipv4,
			assigned_ipv6_prefix, start_time, device_mac, mab
		)
		SELECT $1::int, $2::varchar, $3::inet, NULLIF($4,'')::inet, NULLIF($5,'')::cidr, NOW(),
		       NULLIF($6::varchar,''), $7::bool
		WHERE NOT EXISTS (
			SELECT 1 FROM subscriber_session_history
			 WHERE session_id = $2::varchar AND nas_ip_address = $3::inet AND stop_time IS NULL
			   AND subscriber_id = $1::int
			   AND device_mac IS NOT DISTINCT FROM NULLIF($6::varchar,'')
		)`

	if _, err := s.pool.Exec(ctx, q, in.SubscriberID, in.SessionID, in.NASIP, in.AssignedIP,
		in.IPv6Prefix, in.DeviceMAC, in.MAB); err != nil {
		return fmt.Errorf("db: start session for subscriber %d: %w", in.SubscriberID, err)
	}
	return nil
}

// CloseSupersededSessions closes session-history rows left open by an
// Accounting-Stop that never arrived, and reports how many it closed.
//
// This is a correctness fix, not housekeeping. liveSessionUsage (this file,
// top) sums octets across *every* open session a subscriber has, because a
// reconnect legitimately opens a new row mid-cycle and the quota is
// per-cycle. That is right when the old rows get closed and badly wrong when
// they do not: each abandoned row keeps contributing its octets forever, so
// the FUP scanner sees more usage than the subscriber has had and throttles
// them early. Observed on this deployment at 7680 MB counted against 4096 MB
// actually used — an 87% over-count from five abandoned rows, which on a
// plan with a FUP threshold means throttling at roughly half the real quota.
//
// Nothing closed these before. A lost Accounting-Stop is not an edge case —
// a NAS reboot, a power cut, or one dropped UDP datagram all produce it — so
// in production these accumulate indefinitely and the over-count grows.
//
// The rule: a session is closed when the *same device* has since started a
// session for the same subscriber on the *same NAS*, which means the older
// one demonstrably ended: that is a router redialling, or a phone rejoining
// the hotspot. stop_time is set to the successor's start_time — the latest
// moment the old session could still have been alive, so the closure never
// claims more precision than is actually known.
//
// It used to be any newer session of the subscriber's on that NAS, on the
// premise that a subscriber holds one connection at a time there. They need
// not: a MikroTik serves PPPoE and the hotspot from one box, so a registered
// phone joining it closed the home router's live row, and since migration
// 077 a subscriber can pay for a second line. Closing a live row is worse
// than leaving a dead one: its interim updates stop matching, so its usage
// stops counting; CoA and disconnects stop reaching it; and it drops out of
// the connection count, so the limit stops holding.
//
// A row with no device (opened before migration 077, or from a NAS that
// sends no Calling-Station-Id) cannot be matched that way. It is closed by
// any newer password session of the subscriber's on the NAS only while they
// pay for one connection, which is the old rule where its premise holds;
// with more, it may be their other line, so it stays.
//
// Deliberately NOT closed: an open session with no successor. It may be a
// genuinely long-running one, and there is no updated_at on this table to
// distinguish "connected for three weeks" from "abandoned three weeks ago".
// Closing those needs a signal this table does not carry: a NAS restart
// (CloseNASSessions) or a NAS answering that it has no such session
// (CloseGoneSession).
func (s *FUPStore) CloseSupersededSessions(ctx context.Context) (int64, error) {
	// The correlated subquery finds the earliest later session that
	// supersedes each open one. Matching on nas_ip_address keeps a session
	// on one NAS from being closed by the same device on another, and on
	// mab keeps a router's PPPoE login and a hotspot registration of the
	// same MAC apart.
	const q = `
		UPDATE subscriber_session_history h
		SET stop_time = successor.start_time,
		    terminate_cause = COALESCE(h.terminate_cause, 'superseded-no-acct-stop')
		FROM (
			SELECT a.id, a.start_time AS row_start,
			       MIN(b.start_time) AS start_time
			  FROM subscriber_session_history a
			  JOIN subscriber_session_history b
			    ON b.subscriber_id  = a.subscriber_id
			   AND b.nas_ip_address = a.nas_ip_address
			   AND b.start_time     > a.start_time
			   AND b.mab            = a.mab
			 WHERE a.stop_time IS NULL
			   AND (b.device_mac = a.device_mac
			        OR (a.device_mac IS NULL
			            AND $1::int + COALESCE((
			                SELECT SUM(sp.quantity)
			                  FROM subscriber_products sp
			                  JOIN products pr ON pr.id = sp.product_id
			                 WHERE sp.subscriber_id = a.subscriber_id AND sp.status = 'active'
			                   AND pr.adds_connections), 0) <= 1))
			 GROUP BY a.id, a.start_time
		) AS successor
		WHERE h.id = successor.id AND h.start_time = successor.row_start
		  AND h.stop_time IS NULL`

	tag, err := s.pool.Exec(ctx, q, billing.IncludedConnections)
	if err != nil {
		return 0, fmt.Errorf("db: close superseded sessions: %w", err)
	}
	return tag.RowsAffected(), nil
}

// UpdateSessionOctets applies an Interim-Update counter to the open session,
// reporting whether one was found.
//
// A miss is not an error: the daemon may have been down when the session
// started, or the NAS may be accounting for a session this system never
// authorised. The caller counts those rather than failing the NAS, but it has
// to be able to tell — silently affecting zero rows is how usage goes missing
// without anyone noticing.
//
// Matched as radius.SessionRef describes: on the id alone, a second NAS's
// session with the same id put its usage on the first's subscriber.
func (s *FUPStore) UpdateSessionOctets(ctx context.Context, ref radius.SessionRef, inputOctets, outputOctets int64) (bool, error) {
	const q = `
		UPDATE subscriber_session_history
		SET input_octets = $4, output_octets = $5
		WHERE ` + openSessionRef

	tag, err := s.pool.Exec(ctx, q, ref.SessionID, ref.NASIP, ref.Username, inputOctets, outputOctets)
	if err != nil {
		return false, fmt.Errorf("db: update session %s octets: %w", ref.SessionID, err)
	}
	return tag.RowsAffected() > 0, nil
}

// StopSession closes a session at Accounting-Stop, reporting whether an open
// session was found. See UpdateSessionOctets for why a miss is reported rather
// than raised, and how the session is matched.
func (s *FUPStore) StopSession(ctx context.Context, ref radius.SessionRef, inputOctets, outputOctets int64, cause string) (bool, error) {
	const q = `
		UPDATE subscriber_session_history
		SET stop_time = NOW(), input_octets = $4, output_octets = $5, terminate_cause = NULLIF($6,'')
		WHERE ` + openSessionRef

	tag, err := s.pool.Exec(ctx, q, ref.SessionID, ref.NASIP, ref.Username, inputOctets, outputOctets, cause)
	if err != nil {
		return false, fmt.Errorf("db: stop session %s: %w", ref.SessionID, err)
	}
	return tag.RowsAffected() > 0, nil
}

// openSessionRef selects the open row a radius.SessionRef names, with $1 the
// session id, $2 the NAS and $3 the record's User-Name: that NAS's row with
// the id; or, when that NAS has none, the record's own subscriber's (a NAS
// whose address differs from record to record). Never another subscriber's
// row on another NAS, which is the session a coinciding id belongs to.
const openSessionRef = `session_id = $1 AND stop_time IS NULL
		  AND (nas_ip_address = $2::inet
		       OR (NOT EXISTS (SELECT 1 FROM subscriber_session_history here
		                        WHERE here.session_id = $1 AND here.stop_time IS NULL
		                          AND here.nas_ip_address = $2::inet)
		           AND subscriber_id IN (SELECT id FROM subscribers WHERE username = $3::text)))`

// ── Admin session control (API-004) ─────────────────────────────────────────

// ResolveSessionSubscriber finds the subscriber and NAS address owning a live,
// NAS-issued session_id — what the admin disconnect and FUP-override actions
// need before they can enqueue a PoD or CoA task.
//
// Uses idx_session_lookup (migration 017): without it this sequential-scans
// the current month's partition on every call.
//
// onNAS names the NAS when the caller knows it, as the console does; "" takes
// whichever NAS has the id open. Two NASes can (radius.AccountingStore), and
// this used to take either: the disconnect then went to the other NAS, which
// ended its own session of that id, someone else's. When the NAS is not named
// and more than one has the id open, it reports api.ErrSessionAmbiguous
// rather than choose.
func (s *FUPStore) ResolveSessionSubscriber(ctx context.Context, sessionID, onNAS string) (subscriberID int, nasIP string, err error) {
	const q = `
		SELECT subscriber_id, host(nas_ip_address)
		FROM subscriber_session_history
		WHERE session_id = $1 AND stop_time IS NULL
		  AND (NULLIF($2::text,'') IS NULL OR nas_ip_address = NULLIF($2::text,'')::inet)
		LIMIT 2`

	rows, err := s.pool.Query(ctx, q, sessionID, onNAS)
	if err != nil {
		return 0, "", fmt.Errorf("db: resolve session %q: %w", sessionID, err)
	}
	defer rows.Close()
	found := 0
	for rows.Next() {
		if err := rows.Scan(&subscriberID, &nasIP); err != nil {
			return 0, "", fmt.Errorf("db: resolve session %q: %w", sessionID, err)
		}
		found++
	}
	if err := rows.Err(); err != nil {
		return 0, "", fmt.Errorf("db: resolve session %q: %w", sessionID, err)
	}
	switch found {
	case 0:
		return 0, "", fmt.Errorf("db: session %q: %w", sessionID, ErrNotFound)
	case 1:
		return subscriberID, nasIP, nil
	default:
		return 0, "", fmt.Errorf("db: session %q is open on more than one NAS: %w", sessionID, api.ErrSessionAmbiguous)
	}
}

// ── LEA lookup (API-004, FR-OBS-003) ─────────────────────────────────────────

// LookupByPublicIP resolves the subscriber holding publicIP (and port, for
// CGNAT deployments) at instant at.
//
// Two paths, selected by whether the caller supplied a port: directly-assigned
// IPs are looked up in subscriber_session_history (idx_lea_ipv4_time), shared
// CGNAT port blocks in cgnat_allocations (idx_cgnat_lea). Both indexes are
// built for exactly this query shape — most recent row starting at or before
// `at` for a given address — so the ORDER BY ... LIMIT 1 pattern is an
// index-only lookup, not a scan.
func (s *FUPStore) LookupByPublicIP(ctx context.Context, publicIP string, port *int, at time.Time) (*api.LEAResult, error) {
	if port != nil {
		return s.lookupCGNAT(ctx, publicIP, *port, at)
	}
	return s.lookupDirectIP(ctx, publicIP, at)
}

func (s *FUPStore) lookupDirectIP(ctx context.Context, publicIP string, at time.Time) (*api.LEAResult, error) {
	const q = `
		SELECT h.subscriber_id, h.session_id, h.start_time, h.stop_time,
		       s.caf_number, s.username, s.mobile_number, s.registered_state
		FROM subscriber_session_history h
		JOIN subscribers s ON s.id = h.subscriber_id
		WHERE h.assigned_ipv4 = $1::inet AND h.start_time <= $2
		ORDER BY h.start_time DESC
		LIMIT 1`

	var (
		r         api.LEAResult
		startTime time.Time
		stopTime  *time.Time
	)
	err := s.pool.QueryRow(ctx, q, publicIP, at).Scan(
		&r.SubscriberID, &r.SessionID, &startTime, &stopTime,
		&r.CAFNumber, &r.Username, &r.MobileNumber, &r.RegisteredState,
	)
	if isNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("db: LEA direct-IP lookup: %w", err)
	}
	// The index gives the most recent session that started at or before `at`;
	// it must still have been active at `at` to actually be a match — an older
	// session that had already ended is not the right answer.
	if stopTime != nil && stopTime.Before(at) {
		return nil, nil
	}
	r.SessionStart = startTime
	r.SessionStop = stopTime
	r.Source = "direct_ip"
	return &r, nil
}

func (s *FUPStore) lookupCGNAT(ctx context.Context, publicIP string, port int, at time.Time) (*api.LEAResult, error) {
	const q = `
		SELECT c.subscriber_id, c.allocated_at, c.released_at,
		       s.caf_number, s.username, s.mobile_number, s.registered_state
		FROM cgnat_allocations c
		JOIN subscribers s ON s.id = c.subscriber_id
		WHERE c.public_ip = $1::inet AND c.port_start <= $2 AND c.port_end >= $2 AND c.allocated_at <= $3
		ORDER BY c.allocated_at DESC
		LIMIT 1`

	var (
		r           api.LEAResult
		allocatedAt time.Time
		releasedAt  *time.Time
	)
	err := s.pool.QueryRow(ctx, q, publicIP, port, at).Scan(
		&r.SubscriberID, &allocatedAt, &releasedAt,
		&r.CAFNumber, &r.Username, &r.MobileNumber, &r.RegisteredState,
	)
	if isNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("db: LEA CGNAT lookup: %w", err)
	}
	if releasedAt != nil && releasedAt.Before(at) {
		return nil, nil
	}
	r.SessionStart = allocatedAt
	r.SessionStop = releasedAt
	r.Source = "cgnat"
	return &r, nil
}

// RecordLEAAudit writes the append-only audit row FR-OBS-003 requires for
// every LEA lookup, whether or not it found a match.
//
// The table's RLS policy (migration 014) permits INSERT for any role, which is
// the only operation this method performs, so it needs no elevated privilege.
// The append-only guarantee, however, depends on the application connecting as
// a role that is not the table owner: PostgreSQL exempts owners and
// superusers from row-level security, and this deployment's DSN currently
// connects as the postgres superuser — so RLS is not actually enforced against
// this connection today. Enforcing it requires a distinct low-privilege
// application role, which is a deployment change outside this package.
func (s *FUPStore) RecordLEAAudit(ctx context.Context, entry api.LEAAuditEntry) error {
	const q = `
		INSERT INTO lea_audit_log (
			accessor_identity, accessor_role, queried_public_ip, queried_port,
			queried_timestamp, result_subscriber_id, result_row_count
		) VALUES ($1, $2, $3::inet, $4, $5, $6, $7)`

	if _, err := s.pool.Exec(ctx, q,
		entry.AccessorIdentity, entry.AccessorRole, entry.QueriedPublicIP, entry.QueriedPort,
		entry.QueriedTimestamp, entry.ResultSubscriberID, entry.ResultRowCount,
	); err != nil {
		return fmt.Errorf("db: record LEA audit: %w", err)
	}
	return nil
}
