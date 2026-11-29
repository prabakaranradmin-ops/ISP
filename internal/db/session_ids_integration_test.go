//go:build integration

package db_test

import (
	"context"
	"errors"
	"strconv"
	"testing"

	"github.com/maaransoft/isp-bss-oss/internal/api"
	"github.com/maaransoft/isp-bss-oss/internal/radius"
)

// A session is its NAS and its Acct-Session-Id together — FR-AAA-003,
// FR-OBS-003.
//
// The id alone is not unique: RFC 2866 asks only that it pair a session's
// Start with its Stop, and MikroTik's is reported to coincide between
// routers and to restart after a reboot. Keyed on the id alone, a second
// NAS's session was never recorded, its usage landed on the first's
// subscriber, its Stop closed their session, and a disconnect could reach
// either.

func TestFR_AAA_003_TwoNASesCanIssueTheSameSessionID(t *testing.T) {
	ctx := context.Background()
	d, pool := newTestDB(t)
	seedPlan(ctx, t, pool, 1, "Home 50", "50M/50M", 0, "", "500.00")
	seedSubscriber(ctx, t, pool, 1, seedOpts{Username: "on-nas-a", MobileNumber: "+919820000701"})
	seedSubscriber(ctx, t, pool, 2, seedOpts{Username: "on-nas-b", MobileNumber: "+919820000702"})
	s := d.FUP()
	const id, nasA, nasB = "81200075", "10.0.0.1", "10.0.0.2"

	for _, st := range []radius.SessionStart{
		{SubscriberID: 1, SessionID: id, NASIP: nasA, AssignedIP: "100.64.0.1"},
		{SubscriberID: 2, SessionID: id, NASIP: nasB, AssignedIP: "100.64.0.2"},
	} {
		if err := s.OpenSession(ctx, st); err != nil {
			t.Fatal(err)
		}
	}
	if got := countRows(ctx, t, pool,
		`SELECT count(*) FROM subscriber_session_history WHERE session_id = '81200075' AND stop_time IS NULL`); got != 2 {
		t.Fatalf("open rows for the id %d; want one per NAS", got)
	}

	// Each NAS's interim update lands on its own session.
	if ok, err := s.UpdateSessionOctets(ctx, radius.SessionRef{NASIP: nasB, SessionID: id}, 5_000_000_000, 7); err != nil || !ok {
		t.Fatalf("NAS B's update: %v %v", ok, err)
	}
	if got := countRows(ctx, t, pool,
		`SELECT input_octets FROM subscriber_session_history WHERE subscriber_id = 1`); got != 0 {
		t.Errorf("NAS B's usage was put on NAS A's subscriber: %d octets", got)
	}
	if got := countRows(ctx, t, pool,
		`SELECT input_octets FROM subscriber_session_history WHERE subscriber_id = 2`); got != 5_000_000_000 {
		t.Errorf("NAS B's subscriber shows %d octets", got)
	}

	// The operator names the NAS, or is told to.
	if _, _, err := s.ResolveSessionSubscriber(ctx, id, ""); !errors.Is(err, api.ErrSessionAmbiguous) {
		t.Errorf("resolving an id two NASes hold, without a NAS: %v; want ErrSessionAmbiguous", err)
	}
	sub, nas, err := s.ResolveSessionSubscriber(ctx, id, nasB)
	if err != nil || sub != 2 || nas != nasB {
		t.Errorf("resolving it on NAS B: %d %s %v", sub, nas, err)
	}

	// NAS A disowning its session closes NAS A's row only.
	if err := s.CloseGoneSession(ctx, nasA, id); err != nil {
		t.Fatal(err)
	}
	if got := countRows(ctx, t, pool,
		`SELECT count(*) FROM subscriber_session_history WHERE subscriber_id = 2 AND stop_time IS NULL`); got != 1 {
		t.Error("NAS A disowning its session closed NAS B's")
	}
	// With one left, the id alone finds it again.
	if sub, _, err := s.ResolveSessionSubscriber(ctx, id, ""); err != nil || sub != 2 {
		t.Errorf("the one remaining session: %d %v", sub, err)
	}

	// NAS B's Stop closes NAS B's session, and nothing else.
	if _, err := s.StopSession(ctx, radius.SessionRef{NASIP: nasA, SessionID: id}, 1, 1, "User-Request"); err != nil {
		t.Fatal(err)
	}
	if got := countRows(ctx, t, pool,
		`SELECT count(*) FROM subscriber_session_history WHERE subscriber_id = 2 AND stop_time IS NULL`); got != 1 {
		t.Error("a Stop from NAS A closed NAS B's session")
	}
	if ok, err := s.StopSession(ctx, radius.SessionRef{NASIP: nasB, SessionID: id}, 9, 9, "User-Request"); err != nil || !ok {
		t.Errorf("NAS B's Stop: %v %v", ok, err)
	}

	// Even one router holding a session on each of two NASes under one id
	// is two sessions, not a retransmit of one.
	for _, nas := range []string{nasA, nasB} {
		if err := s.OpenSession(ctx, radius.SessionStart{SubscriberID: 1, SessionID: "81300001",
			NASIP: nas, DeviceMAC: "D4:CA:6D:00:07:09"}); err != nil {
			t.Fatal(err)
		}
	}
	if got := countRows(ctx, t, pool,
		`SELECT count(*) FROM subscriber_session_history WHERE session_id = '81300001' AND stop_time IS NULL`); got != 2 {
		t.Errorf("one router on two NASes under one id: %d open; want 2", got)
	}
}

// A NAS that sends no NAS-IP-Address is named by the packet's source
// address, which can change mid-session (a router with two paths to this
// server). Its updates and Stop still reach its session through the
// record's User-Name — but only its own subscriber's, never another's that
// happens to share the id.
func TestFR_AAA_003_ARecordFromAnUnexpectedAddressReachesOnlyItsOwnSubscriber(t *testing.T) {
	ctx := context.Background()
	d, pool := newTestDB(t)
	seedPlan(ctx, t, pool, 1, "Home 50", "50M/50M", 0, "", "500.00")
	seedSubscriber(ctx, t, pool, 1, seedOpts{Username: "moving-nas", MobileNumber: "+919820000721"})
	seedSubscriber(ctx, t, pool, 2, seedOpts{Username: "elsewhere", MobileNumber: "+919820000722"})
	s := d.FUP()
	for _, st := range []radius.SessionStart{
		{SubscriberID: 1, SessionID: "81500001", NASIP: "10.0.0.1"},
		{SubscriberID: 2, SessionID: "81500002", NASIP: "10.0.0.2"},
		// One router on two NASes under one id.
		{SubscriberID: 1, SessionID: "81500003", NASIP: "10.0.0.1"},
		{SubscriberID: 1, SessionID: "81500003", NASIP: "10.0.0.2", DeviceMAC: "D4:CA:6D:00:07:21"},
	} {
		if err := s.OpenSession(ctx, st); err != nil {
			t.Fatal(err)
		}
	}
	octets := func(sessionID, nas string) int {
		t.Helper()
		return countRows(ctx, t, pool, `SELECT input_octets FROM subscriber_session_history
			 WHERE session_id = '`+sessionID+`' AND nas_ip_address = '`+nas+`'::inet`)
	}

	// Its own session, from an address it was not recorded under.
	moved := radius.SessionRef{NASIP: "127.0.0.1", SessionID: "81500001", Username: "moving-nas"}
	if ok, err := s.UpdateSessionOctets(ctx, moved, 111, 0); err != nil || !ok || octets("81500001", "10.0.0.1") != 111 {
		t.Errorf("an update from a new address for the subscriber's own session: %v %v", ok, err)
	}

	// Another subscriber's session with the id is never reached that way.
	stranger := radius.SessionRef{NASIP: "127.0.0.1", SessionID: "81500002", Username: "moving-nas"}
	if ok, err := s.UpdateSessionOctets(ctx, stranger, 999, 0); err != nil || ok || octets("81500002", "10.0.0.2") != 0 {
		t.Errorf("an update reached another subscriber's session through the fallback: %v %v", ok, err)
	}
	if ok, err := s.StopSession(ctx, stranger, 999, 0, "User-Request"); err != nil || ok {
		t.Errorf("a Stop closed another subscriber's session through the fallback: %v %v", ok, err)
	}

	// When the NAS named does have the session, only that one is touched,
	// even though the subscriber has another with the id elsewhere.
	here := radius.SessionRef{NASIP: "10.0.0.2", SessionID: "81500003", Username: "moving-nas"}
	if ok, err := s.UpdateSessionOctets(ctx, here, 333, 0); err != nil || !ok {
		t.Fatalf("update on the NAS that has it: %v %v", ok, err)
	}
	if a, b := octets("81500003", "10.0.0.1"), octets("81500003", "10.0.0.2"); a != 0 || b != 333 {
		t.Errorf("NAS 10.0.0.2's update: 10.0.0.1 row %d, 10.0.0.2 row %d; want 0, 333", a, b)
	}

	// And the Stop, by the same rule.
	if ok, err := s.StopSession(ctx, moved, 222, 0, "User-Request"); err != nil || !ok {
		t.Errorf("a Stop from a new address for the subscriber's own session: %v %v", ok, err)
	}
}

// A NAS that hands an id still open here to a different session — another
// subscriber, or another device — has ended the old one without a Stop.
// The old row is closed and the new one recorded; a true retransmit is not.
func TestFR_AAA_003_ANASReusingASessionIDEndsTheOldSession(t *testing.T) {
	ctx := context.Background()
	d, pool := newTestDB(t)
	seedPlan(ctx, t, pool, 1, "Home 50", "50M/50M", 0, "", "500.00")
	seedSubscriber(ctx, t, pool, 1, seedOpts{Username: "before-reboot", MobileNumber: "+919820000711"})
	seedSubscriber(ctx, t, pool, 2, seedOpts{Username: "after-reboot", MobileNumber: "+919820000712"})
	s := d.FUP()
	const nas = "10.0.0.1"
	open := func(st radius.SessionStart) {
		t.Helper()
		st.NASIP = nas
		if err := s.OpenSession(ctx, st); err != nil {
			t.Fatalf("open %+v: %v", st, err)
		}
	}
	state := func(sub int, sessionID string) (open, closedReused int) {
		t.Helper()
		where := ` WHERE subscriber_id = ` + strconv.Itoa(sub) + ` AND session_id = '` + sessionID + `'`
		open = countRows(ctx, t, pool,
			`SELECT count(*) FROM subscriber_session_history`+where+` AND stop_time IS NULL`)
		closedReused = countRows(ctx, t, pool,
			`SELECT count(*) FROM subscriber_session_history`+where+` AND terminate_cause = 'session-id-reused'`)
		return open, closedReused
	}

	// Another subscriber, after the NAS restarted its ids.
	open(radius.SessionStart{SubscriberID: 1, SessionID: "81000001", DeviceMAC: "D4:CA:6D:00:07:01"})
	open(radius.SessionStart{SubscriberID: 2, SessionID: "81000001", DeviceMAC: "D4:CA:6D:00:07:02"})
	if o, c := state(1, "81000001"); o != 0 || c != 1 {
		t.Errorf("the old session: %d open, %d closed as reused; want 0, 1", o, c)
	}
	if o, _ := state(2, "81000001"); o != 1 {
		t.Errorf("the new session: %d open; want 1", o)
	}

	// The same subscriber from another device is a different session too.
	open(radius.SessionStart{SubscriberID: 2, SessionID: "81000001", DeviceMAC: "D4:CA:6D:00:07:03"})
	if o, c := state(2, "81000001"); o != 1 || c != 1 {
		t.Errorf("the same id from another of their devices: %d open, %d reused; want 1, 1", o, c)
	}

	// The same Start again is a retransmit: nothing closed, nothing added.
	open(radius.SessionStart{SubscriberID: 2, SessionID: "81000001", DeviceMAC: "D4:CA:6D:00:07:03"})
	if o, c := state(2, "81000001"); o != 1 || c != 1 {
		t.Errorf("a retransmitted Start: %d open, %d reused; want 1, 1", o, c)
	}
	// Including one with no device, matched as no device.
	open(radius.SessionStart{SubscriberID: 1, SessionID: "81000002"})
	open(radius.SessionStart{SubscriberID: 1, SessionID: "81000002"})
	if o, c := state(1, "81000002"); o != 1 || c != 0 {
		t.Errorf("a retransmitted Start with no device: %d open, %d reused; want 1, 0", o, c)
	}
	// A row with no device (from before migration 077) whose id comes back
	// from a device is not the same session: no device is not "any device".
	open(radius.SessionStart{SubscriberID: 1, SessionID: "81000002", DeviceMAC: "D4:CA:6D:00:07:04"})
	if o, c := state(1, "81000002"); o != 1 || c != 1 {
		t.Errorf("the no-device row's id from a device: %d open, %d reused; want 1, 1", o, c)
	}
}
