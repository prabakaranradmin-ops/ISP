//go:build integration

package db_test

import (
	"context"
	"sort"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/maaransoft/isp-bss-oss/internal/billing"
	"github.com/maaransoft/isp-bss-oss/internal/radius"
)

// Closing session-history rows whose Accounting-Stop is never coming —
// FR-AAA-003, FR-AAA-002 | migration 077.
//
// Closing one too few leaves a subscriber online for good: counted against
// their connection limit, summed by the FUP scanner, sent CoA it cannot
// receive. Closing one too many is worse, because the row is the session's
// only handle: its interim updates stop matching, so its usage stops counting;
// throttles and disconnects stop reaching it; and it drops out of the
// connection count, so the limit stops holding.

// startedAgo moves a session's start back by secs, so the order of the rows
// is the test's rather than the clock's.
func startedAgo(ctx context.Context, t *testing.T, pool *pgxpool.Pool, sessionID string, secs int) {
	t.Helper()
	if _, err := pool.Exec(ctx, `
		UPDATE subscriber_session_history
		   SET start_time = now() - make_interval(secs => $2)
		 WHERE session_id = $1`, sessionID, secs); err != nil {
		t.Fatalf("backdate %s: %v", sessionID, err)
	}
}

func openSessions(ctx context.Context, t *testing.T, pool *pgxpool.Pool) []string {
	t.Helper()
	rows, err := pool.Query(ctx, `SELECT session_id FROM subscriber_session_history WHERE stop_time IS NULL`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// A session is superseded when the same device dials the same NAS again,
// not whenever the subscriber has a newer session there: a registered phone
// joining the hotspot, or a second line they pay for, is not their router
// redialling.
func TestFR_AAA_003_OnlyTheSameDeviceDiallingAgainSupersedesASession(t *testing.T) {
	ctx := context.Background()
	d, pool := newTestDB(t)
	seedPlan(ctx, t, pool, 1, "Home 50", "50M/50M", 0, "", "500.00")
	for id, name := range map[int]string{
		1: "home-and-phone", 2: "two-lines", 3: "redialled", 4: "legacy", 5: "legacy-two",
	} {
		seedSubscriber(ctx, t, pool, id, seedOpts{Username: name, MobileNumber: "+91982000050" + string(rune('0'+id))})
	}
	b := d.Billing()
	extra := extraConnectionProduct(ctx, t, b, "EXTRA-CONN", true)
	for _, sub := range []int{2, 5} {
		if _, err := b.AttachProduct(ctx, billing.AttachRequest{SubscriberID: sub, ProductID: extra.ID}, "meena"); err != nil {
			t.Fatal(err)
		}
	}
	s := d.FUP()
	const nas = "10.0.0.1"
	for _, st := range []struct {
		radius.SessionStart
		ago int
	}{
		// Their router, then their phone on the hotspot of the same NAS, then
		// the phone again after walking out of range and back.
		{radius.SessionStart{SubscriberID: 1, SessionID: "home", DeviceMAC: "D4:CA:6D:00:01:01"}, 50},
		{radius.SessionStart{SubscriberID: 1, SessionID: "phone", DeviceMAC: "AA:BB:CC:00:01:01", MAB: true}, 40},
		{radius.SessionStart{SubscriberID: 1, SessionID: "phone-again", DeviceMAC: "AA:BB:CC:00:01:01", MAB: true}, 30},
		// A laptop dialling PPPoE, and registered on the hotspot too: one
		// MAC, two kinds of connection, neither a redial of the other.
		{radius.SessionStart{SubscriberID: 1, SessionID: "laptop-pppoe", DeviceMAC: "AA:BB:CC:00:01:09"}, 45},
		{radius.SessionStart{SubscriberID: 1, SessionID: "laptop-hotspot", DeviceMAC: "AA:BB:CC:00:01:09", MAB: true}, 35},
		// Two routers, and they pay for two connections.
		{radius.SessionStart{SubscriberID: 2, SessionID: "line-a", DeviceMAC: "D4:CA:6D:00:02:01"}, 50},
		{radius.SessionStart{SubscriberID: 2, SessionID: "line-b", DeviceMAC: "D4:CA:6D:00:02:02"}, 40},
		// One router whose Stop was lost, then the same router dialling
		// again: the old one has demonstrably ended.
		{radius.SessionStart{SubscriberID: 3, SessionID: "lost-stop", DeviceMAC: "D4:CA:6D:00:03:01"}, 50},
		{radius.SessionStart{SubscriberID: 3, SessionID: "redial", DeviceMAC: "D4:CA:6D:00:03:01"}, 40},
		// Before migration 077 no device was recorded. One connection is all
		// they pay for, so a newer session means the old one ended.
		{radius.SessionStart{SubscriberID: 4, SessionID: "pre-077"}, 50},
		{radius.SessionStart{SubscriberID: 4, SessionID: "after-077", DeviceMAC: "D4:CA:6D:00:04:01"}, 40},
		// The same, but they pay for two: the old one may be the other line.
		{radius.SessionStart{SubscriberID: 5, SessionID: "pre-077-b"}, 50},
		{radius.SessionStart{SubscriberID: 5, SessionID: "second-line", DeviceMAC: "D4:CA:6D:00:05:01"}, 40},
	} {
		st.NASIP = nas
		if err := s.OpenSession(ctx, st.SessionStart); err != nil {
			t.Fatalf("open %s: %v", st.SessionID, err)
		}
		startedAgo(ctx, t, pool, st.SessionID, st.ago)
	}
	// The same router on a different NAS is a different session, not a
	// redial of this one.
	if err := s.OpenSession(ctx, radius.SessionStart{SubscriberID: 3, SessionID: "other-nas",
		NASIP: "10.0.0.2", DeviceMAC: "D4:CA:6D:00:03:01"}); err != nil {
		t.Fatal(err)
	}
	startedAgo(ctx, t, pool, "other-nas", 60)

	closed, err := s.CloseSupersededSessions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"after-077", "home", "laptop-hotspot", "laptop-pppoe", "line-a", "line-b", "other-nas",
		"phone-again", "pre-077-b", "redial", "second-line"}
	if got := openSessions(ctx, t, pool); !equalStrings(got, want) {
		t.Errorf("open after the sweep %v\nwant %v", got, want)
	}
	if closed != 3 {
		t.Errorf("closed %d; want 3 (phone, lost-stop, pre-077)", closed)
	}

	// Closed as of the moment its successor began, which is the latest it
	// can have been alive, and saying why.
	var stopped, successor time.Time
	var cause string
	if err := pool.QueryRow(ctx, `
		SELECT o.stop_time, o.terminate_cause, n.start_time
		  FROM subscriber_session_history o, subscriber_session_history n
		 WHERE o.session_id = 'lost-stop' AND n.session_id = 'redial'`).Scan(&stopped, &cause, &successor); err != nil {
		t.Fatal(err)
	}
	if !stopped.Equal(successor) || cause != "superseded-no-acct-stop" {
		t.Errorf("lost-stop closed at %v (%q); want %v, superseded-no-acct-stop", stopped, cause, successor)
	}

	// What the rows are for, after the sweep: both paid lines still count,
	// and a throttle or disconnect still reaches the home router.
	if n, err := s.OpenConnections(ctx, 2, ""); err != nil || n != 2 {
		t.Errorf("open connections for the two-line subscriber: %d %v, want 2", n, err)
	}
	sessions, err := s.ListSubscriberNASSessions(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	var reachable []string
	for _, x := range sessions {
		reachable = append(reachable, x.SessionID)
	}
	sort.Strings(reachable)
	if !equalStrings(reachable, []string{"home", "laptop-hotspot", "laptop-pppoe", "phone-again"}) {
		t.Errorf("sessions a CoA reaches for the home-and-phone subscriber: %v", reachable)
	}
	if ok, err := s.UpdateSessionOctets(ctx, radius.SessionRef{NASIP: nas, SessionID: "home"}, 10, 20); err != nil || !ok {
		t.Errorf("the home router's interim update no longer matches its row (%v %v): its usage stops counting", ok, err)
	}
}

// A NAS that restarts holds none of the sessions it had: they are closed as
// of when it said so, and only on that NAS.
func TestFR_AAA_003_ANASRestartClosesTheSessionsItHeld(t *testing.T) {
	ctx := context.Background()
	d, pool := newTestDB(t)
	seedPlan(ctx, t, pool, 1, "Home 50", "50M/50M", 0, "", "500.00")
	seedSubscriber(ctx, t, pool, 1, seedOpts{Username: "anand", MobileNumber: "+919820000601"})
	seedSubscriber(ctx, t, pool, 2, seedOpts{Username: "bindu", MobileNumber: "+919820000602"})
	s := d.FUP()
	for _, st := range []struct {
		sub     int
		id, nas string
		ago     int
	}{
		{1, "before-power-cut", "10.0.0.1", 3600},
		{2, "also-before", "10.0.0.1", 600},
		{1, "ended-earlier", "10.0.0.1", 7200},
		{2, "on-another-nas", "10.0.0.2", 3600},
		{1, "since-boot", "10.0.0.1", 0},
	} {
		if err := s.OpenSession(ctx, radius.SessionStart{SubscriberID: st.sub, SessionID: st.id, NASIP: st.nas}); err != nil {
			t.Fatal(err)
		}
		startedAgo(ctx, t, pool, st.id, st.ago)
	}
	if _, err := s.StopSession(ctx, radius.SessionRef{NASIP: "10.0.0.1", SessionID: "ended-earlier"}, 5, 5, "User-Request"); err != nil {
		t.Fatal(err)
	}
	var endedAt time.Time
	if err := pool.QueryRow(ctx,
		`SELECT stop_time FROM subscriber_session_history WHERE session_id = 'ended-earlier'`).Scan(&endedAt); err != nil {
		t.Fatal(err)
	}

	// The NAS sent its Accounting-On a minute ago; "since-boot" began after.
	sent := time.Now().Add(-time.Minute).Truncate(time.Microsecond)
	closed, err := s.CloseNASSessions(ctx, "10.0.0.1", sent, "NAS-Reboot")
	if err != nil {
		t.Fatal(err)
	}
	if closed != 2 {
		t.Errorf("closed %d; want 2", closed)
	}
	if got, want := openSessions(ctx, t, pool), []string{"on-another-nas", "since-boot"}; !equalStrings(got, want) {
		t.Errorf("open after the restart %v; want %v", got, want)
	}
	var stopped time.Time
	var cause string
	if err := pool.QueryRow(ctx, `SELECT stop_time, terminate_cause FROM subscriber_session_history
		 WHERE session_id = 'before-power-cut'`).Scan(&stopped, &cause); err != nil {
		t.Fatal(err)
	}
	if !stopped.Equal(sent) || cause != "NAS-Reboot" {
		t.Errorf("closed at %v (%q); want %v, NAS-Reboot", stopped, cause, sent)
	}
	if err := pool.QueryRow(ctx, `SELECT stop_time, terminate_cause FROM subscriber_session_history
		 WHERE session_id = 'ended-earlier'`).Scan(&stopped, &cause); err != nil {
		t.Fatal(err)
	}
	if !stopped.Equal(endedAt) || cause != "User-Request" {
		t.Errorf("a session that had already stopped was rewritten: %v %q", stopped, cause)
	}

	// The same record again, retransmitted: nothing left to close.
	if again, err := s.CloseNASSessions(ctx, "10.0.0.1", sent, "NAS-Reboot"); err != nil || again != 0 {
		t.Errorf("a retransmitted Accounting-On closed %d (%v)", again, err)
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// HasOpenSession is what a status or plan change asks when the live-session
// cache says offline: an open row of the subscriber's own, and nobody
// else's, is a session to reach; a closed one is not.
func TestFR_BIL_004_SessionHistoryTellsAStatusChangeThereIsASession(t *testing.T) {
	ctx := context.Background()
	d, pool := newTestDB(t)
	seedPlan(ctx, t, pool, 1, "Home 50", "50M/50M", 0, "", "500.00")
	seedSubscriber(ctx, t, pool, 1, seedOpts{Username: "online", MobileNumber: "+919820000601"})
	seedSubscriber(ctx, t, pool, 2, seedOpts{Username: "ended", MobileNumber: "+919820000602"})
	seedSubscriber(ctx, t, pool, 3, seedOpts{Username: "never", MobileNumber: "+919820000603"})
	s := d.FUP()
	for _, st := range []radius.SessionStart{
		{SubscriberID: 1, SessionID: "up", NASIP: "10.0.0.1"},
		{SubscriberID: 2, SessionID: "down", NASIP: "10.0.0.1"},
	} {
		if err := s.OpenSession(ctx, st); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.StopSession(ctx, radius.SessionRef{NASIP: "10.0.0.1", SessionID: "down"}, 1, 1, "User-Request"); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[int]bool{1: true, 2: false, 3: false} {
		got, err := s.HasOpenSession(ctx, id)
		if err != nil {
			t.Fatalf("subscriber %d: %v", id, err)
		}
		if got != want {
			t.Errorf("subscriber %d: open=%v, want %v", id, got, want)
		}
	}
}
