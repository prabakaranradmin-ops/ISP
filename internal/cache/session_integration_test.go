//go:build integration

// Integration tests for the live-session store.
//
// PostgreSQL is real, with the real migrations applied — the whole point of
// this layer is now the SQL (migration 036), so a fake would test nothing.
// Bring the database up with ./scripts/run_db_tests.sh, which sets
// TEST_DB_DSN.
//
// This used to run against a real in-process Redis (miniredis) instead, when
// live session state was a Redis cache. The assertions that were about
// Redis mechanics specifically — key format, key existence, SETNX — are
// gone; what they were really protecting (a session reads back intact, ages
// out when its Accounting-Stop is lost, and never reports a stale
// subscriber as online) is asserted here through the store's own API.
package cache_test

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maaransoft/isp-bss-oss/internal/cache"
	"github.com/maaransoft/isp-bss-oss/internal/radius"
)

const quota3TB = int64(3_543_348_019_200)

const testSubscriberID = 42

func newStore(t *testing.T) (*cache.SessionStore, *pgxpool.Pool) {
	t.Helper()
	dsn := os.Getenv("TEST_DB_DSN")
	if dsn == "" {
		t.Skip("TEST_DB_DSN not set — run via ./scripts/run_db_tests.sh")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect to test database: %v", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		t.Fatalf("ping test database: %v", err)
	}
	t.Cleanup(pool.Close)

	// live_sessions.subscriber_id carries an FK to subscribers, so the row
	// has to exist before a session can reference it.
	if _, err := pool.Exec(ctx,
		`TRUNCATE TABLE live_sessions, subscribers RESTART IDENTITY CASCADE`); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	seedSubscriber(ctx, t, pool, testSubscriberID)

	return cache.NewSessionStore(pool), pool
}

func seedSubscriber(ctx context.Context, t *testing.T, pool *pgxpool.Pool, id int) {
	t.Helper()
	_, err := pool.Exec(ctx, `
		INSERT INTO plans (id, name, rate_limit_string, volume_gb, fup_threshold_bytes, price, validity_days)
		VALUES (1, 'Test 100M', '100M/100M', 3300, $1, 999, 30)
		ON CONFLICT (id) DO NOTHING`, quota3TB)
	if err != nil {
		t.Fatalf("seed plan: %v", err)
	}
	_, err = pool.Exec(ctx, `
		INSERT INTO subscribers
			(id, caf_number, username, password_hash, mobile_number, plan_id, status, registered_state, plan_expiry)
		VALUES ($1, 'CAF-LIVE-001', 'live@isp', '$2a$12$seedhash', '+919000000001', 1, 'active', 'TN',
		        now() + interval '30 days')
		ON CONFLICT (id) DO NOTHING`, id)
	if err != nil {
		t.Fatalf("seed subscriber: %v", err)
	}
}

// putSession writes a session the way radiusd does at Accounting-Start, then
// applies the byte counters an Interim-Update would carry. Two steps because
// that is the real shape of the write path: Put has no octets to record yet.
func putSession(ctx context.Context, t *testing.T, store *cache.SessionStore, in, out int64) {
	t.Helper()
	err := store.Put(ctx, radius.LiveSession{
		SessionID:    "sess-live-001",
		SubscriberID: testSubscriberID,
		NasIP:        "10.10.0.1",
		AssignedIP:   "100.64.12.7",
		SpeedProfile: "100M/100M",
	})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	if in != 0 || out != 0 {
		if _, err := store.UpdateOctets(ctx, radius.SessionRef{NASIP: "10.10.0.1", SessionID: "sess-live-001"}, in, out); err != nil {
			t.Fatalf("UpdateOctets: %v", err)
		}
	}
}

// setQuotaAndAge sets the plan quota and back-dates the row, which no
// production path does — bytes_total is a plan attribute the daemon does not
// carry, and started_at/updated_at are always now() on the write path.
func setQuotaAndAge(ctx context.Context, t *testing.T, pool *pgxpool.Pool, quota int64, age time.Duration) {
	t.Helper()
	_, err := pool.Exec(ctx, `
		UPDATE live_sessions
		SET bytes_total = $2, started_at = now() - ($3 * interval '1 second')
		WHERE subscriber_id = $1`, testSubscriberID, quota, age.Seconds())
	if err != nil {
		t.Fatalf("set quota/age: %v", err)
	}
}

// TestSessionStore_RoundTrip verifies a session survives storage and reads back
// with its derived usage figures intact.
func TestSessionStore_RoundTrip(t *testing.T) {
	store, pool := newStore(t)
	ctx := context.Background()

	putSession(ctx, t, store, 2_000_000_000_000, 834_678_415_360)
	setQuotaAndAge(ctx, t, pool, quota3TB, 3*time.Hour+12*time.Minute)

	got, err := store.Get(ctx, testSubscriberID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got == nil {
		t.Fatal("want a session, got nil")
	}
	if got.SessionID != "sess-live-001" || got.NasIP != "10.10.0.1" {
		t.Errorf("round trip mismatch: %+v", got)
	}
	if want := int64(2_000_000_000_000 + 834_678_415_360); got.BytesUsed() != want {
		t.Errorf("bytes_used: want %d, got %d", want, got.BytesUsed())
	}
	if pct := got.PctUsed(); pct != 80 {
		t.Errorf("pct_used: want 80, got %d", pct)
	}
}

// TestSessionStore_OfflineIsNotAnError verifies a missing row reads as offline
// rather than failing the caller.
func TestSessionStore_OfflineIsNotAnError(t *testing.T) {
	store, _ := newStore(t)
	ctx := context.Background()

	got, err := store.Get(ctx, 999)
	if err != nil {
		t.Fatalf("a missing session must not error, got: %v", err)
	}
	if got != nil {
		t.Errorf("want nil for an offline subscriber, got %+v", got)
	}

	summary, err := store.GetActiveSession(ctx, 999)
	if err != nil || summary != nil {
		t.Errorf("health view: want (nil, nil), got (%+v, %v)", summary, err)
	}
	portalSession, err := store.Portal().GetActiveSession(ctx, 999)
	if err != nil || portalSession != nil {
		t.Errorf("portal view: want (nil, nil), got (%+v, %v)", portalSession, err)
	}
}

// TestSessionStore_HealthView verifies the health projection.
func TestSessionStore_HealthView(t *testing.T) {
	store, pool := newStore(t)
	ctx := context.Background()

	putSession(ctx, t, store, 2_000_000_000_000, 834_678_415_360)
	// Half a minute past 3h12m, not exactly on the boundary: SessionAge
	// truncates to whole minutes, so an exact 3h12m back-date flips between
	// "3h11m" and "3h12m" on sub-second jitter across the DB round trip.
	setQuotaAndAge(ctx, t, pool, quota3TB, 3*time.Hour+12*time.Minute+30*time.Second)

	summary, err := store.GetActiveSession(ctx, testSubscriberID)
	if err != nil {
		t.Fatalf("GetActiveSession: %v", err)
	}
	if summary == nil {
		t.Fatal("want a summary, got nil")
	}
	if summary.SessionID != "sess-live-001" {
		t.Errorf("session_id: got %q", summary.SessionID)
	}
	if summary.AssignedIP != "100.64.12.7" {
		t.Errorf("assigned_ip: got %q", summary.AssignedIP)
	}
	if summary.BytesTotal != quota3TB {
		t.Errorf("bytes_total: want %d, got %d", quota3TB, summary.BytesTotal)
	}
	if summary.PctUsed != 80 {
		t.Errorf("pct_used: want 80, got %d", summary.PctUsed)
	}
	if summary.SessionAge != "3h12m" {
		t.Errorf("session_age: want 3h12m, got %q", summary.SessionAge)
	}
}

// TestSessionStore_PortalView verifies the portal projection reports usage in GB.
func TestSessionStore_PortalView(t *testing.T) {
	store, pool := newStore(t)
	ctx := context.Background()

	putSession(ctx, t, store, 2_000_000_000_000, 834_678_415_360)
	setQuotaAndAge(ctx, t, pool, quota3TB, time.Hour)
	if _, err := pool.Exec(ctx,
		`UPDATE live_sessions SET fup_throttled = TRUE WHERE subscriber_id = $1`,
		testSubscriberID); err != nil {
		t.Fatalf("set fup_throttled: %v", err)
	}

	got, err := store.Portal().GetActiveSession(ctx, testSubscriberID)
	if err != nil {
		t.Fatalf("portal GetActiveSession: %v", err)
	}
	if got == nil {
		t.Fatal("want a session, got nil")
	}
	if !got.FUPThrottled {
		t.Error("fup_throttled must carry through to the portal view")
	}
	if got.BytesIn != 2_000_000_000_000 || got.BytesOut != 834_678_415_360 {
		t.Errorf("octets: got in=%d out=%d", got.BytesIn, got.BytesOut)
	}
	// 2_834_678_415_360 bytes is ~2640.0 GiB of a 3300 GiB quota.
	if got.GBIncluded.IntPart() != 3300 {
		t.Errorf("gb_included: want 3300, got %s", got.GBIncluded)
	}
	if got.GBUsed.IntPart() != 2640 {
		t.Errorf("gb_used: want 2640, got %s", got.GBUsed)
	}
	if got.PctUsed < 79.9 || got.PctUsed > 80.1 {
		t.Errorf("pct_used: want ~80, got %v", got.PctUsed)
	}
}

// TestSessionStore_UnlimitedPlan verifies an unlimited plan never reports a
// percentage, which would otherwise divide by zero.
func TestSessionStore_UnlimitedPlan(t *testing.T) {
	store, pool := newStore(t)
	ctx := context.Background()

	putSession(ctx, t, store, 2_000_000_000_000, 834_678_415_360)
	setQuotaAndAge(ctx, t, pool, 0, time.Hour) // 0 = unlimited

	summary, err := store.GetActiveSession(ctx, testSubscriberID)
	if err != nil {
		t.Fatalf("GetActiveSession: %v", err)
	}
	if summary.PctUsed != 0 {
		t.Errorf("an unlimited plan must report 0%%, got %d", summary.PctUsed)
	}

	portalSession, err := store.Portal().GetActiveSession(ctx, testSubscriberID)
	if err != nil {
		t.Fatalf("portal GetActiveSession: %v", err)
	}
	if portalSession.PctUsed != 0 {
		t.Errorf("an unlimited plan must report 0%%, got %v", portalSession.PctUsed)
	}
}

// TestSessionStore_Delete verifies a manual disconnect clears the session.
func TestSessionStore_Delete(t *testing.T) {
	store, _ := newStore(t)
	ctx := context.Background()

	putSession(ctx, t, store, 0, 0)
	if err := store.Delete(ctx, testSubscriberID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	got, err := store.Get(ctx, testSubscriberID)
	if err != nil || got != nil {
		t.Errorf("want (nil, nil) after delete, got (%+v, %v)", got, err)
	}
}

// TestSessionStore_DeleteBySessionID verifies the Accounting-Stop path, which
// keys on the NAS and Acct-Session-Id rather than subscriber id — the daemon
// does not re-resolve which subscriber a stop record belongs to.
func TestSessionStore_DeleteBySessionID(t *testing.T) {
	store, _ := newStore(t)
	ctx := context.Background()

	putSession(ctx, t, store, 0, 0)
	// Another NAS ending its own session of the same id, and updating it
	// first, leaves this subscriber's alone.
	if found, err := store.UpdateOctets(ctx, radius.SessionRef{NASIP: "10.10.0.9", SessionID: "sess-live-001"}, 7, 7); err != nil || found {
		t.Fatalf("another NAS's update: found=%v err=%v; it has no row here", found, err)
	}
	if err := store.DeleteBySessionID(ctx, radius.SessionRef{NASIP: "10.10.0.9", SessionID: "sess-live-001"}); err != nil {
		t.Fatal(err)
	}
	if got, err := store.Get(ctx, testSubscriberID); err != nil || got == nil || got.BytesIn != 0 {
		t.Fatalf("another NAS's session of the same id reached this one: %+v %v", got, err)
	}
	// Nor does another subscriber's record that names them.
	if _, err := store.UpdateOctets(ctx, radius.SessionRef{NASIP: "10.10.0.9", SessionID: "sess-live-001", Username: "someone-else"}, 8, 8); err != nil {
		t.Fatal(err)
	}
	if got, err := store.Get(ctx, testSubscriberID); err != nil || got == nil || got.BytesIn != 0 {
		t.Fatalf("another subscriber's record of the same id reached this one: %+v %v", got, err)
	}
	// The subscriber's own NAS, from an address it was not recorded under,
	// still reaches it by the record's User-Name.
	if found, err := store.UpdateOctets(ctx, radius.SessionRef{NASIP: "127.0.0.1", SessionID: "sess-live-001", Username: "live@isp"}, 9, 9); err != nil || !found {
		t.Fatalf("the subscriber's own update from a new address: found=%v err=%v", found, err)
	}
	if got, err := store.Get(ctx, testSubscriberID); err != nil || got == nil || got.BytesIn != 9 {
		t.Fatalf("the subscriber's own update from a new address: %+v %v", got, err)
	}
	if err := store.DeleteBySessionID(ctx, radius.SessionRef{NASIP: "10.10.0.1", SessionID: "sess-live-001"}); err != nil {
		t.Fatalf("DeleteBySessionID: %v", err)
	}
	got, err := store.Get(ctx, testSubscriberID)
	if err != nil || got != nil {
		t.Errorf("want (nil, nil) after stop, got (%+v, %v)", got, err)
	}
}

// TestSessionStore_ARateChangeReachesOnlyThatNASsSession — a CoA's new rate
// is written to the session it was sent to; another NAS's session with the
// same id belongs to someone else.
func TestSessionStore_ARateChangeReachesOnlyThatNASsSession(t *testing.T) {
	store, _ := newStore(t)
	ctx := context.Background()

	putSession(ctx, t, store, 0, 0)
	if err := store.UpdateSpeedProfile(ctx, "10.10.0.9", "sess-live-001", "1M/1M"); err != nil {
		t.Fatal(err)
	}
	if got, err := store.Get(ctx, testSubscriberID); err != nil || got == nil || got.SpeedProfile != "100M/100M" {
		t.Fatalf("another NAS's rate change reached this session: %+v %v", got, err)
	}
	if err := store.UpdateSpeedProfile(ctx, "10.10.0.1", "sess-live-001", "10M/10M"); err != nil {
		t.Fatal(err)
	}
	if got, err := store.Get(ctx, testSubscriberID); err != nil || got == nil || got.SpeedProfile != "10M/10M" {
		t.Errorf("the session's own rate change: %+v %v", got, err)
	}
}

// TestSessionStore_StaleSessionReadsAsOffline verifies a session whose
// Accounting-Stop was lost ages out rather than showing a subscriber online
// forever. This is what the Redis TTL used to do for free; on Postgres it is
// an explicit updated_at predicate in the read query, so it needs a test of
// its own rather than being a property of the storage engine.
func TestSessionStore_StaleSessionReadsAsOffline(t *testing.T) {
	store, pool := newStore(t)
	ctx := context.Background()

	putSession(ctx, t, store, 0, 0)

	// Back-date updated_at past SessionTTL, standing in for a session that
	// stopped receiving Interim-Updates.
	_, err := pool.Exec(ctx, `
		UPDATE live_sessions
		SET updated_at = now() - ($2 * interval '1 second')
		WHERE subscriber_id = $1`,
		testSubscriberID, (cache.SessionTTL + time.Minute).Seconds())
	if err != nil {
		t.Fatalf("age the row: %v", err)
	}

	got, err := store.Get(ctx, testSubscriberID)
	if err != nil {
		t.Fatalf("Get on a stale session: %v", err)
	}
	if got != nil {
		t.Error("a session past its TTL must read as offline")
	}
}

// TestSessionStore_InterimUpdateRefreshesStaleness verifies an Interim-Update
// brings a nearly-stale session back into the live window — the counterpart
// to the test above, and the reason updated_at is written on every update
// rather than only at start.
func TestSessionStore_InterimUpdateRefreshesStaleness(t *testing.T) {
	store, pool := newStore(t)
	ctx := context.Background()

	putSession(ctx, t, store, 0, 0)
	_, err := pool.Exec(ctx, `
		UPDATE live_sessions
		SET updated_at = now() - ($2 * interval '1 second')
		WHERE subscriber_id = $1`,
		testSubscriberID, (cache.SessionTTL + time.Minute).Seconds())
	if err != nil {
		t.Fatalf("age the row: %v", err)
	}

	if _, err := store.UpdateOctets(ctx, radius.SessionRef{NASIP: "10.10.0.1", SessionID: "sess-live-001"}, 500, 600); err != nil {
		t.Fatalf("UpdateOctets: %v", err)
	}

	got, err := store.Get(ctx, testSubscriberID)
	if err != nil {
		t.Fatalf("Get after refresh: %v", err)
	}
	if got == nil {
		t.Fatal("an Interim-Update must bring a stale session back into the live window")
	}
	if got.BytesIn != 500 || got.BytesOut != 600 {
		t.Errorf("octets: want in=500 out=600, got in=%d out=%d", got.BytesIn, got.BytesOut)
	}
}

// TestSessionStore_ReconnectReplacesPriorSession verifies a subscriber
// reconnecting (new Acct-Session-Id, no Stop for the old one) reads as the
// new session, and that the stale byte counters do not carry over into it.
// The old row stays until it ages out: it is on another NAS, so it may be a
// second connection (see TestSessionStore_ARedialFromTheSameDeviceReplacesItsRow
// for when it is replaced).
func TestSessionStore_ReconnectReplacesPriorSession(t *testing.T) {
	store, _ := newStore(t)
	ctx := context.Background()

	putSession(ctx, t, store, 111, 222)

	err := store.Put(ctx, radius.LiveSession{
		SessionID:    "sess-live-002",
		SubscriberID: testSubscriberID,
		NasIP:        "10.10.0.2",
		AssignedIP:   "100.64.12.8",
		SpeedProfile: "50M/50M",
	})
	if err != nil {
		t.Fatalf("Put on reconnect: %v", err)
	}

	got, err := store.Get(ctx, testSubscriberID)
	if err != nil || got == nil {
		t.Fatalf("Get after reconnect: (%+v, %v)", got, err)
	}
	if got.SessionID != "sess-live-002" {
		t.Errorf("session_id: want the new session, got %q", got.SessionID)
	}
	if got.BytesIn != 0 || got.BytesOut != 0 {
		t.Errorf("a new session must start from zero, got in=%d out=%d", got.BytesIn, got.BytesOut)
	}
}

// TestSessionStore_OneConnectionEndingLeavesTheOtherOnline — a subscriber
// holding two connections (a second paid line, or a registered phone on the
// hotspot of the MikroTik that also serves their home router) is online
// until both have ended, and each connection's updates reach its own record.
//
// There used to be one row per subscriber. The second Start overwrote the
// first, and the second's Stop deleted the row, so a subscriber whose phone
// left the hotspot read as offline everywhere while their home line ran on.
// "Online" is also what a suspension checks before it sends a disconnect,
// so suspending that subscriber left the home line at full service.
func TestSessionStore_OneConnectionEndingLeavesTheOtherOnline(t *testing.T) {
	store, _ := newStore(t)
	ctx := context.Background()

	putSession(ctx, t, store, 111, 222) // the home line: sess-live-001 on 10.10.0.1
	phone := radius.SessionRef{NASIP: "10.10.0.1", SessionID: "sess-phone"}
	if err := store.Put(ctx, radius.LiveSession{
		SessionID: phone.SessionID, SubscriberID: testSubscriberID,
		NasIP: phone.NASIP, AssignedIP: "100.64.12.9", SpeedProfile: "100M/100M",
	}); err != nil {
		t.Fatalf("Put the phone's session: %v", err)
	}
	if got, err := store.Get(ctx, testSubscriberID); err != nil || got == nil || got.SessionID != phone.SessionID {
		t.Fatalf("with both up, the newest connection is the one shown: %+v %v", got, err)
	}

	// The home line's next interim reaches the home line.
	if _, err := store.UpdateOctets(ctx, radius.SessionRef{NASIP: "10.10.0.1", SessionID: "sess-live-001"}, 333, 444); err != nil {
		t.Fatalf("UpdateOctets: %v", err)
	}
	// The phone leaves the hotspot.
	if err := store.DeleteBySessionID(ctx, phone); err != nil {
		t.Fatalf("DeleteBySessionID: %v", err)
	}

	got, err := store.Get(ctx, testSubscriberID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got == nil {
		t.Fatal("the home line is still connected, but the subscriber reads as offline")
	}
	if got.SessionID != "sess-live-001" || got.BytesIn != 333 || got.BytesOut != 444 {
		t.Errorf("want the home line with its own counters (333/444), got %+v", got)
	}
	// What a suspension asks before it sends the disconnect.
	if summary, err := store.GetActiveSession(ctx, testSubscriberID); err != nil || summary == nil || summary.NasIP != "10.10.0.1" {
		t.Errorf("a suspension now would find no session to end: %+v %v", summary, err)
	}
}

// liveSessionIDs lists the subscriber's live_sessions rows by session id.
func liveSessionIDs(ctx context.Context, t *testing.T, pool *pgxpool.Pool) []string {
	t.Helper()
	rows, err := pool.Query(ctx,
		`SELECT session_id FROM live_sessions WHERE subscriber_id = $1 ORDER BY session_id`, testSubscriberID)
	if err != nil {
		t.Fatalf("list rows: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var sid string
		if err := rows.Scan(&sid); err != nil {
			t.Fatal(err)
		}
		out = append(out, sid)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestSessionStore_ARedialFromTheSameDeviceReplacesItsRow — a router
// redialling after its Accounting-Stop was lost replaces its own old row, as
// the one-row-per-subscriber table used to, and nothing else: not another
// device's session beside it, not the same device's session on another NAS
// or by another kind of login, and not a session with no device, which
// cannot be told from a second line.
func TestSessionStore_ARedialFromTheSameDeviceReplacesItsRow(t *testing.T) {
	store, pool := newStore(t)
	ctx := context.Background()
	put := func(sid, nas, mac string, mab bool) {
		t.Helper()
		if err := store.Put(ctx, radius.LiveSession{
			SessionID: sid, SubscriberID: testSubscriberID, NasIP: nas, DeviceMAC: mac, MAB: mab,
		}); err != nil {
			t.Fatalf("Put %s: %v", sid, err)
		}
	}
	const router, phone = "AA:BB:CC:00:00:01", "AA:BB:CC:00:00:02"
	put("router-1", "10.10.0.1", router, false)
	put("phone-1", "10.10.0.1", phone, true)
	put("router-elsewhere", "10.10.0.2", router, false)
	put("router-by-mac", "10.10.0.1", router, true)
	put("no-device-1", "10.10.0.1", "", false)

	put("router-2", "10.10.0.1", router, false) // the router redials
	put("no-device-2", "10.10.0.1", "", false)

	got := fmt.Sprint(liveSessionIDs(ctx, t, pool))
	if want := "[no-device-1 no-device-2 phone-1 router-2 router-by-mac router-elsewhere]"; got != want {
		t.Errorf("rows after the redial:\n want %s\n got  %s", want, got)
	}
}

// TestSessionStore_TwoConnectionsSharingAnIDKeepTheirOwnCounters — the
// record's own subscriber is matched by User-Name only when its NAS has no
// row for the session id. Two of a subscriber's NASes that happened to issue
// one id would otherwise both take every update either of them sent.
func TestSessionStore_TwoConnectionsSharingAnIDKeepTheirOwnCounters(t *testing.T) {
	store, pool := newStore(t)
	ctx := context.Background()
	for _, nas := range []string{"10.10.0.1", "10.10.0.2"} {
		if err := store.Put(ctx, radius.LiveSession{SessionID: "shared", SubscriberID: testSubscriberID, NasIP: nas}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.UpdateOctets(ctx, radius.SessionRef{NASIP: "10.10.0.1", SessionID: "shared", Username: "live@isp"}, 5, 6); err != nil {
		t.Fatal(err)
	}
	var in2, out2 int64
	if err := pool.QueryRow(ctx,
		`SELECT bytes_in, bytes_out FROM live_sessions WHERE nas_ip = '10.10.0.2' AND session_id = 'shared'`).Scan(&in2, &out2); err != nil {
		t.Fatal(err)
	}
	if in2 != 0 || out2 != 0 {
		t.Errorf("one NAS's update reached the other NAS's session: %d/%d", in2, out2)
	}
	if err := store.DeleteBySessionID(ctx, radius.SessionRef{NASIP: "10.10.0.1", SessionID: "shared", Username: "live@isp"}); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(liveSessionIDs(ctx, t, pool)); got != "[shared]" {
		t.Errorf("one NAS's Stop must end only its own session, rows left: %s", got)
	}
}

// TestSessionStore_ANASReissuingASessionIDMovesItsRow — a NAS that restarts
// its session ids and gives one still live here to another subscriber has
// ended the old session; the row is the new subscriber's from then on, as
// in session history (session-id-reused).
func TestSessionStore_ANASReissuingASessionIDMovesItsRow(t *testing.T) {
	store, pool := newStore(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
		INSERT INTO subscribers
			(id, caf_number, username, password_hash, mobile_number, plan_id, status, registered_state, plan_expiry)
		VALUES (43, 'CAF-LIVE-043', 'other@isp', '$2a$12$seedhash', '+919000000043', 1, 'active', 'TN',
		        now() + interval '30 days')`); err != nil {
		t.Fatalf("seed the second subscriber: %v", err)
	}
	putSession(ctx, t, store, 111, 222)
	if err := store.Put(ctx, radius.LiveSession{SessionID: "sess-live-001", SubscriberID: 43, NasIP: "10.10.0.1"}); err != nil {
		t.Fatalf("Put the reissued id: %v", err)
	}
	if got, err := store.Get(ctx, 43); err != nil || got == nil || got.BytesIn != 0 {
		t.Errorf("the new holder of the id should be online from zero: %+v %v", got, err)
	}
	if got, err := store.Get(ctx, testSubscriberID); err != nil || got != nil {
		t.Errorf("the old holder's session ended when the NAS reissued its id: %+v %v", got, err)
	}
}

// TestSessionStore_ARestoredRowKeepsWhenItsSessionBegan — a row an
// Interim-Update puts back is dated from the session's start, not from the
// moment it was restored, so its age on the Sessions screen stays true.
func TestSessionStore_ARestoredRowKeepsWhenItsSessionBegan(t *testing.T) {
	store, _ := newStore(t)
	ctx := context.Background()
	began := time.Now().Add(-3 * time.Hour)
	if err := store.Put(ctx, radius.LiveSession{
		SessionID: "restored", SubscriberID: testSubscriberID, NasIP: "10.10.0.1", StartedAt: began,
	}); err != nil {
		t.Fatal(err)
	}
	got, err := store.Get(ctx, testSubscriberID)
	if err != nil || got == nil {
		t.Fatalf("Get: %+v %v", got, err)
	}
	if d := got.StartedAt.Sub(began); d < -time.Second || d > time.Second {
		t.Errorf("started_at %v, want %v", got.StartedAt, began)
	}
}

// TestStalenessSweeper_DeletesAgedRows verifies the sweep actually removes
// what the read predicate already hides — without it the table accumulates
// one permanent row per subscriber that ever connected.
func TestStalenessSweeper_DeletesAgedRows(t *testing.T) {
	store, pool := newStore(t)
	ctx := context.Background()

	putSession(ctx, t, store, 0, 0)
	_, err := pool.Exec(ctx, `
		UPDATE live_sessions
		SET updated_at = now() - ($2 * interval '1 second')
		WHERE subscriber_id = $1`,
		testSubscriberID, (cache.SessionTTL + time.Minute).Seconds())
	if err != nil {
		t.Fatalf("age the row: %v", err)
	}

	sweepCtx, cancel := context.WithCancel(ctx)
	go cache.NewStalenessSweeper(pool, 20*time.Millisecond).Run(sweepCtx)
	defer cancel()

	deadline := time.Now().Add(3 * time.Second)
	for {
		var n int
		if err := pool.QueryRow(ctx,
			`SELECT count(*) FROM live_sessions WHERE subscriber_id = $1`,
			testSubscriberID).Scan(&n); err != nil {
			t.Fatalf("count rows: %v", err)
		}
		if n == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the sweeper did not delete the aged row")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
