// Package cache holds the live session state that the RADIUS daemon writes
// on accounting and that the health endpoint and subscriber portal read.
//
// Live session state lives in its own small table rather than alongside
// subscriber_session_history because it is read on every health check and
// dashboard load but is worthless once the session ends — this was a Redis
// cache for exactly that reason before this stack became a single-machine
// native install (see internal/localcache's package doc for why Redis's
// multi-process visibility is no longer needed). It is still treated as a
// cache throughout: every reader degrades to "no active session" rather than
// erroring when a row is stale or absent, and a failure to write it never
// fails the accounting request that triggered it.
//
// DDS §5.9 | IDD §8.4
package cache

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/maaransoft/isp-bss-oss/internal/api"
	"github.com/maaransoft/isp-bss-oss/internal/health"
	"github.com/maaransoft/isp-bss-oss/internal/portal"
	"github.com/maaransoft/isp-bss-oss/internal/radius"
	"github.com/shopspring/decimal"
)

// SessionTTL bounds how long a session record is treated as live without an
// accounting update. Every Access-Accept asks for an Interim-Update every
// radius.AcctInterimInterval (5 minutes), so a record older than this
// belongs to a session whose Accounting-Stop was lost.
const SessionTTL = 30 * time.Minute

// Session is the stored representation of a live RADIUS session.
type Session struct {
	SessionID    string
	SubscriberID int
	NasIP        string
	AssignedIP   string
	BytesIn      int64
	BytesOut     int64
	BytesTotal   int64 // plan quota; 0 = unlimited
	SpeedProfile string
	FUPThrottled bool
	StartedAt    time.Time
}

// BytesUsed is the combined upstream and downstream usage.
func (s *Session) BytesUsed() int64 { return s.BytesIn + s.BytesOut }

// PctUsed is the percentage of quota consumed, 0 for an unlimited plan.
//
// Computed with decimal rather than float division: this value drives the FUP
// banding, and a subscriber must not be reported as throttled because of a
// floating-point rounding artefact at the boundary.
func (s *Session) PctUsed() int {
	if s.BytesTotal <= 0 {
		return 0
	}
	return int(decimal.NewFromInt(s.BytesUsed()).
		Mul(decimal.NewFromInt(100)).
		Div(decimal.NewFromInt(s.BytesTotal)).
		IntPart())
}

// SessionStore reads and writes live session state in Postgres.
type SessionStore struct {
	pool *pgxpool.Pool
}

// NewSessionStore constructs a SessionStore.
func NewSessionStore(pool *pgxpool.Pool) *SessionStore {
	return &SessionStore{pool: pool}
}

var (
	_ health.SessionQuerier    = (*SessionStore)(nil)
	_ api.SessionReader        = (*SessionStore)(nil)
	_ radius.LiveSessionWriter = (*SessionStore)(nil)
)

// PortalView adapts SessionStore to the portal's session interface.
//
// health.SessionQuerier and portal.PortalSessionQuerier both declare
// GetActiveSession but return different types, which no single Go type can
// satisfy — hence the adapter rather than a second method name.
type PortalView struct{ store *SessionStore }

var _ portal.PortalSessionQuerier = (*PortalView)(nil)

// Portal returns the portal-facing view of live session state.
func (s *SessionStore) Portal() *PortalView { return &PortalView{store: s} }

// GetActiveSession implements portal.PortalSessionQuerier.
func (p *PortalView) GetActiveSession(ctx context.Context, subscriberID int) (*portal.ActiveSession, error) {
	return p.store.PortalSession(ctx, subscriberID)
}

// Put stores a session at Accounting-Start. Takes radius.LiveSession, not the
// richer Session this package reads back — the byte counters and quota
// Session additionally carries are populated by UpdateOctets and the plan
// lookup respectively, not known yet at Accounting-Start.
//
// There is a row per session, keyed as radius.SessionRef keys one: a
// subscriber can hold several connections at once (migration 078 says why
// this used to be one row per subscriber, and what that broke). The same NAS
// reissuing a session id takes over its row, as it does in session history.
//
// A new session from the same device on the same NAS, under the same
// subscriber and the same kind of login, replaces that device's older row:
// the older session ended without an Accounting-Stop, which is a router
// redialling after a NAS reboot or a lost datagram. This is the rule
// db.FUPStore.CloseSupersededSessions applies to session history. A session
// with no device cannot be matched that way; its row ages out after
// SessionTTL like any other whose updates stopped.
func (s *SessionStore) Put(ctx context.Context, sess radius.LiveSession) error {
	const q = `
		WITH superseded AS (
			DELETE FROM live_sessions
			 WHERE subscriber_id = $1 AND nas_ip = $3 AND session_id <> $2
			   AND device_mac <> '' AND device_mac = $8 AND mab = $9
		)
		INSERT INTO live_sessions
			(subscriber_id, session_id, nas_ip, assigned_ip, bytes_in, bytes_out,
			 bytes_total, speed_profile, fup_throttled, device_mac, mab,
			 started_at, updated_at)
		VALUES ($1, $2, $3, $4, 0, 0, $5, $6, $7, $8, $9, COALESCE($10, now()), now())
		ON CONFLICT (nas_ip, session_id) DO UPDATE SET
			subscriber_id = EXCLUDED.subscriber_id,
			assigned_ip = EXCLUDED.assigned_ip, bytes_in = 0, bytes_out = 0,
			bytes_total = EXCLUDED.bytes_total,
			speed_profile = EXCLUDED.speed_profile, fup_throttled = EXCLUDED.fup_throttled,
			device_mac = EXCLUDED.device_mac, mab = EXCLUDED.mab,
			started_at = EXCLUDED.started_at, updated_at = now()`
	var startedAt *time.Time // nil: now, as at Accounting-Start
	if !sess.StartedAt.IsZero() {
		startedAt = &sess.StartedAt
	}
	if _, err := s.pool.Exec(ctx, q, sess.SubscriberID, sess.SessionID, sess.NasIP,
		sess.AssignedIP, sess.BytesTotal, sess.SpeedProfile, sess.FUPThrottled,
		sess.DeviceMAC, sess.MAB, startedAt); err != nil {
		return fmt.Errorf("cache: store session for subscriber %d: %w", sess.SubscriberID, err)
	}
	return nil
}

// UpdateOctets applies an Accounting-Interim-Update's byte counters, matched
// by session_id rather than subscriber_id: the RADIUS daemon's accounting
// path does not re-resolve which subscriber owns an interim record (Put
// already recorded that at Accounting-Start), so matching here in SQL avoids
// carrying that correlation in Go. The NAS is part of the match because the
// session id alone is not unique (radius.SessionRef): another NAS's session
// with the same id would otherwise overwrite this subscriber's row.
//
// It reports whether a row was found: one the staleness sweep removed, or a
// restore lost, while its session ran on is put back by the daemon.
func (s *SessionStore) UpdateOctets(ctx context.Context, ref radius.SessionRef, inputOctets, outputOctets int64) (bool, error) {
	const q = `
		UPDATE live_sessions
		SET bytes_in = $4, bytes_out = $5, bytes_total = bytes_total, updated_at = now()
		WHERE ` + liveSessionRef
	tag, err := s.pool.Exec(ctx, q, ref.SessionID, ref.NASIP, ref.Username, inputOctets, outputOctets)
	if err != nil {
		return false, fmt.Errorf("cache: update session octets for %q: %w", ref.SessionID, err)
	}
	return tag.RowsAffected() > 0, nil
}

// liveSessionRef selects the row a radius.SessionRef names, with $1 the
// session id, $2 the NAS and $3 the record's User-Name: the row for that
// session on that NAS, or, when that NAS has none, the record's own
// subscriber's row for the session id. The second covers a NAS whose
// address changed mid-session, and never reaches anyone else's row. The
// guard matters now that a subscriber can hold several rows: without it, a
// session id their two NASes happened to share would update both.
const liveSessionRef = `session_id = $1
		  AND (nas_ip = $2
		       OR (NOT EXISTS (SELECT 1 FROM live_sessions here
		                        WHERE here.session_id = $1 AND here.nas_ip = $2)
		           AND subscriber_id IN (SELECT id FROM subscribers WHERE username = $3::text)))`

// Delete removes every session of a subscriber's — the public,
// subscriber-facing removal path (e.g. a manual disconnect from the
// operations console).
func (s *SessionStore) Delete(ctx context.Context, subscriberID int) error {
	if _, err := s.pool.Exec(ctx, `DELETE FROM live_sessions WHERE subscriber_id = $1`, subscriberID); err != nil {
		return fmt.Errorf("cache: delete session for subscriber %d: %w", subscriberID, err)
	}
	return nil
}

// DeleteBySessionID removes a session at Accounting-Stop, matched the same
// way UpdateOctets is — see its comment.
func (s *SessionStore) DeleteBySessionID(ctx context.Context, ref radius.SessionRef) error {
	if _, err := s.pool.Exec(ctx, `DELETE FROM live_sessions WHERE `+liveSessionRef,
		ref.SessionID, ref.NASIP, ref.Username); err != nil {
		return fmt.Errorf("cache: delete session %q: %w", ref.SessionID, err)
	}
	return nil
}

// get loads the raw session, returning (nil, nil) when absent or stale.
// Staleness is checked here rather than relying solely on the periodic
// sweep (see NewStalenessSweeper): a row can be up to one sweep interval
// past SessionTTL before the sweep reaches it, and a read must never report
// a subscriber online past the TTL a stale accounting stream implies.
//
// A subscriber holding several connections is online while any of them is,
// and the newest is the one returned.
func (s *SessionStore) get(ctx context.Context, subscriberID int) (*Session, error) {
	const q = `
		SELECT session_id, subscriber_id, nas_ip, assigned_ip, bytes_in, bytes_out,
		       bytes_total, speed_profile, fup_throttled, started_at
		FROM live_sessions
		WHERE subscriber_id = $1 AND updated_at > now() - ($2 * interval '1 second')
		ORDER BY started_at DESC, nas_ip, session_id
		LIMIT 1`
	var sess Session
	err := s.pool.QueryRow(ctx, q, subscriberID, SessionTTL.Seconds()).Scan(
		&sess.SessionID, &sess.SubscriberID, &sess.NasIP, &sess.AssignedIP,
		&sess.BytesIn, &sess.BytesOut, &sess.BytesTotal, &sess.SpeedProfile,
		&sess.FUPThrottled, &sess.StartedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil // offline, which is a normal state rather than an error
	}
	if err != nil {
		return nil, fmt.Errorf("cache: read session for subscriber %d: %w", subscriberID, err)
	}
	return &sess, nil
}

// Get returns the live session for a subscriber, or nil when offline.
func (s *SessionStore) Get(ctx context.Context, subscriberID int) (*Session, error) {
	return s.get(ctx, subscriberID)
}

// GetActiveSession implements health.SessionQuerier.
func (s *SessionStore) GetActiveSession(ctx context.Context, subscriberID int) (*health.SessionSummary, error) {
	sess, err := s.get(ctx, subscriberID)
	if err != nil || sess == nil {
		return nil, err
	}
	return &health.SessionSummary{
		SessionID:    sess.SessionID,
		NasIP:        sess.NasIP,
		AssignedIP:   sess.AssignedIP,
		BytesUsed:    sess.BytesUsed(),
		BytesTotal:   sess.BytesTotal,
		PctUsed:      sess.PctUsed(),
		SpeedProfile: sess.SpeedProfile,
		SessionAge:   formatAge(time.Since(sess.StartedAt)),
	}, nil
}

// PortalSession adapts the stored session to the portal's view.
//
// The portal reports usage in GB because that is the unit a subscriber's plan is
// sold in; the health endpoint keeps raw octets for support diagnostics.
func (s *SessionStore) PortalSession(ctx context.Context, subscriberID int) (*portal.ActiveSession, error) {
	sess, err := s.get(ctx, subscriberID)
	if err != nil || sess == nil {
		return nil, err
	}
	const bytesPerGB = 1024 * 1024 * 1024
	gb := func(b int64) decimal.Decimal {
		return decimal.NewFromInt(b).Div(decimal.NewFromInt(bytesPerGB)).Round(2)
	}
	pct := 0.0
	if sess.BytesTotal > 0 {
		pct, _ = decimal.NewFromInt(sess.BytesUsed()).
			Mul(decimal.NewFromInt(100)).
			Div(decimal.NewFromInt(sess.BytesTotal)).
			Round(2).Float64()
	}
	return &portal.ActiveSession{
		SessionID:    sess.SessionID,
		NASIP:        sess.NasIP,
		AssignedIP:   sess.AssignedIP,
		BytesIn:      sess.BytesIn,
		BytesOut:     sess.BytesOut,
		GBUsed:       gb(sess.BytesUsed()),
		GBIncluded:   gb(sess.BytesTotal),
		PctUsed:      pct,
		SpeedProfile: sess.SpeedProfile,
		FUPThrottled: sess.FUPThrottled,
		StartedAt:    sess.StartedAt,
	}, nil
}

// UpdateSpeedProfile applies a rate-limit change to a live session's cached
// profile, matched by session_id like UpdateOctets. Called after a CoA (FUP
// throttle toggle or owner speed override) is acknowledged by the NAS, so
// the portal's live-usage panel reflects the rate the subscriber is
// actually getting rather than the value captured once at Accounting-Start
// — without this, a mid-session override or throttle change never reaches
// the cache row PortalSession reads from. Matched with the NAS, as
// UpdateOctets is.
func (s *SessionStore) UpdateSpeedProfile(ctx context.Context, nasIP, sessionID, rateLimit string) error {
	const q = `
		UPDATE live_sessions
		SET speed_profile = $2, updated_at = now()
		WHERE session_id = $1 AND nas_ip = $3`
	if _, err := s.pool.Exec(ctx, q, sessionID, rateLimit, nasIP); err != nil {
		return fmt.Errorf("cache: update speed profile for %q: %w", sessionID, err)
	}
	return nil
}

// defaultSweepInterval bounds how long a stale row can linger before
// StalenessSweeper reclaims it. Reads already filter on updated_at
// themselves (see get), so this only bounds table growth, not correctness.
const defaultSweepInterval = 10 * time.Minute

// StalenessSweeper deletes live_sessions rows whose Accounting-Stop never
// arrived — a crashed NAS, a lost packet, or a subscriber's connection
// dropping mid-session all leave a row nothing will ever delete otherwise.
type StalenessSweeper struct {
	pool     *pgxpool.Pool
	interval time.Duration
}

// NewStalenessSweeper constructs a StalenessSweeper. A zero or negative
// interval uses defaultSweepInterval.
func NewStalenessSweeper(pool *pgxpool.Pool, interval time.Duration) *StalenessSweeper {
	if interval <= 0 {
		interval = defaultSweepInterval
	}
	return &StalenessSweeper{pool: pool, interval: interval}
}

// Run sweeps on an interval until ctx is cancelled.
func (s *StalenessSweeper) Run(ctx context.Context) {
	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_, _ = s.pool.Exec(ctx,
				`DELETE FROM live_sessions WHERE updated_at < now() - ($1 * interval '1 second')`,
				SessionTTL.Seconds())
		}
	}
}

// formatAge renders a session duration as a compact human string.
func formatAge(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	hours := int(d.Hours())
	minutes := int(d.Minutes()) % 60
	if hours > 0 {
		return fmt.Sprintf("%dh%dm", hours, minutes)
	}
	return fmt.Sprintf("%dm", minutes)
}
