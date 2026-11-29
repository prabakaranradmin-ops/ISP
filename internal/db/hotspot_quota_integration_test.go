//go:build integration

// Voucher data-cap persistence — FR-HSP-001 | migration 035.
//
// The SQL half of cap enforcement. What matters here is which grants the scan
// selects: a cap of 0 means unlimited and must never be read as "exhausted",
// and subscriber-backed grants must stay out of it entirely so a subscriber
// the FUP scanner only throttled is not disconnected by this path as well.
package db_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"layeh.com/radius/rfc2866"

	"github.com/maaransoft/isp-bss-oss/internal/db"
	"github.com/maaransoft/isp-bss-oss/internal/hotspot"
	ispradius "github.com/maaransoft/isp-bss-oss/internal/radius"
)

// seedRedeemedVoucher creates a voucher with the given cap and redeems it for
// mac, returning the grant id.
func seedRedeemedVoucher(ctx context.Context, t *testing.T, store *db.HotspotStore, hash, mac string, capBytes int64) int64 {
	t.Helper()
	if _, err := store.CreateVoucher(ctx, hotspot.NewVoucher{
		CodeHash: hash, CodePrefix: "HS-CAP", PlanID: 1,
		DurationMinutes: 120, DataCapBytes: capBytes, CreatedBy: "owner",
	}); err != nil {
		t.Fatalf("CreateVoucher: %v", err)
	}
	grantID, err := store.RedeemVoucher(ctx, hash, mac, nil)
	if err != nil || grantID == 0 {
		t.Fatalf("RedeemVoucher: id=%d err=%v", grantID, err)
	}
	return grantID
}

func TestFR_HSP_001_UsageIsMeteredOnTheGrant(t *testing.T) {
	database, pool := newTestDB(t)
	ctx := context.Background()

	seedPlan(ctx, t, pool, 1, "Hotspot", "10M/10M", 0, "", "20.00")
	seedNAS(ctx, t, pool, 1, "203.0.113.10", true)
	store := database.Hotspot()

	const mac = "AA:BB:CC:DD:EE:01"
	grantID := seedRedeemedVoucher(ctx, t, store, "hash-cap-1", mac, 1_073_741_824)

	matched, err := store.RecordGrantUsage(ctx, mac, "sess-1", "10.10.0.1", 500_000_000)
	if err != nil {
		t.Fatalf("RecordGrantUsage: %v", err)
	}
	if !matched {
		t.Fatal("a live grant must be matched")
	}

	var used int64
	var sessionID, nasIP string
	if err := pool.QueryRow(ctx, `
		SELECT bytes_used, COALESCE(session_id,''), COALESCE(host(nas_ip_address),'')
		  FROM hotspot_grants WHERE id = $1`, grantID).Scan(&used, &sessionID, &nasIP); err != nil {
		t.Fatalf("read grant: %v", err)
	}
	if used != 500_000_000 || sessionID != "sess-1" || nasIP != "10.10.0.1" {
		t.Errorf("grant state: used=%d session=%q nas=%q", used, sessionID, nasIP)
	}

	// Interim updates report a running total, so a second update assigns rather
	// than accumulates. Adding would multiply usage by the number of updates
	// and exhaust the voucher in minutes.
	if _, err := store.RecordGrantUsage(ctx, mac, "sess-1", "10.10.0.1", 800_000_000); err != nil {
		t.Fatalf("second RecordGrantUsage: %v", err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT bytes_used FROM hotspot_grants WHERE id = $1`, grantID).Scan(&used); err != nil {
		t.Fatalf("re-read grant: %v", err)
	}
	if used != 800_000_000 {
		t.Errorf("octets must be assigned, not accumulated: want 800000000, got %d", used)
	}
}

// grantUsage reads what the quota scan compares against the cap, and the
// session a disconnect would be sent to.
func grantUsage(ctx context.Context, t *testing.T, pool *pgxpool.Pool, grantID int64) (used int64, sessionID, nasIP string) {
	t.Helper()
	if err := pool.QueryRow(ctx, `
		SELECT bytes_used, COALESCE(session_id,''), COALESCE(host(nas_ip_address),'')
		  FROM hotspot_grants WHERE id = $1`, grantID).Scan(&used, &sessionID, &nasIP); err != nil {
		t.Fatalf("read grant %d: %v", grantID, err)
	}
	return used, sessionID, nasIP
}

// TestFR_HSP_001_AVoucherCountsEverySessionItsDeviceOpens — a voucher's cap
// is for the voucher, and a device holds one for hours, reconnecting
// whenever its Wi-Fi drops, the phone sleeps, or the success page's "turn
// Wi-Fi off and on" is followed. Each reconnection is a new RADIUS session
// whose counters start again at zero. Assigning the session's running total
// to the grant reset its usage at every reconnection, so a 1 GB voucher
// never reached its cap as long as no single session did.
func TestFR_HSP_001_AVoucherCountsEverySessionItsDeviceOpens(t *testing.T) {
	database, pool := newTestDB(t)
	ctx := context.Background()

	seedPlan(ctx, t, pool, 1, "Hotspot", "10M/10M", 0, "", "20.00")
	seedNAS(ctx, t, pool, 1, "203.0.113.10", true)
	store := database.Hotspot()

	const mac = "AA:BB:CC:DD:EE:11"
	const gb = 1_000_000_000
	grantID := seedRedeemedVoucher(ctx, t, store, "hash-two-sessions", mac, gb)

	record := func(session string, bytes int64) {
		t.Helper()
		matched, err := store.RecordGrantUsage(ctx, mac, session, "10.10.0.1", bytes)
		if err != nil || !matched {
			t.Fatalf("RecordGrantUsage(%s, %d): matched=%v err=%v", session, bytes, matched, err)
		}
	}

	// The first session: Start, an interim update, its Stop.
	record("sess-a", 0)
	record("sess-a", 500_000_000)
	record("sess-a", 700_000_000)

	// The device reconnects: a new session, counting from zero again.
	record("sess-b", 0)
	if used, sid, _ := grantUsage(ctx, t, pool, grantID); used != 700_000_000 || sid != "sess-b" {
		t.Fatalf("after the reconnect: want 700000000 used on sess-b, got %d on %q — "+
			"a new session's zero must not wipe what the voucher already used", used, sid)
	}
	record("sess-b", 400_000_000)
	if used, _, _ := grantUsage(ctx, t, pool, grantID); used != 1_100_000_000 {
		t.Fatalf("want both sessions counted (1100000000), got %d", used)
	}

	over, err := store.ListGrantsOverCap(ctx, 100)
	if err != nil {
		t.Fatalf("ListGrantsOverCap: %v", err)
	}
	if len(over) != 1 || over[0].GrantID != grantID {
		t.Fatalf("a voucher past its cap across two sessions must be found, got %+v", over)
	}
	// The disconnect goes to the session that is running, not the one that
	// already ended.
	if over[0].SessionID != "sess-b" || over[0].NASIP != "10.10.0.1" {
		t.Errorf("the scan must carry the live session, got %+v", over[0])
	}
}

// TestFR_HSP_001_ALateRecordFromAnEndedSessionIsNotCountedTwice — accounting
// is retransmitted and can arrive late, so a record for a session the
// device has since replaced must neither add that session's usage again nor
// point the grant's disconnect at the dead session.
func TestFR_HSP_001_ALateRecordFromAnEndedSessionIsNotCountedTwice(t *testing.T) {
	database, pool := newTestDB(t)
	ctx := context.Background()

	seedPlan(ctx, t, pool, 1, "Hotspot", "10M/10M", 0, "", "20.00")
	seedNAS(ctx, t, pool, 1, "203.0.113.10", true)
	store := database.Hotspot()

	const mac = "AA:BB:CC:DD:EE:12"
	grantID := seedRedeemedVoucher(ctx, t, store, "hash-late", mac, 10_000_000_000)

	record := func(session string, bytes int64) {
		t.Helper()
		if matched, err := store.RecordGrantUsage(ctx, mac, session, "10.10.0.1", bytes); err != nil || !matched {
			t.Fatalf("RecordGrantUsage(%s, %d): matched=%v err=%v", session, bytes, matched, err)
		}
	}
	record("sess-a", 0)
	record("sess-a", 600_000_000)
	record("sess-b", 0)
	record("sess-b", 100_000_000)
	// sess-a's Stop, retransmitted after sess-b began.
	record("sess-a", 600_000_000)
	// An interim update for sess-a that was overtaken by a later one.
	record("sess-a", 300_000_000)

	used, sid, _ := grantUsage(ctx, t, pool, grantID)
	if used != 700_000_000 {
		t.Errorf("want 600000000 + 100000000 = 700000000 used, got %d", used)
	}
	if sid != "sess-b" {
		t.Errorf("a late record for an ended session must not become the disconnect target, got %q", sid)
	}

	record("sess-b", 250_000_000)
	if used, _, _ := grantUsage(ctx, t, pool, grantID); used != 850_000_000 {
		t.Errorf("want 600000000 + 250000000 = 850000000 used, got %d", used)
	}
}

// TestFR_HSP_001_RecordsArrivingTogetherAreAllCounted — radiusd handles
// accounting concurrently, and a grant's total is a sum over its sessions.
// Under READ COMMITTED an UPDATE that waited for another transaction's lock
// on the grant re-reads that one row and nothing else, so two records summing
// at once would each miss the other's session and leave the total short.
//
// Made deterministic rather than left to timing: the test holds the grant's
// row lock until both records are queued behind it, which is the moment the
// race needs.
func TestFR_HSP_001_RecordsArrivingTogetherAreAllCounted(t *testing.T) {
	database, pool := newTestDB(t)
	ctx := context.Background()

	seedPlan(ctx, t, pool, 1, "Hotspot", "10M/10M", 0, "", "20.00")
	seedNAS(ctx, t, pool, 1, "203.0.113.10", true)
	store := database.Hotspot()

	const mac = "AA:BB:CC:DD:EE:14"
	grantID := seedRedeemedVoucher(ctx, t, store, "hash-together", mac, 100_000_000_000)

	hold, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = hold.Rollback(ctx) }()
	if _, err := hold.Exec(ctx, `SELECT id FROM hotspot_grants WHERE id = $1 FOR UPDATE`, grantID); err != nil {
		t.Fatalf("lock grant: %v", err)
	}

	var lockWaitersBefore int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM pg_stat_activity
		 WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&lockWaitersBefore); err != nil {
		t.Fatalf("count lock waiters: %v", err)
	}

	const each = 100_000_000
	errs := make(chan error, 2)
	for _, session := range []string{"sess-x", "sess-y"} {
		go func() {
			matched, err := store.RecordGrantUsage(ctx, mac, session, "10.10.0.1", each)
			if err == nil && !matched {
				err = fmt.Errorf("%s: no grant matched", session)
			}
			errs <- err
		}()
	}

	deadline := time.Now().Add(10 * time.Second)
	for {
		var waiting int
		if err := pool.QueryRow(ctx, `
			SELECT count(*) FROM pg_stat_activity
			 WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&waiting); err != nil {
			t.Fatalf("count lock waiters: %v", err)
		}
		if waiting-lockWaitersBefore >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("both records never queued behind the grant's lock (%d waiting)", waiting-lockWaitersBefore)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := hold.Commit(ctx); err != nil {
		t.Fatalf("release grant: %v", err)
	}
	for i := 0; i < 2; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("RecordGrantUsage: %v", err)
		}
	}

	if used, _, _ := grantUsage(ctx, t, pool, grantID); used != 2*each {
		t.Errorf("want both sessions counted (%d), got %d", 2*each, used)
	}
}

// TestFR_HSP_001_UsageIsChargedToOneGrant — a device that redeems a second
// voucher while its first is still live holds two grants. A session is
// authorised by one of them and is that grant's usage; charging it to both
// spent the second voucher's cap on traffic the first already paid for.
func TestFR_HSP_001_UsageIsChargedToOneGrant(t *testing.T) {
	database, pool := newTestDB(t)
	ctx := context.Background()

	seedPlan(ctx, t, pool, 1, "Hotspot", "10M/10M", 0, "", "20.00")
	seedNAS(ctx, t, pool, 1, "203.0.113.10", true)
	store := database.Hotspot()

	const mac = "AA:BB:CC:DD:EE:13"
	first := seedRedeemedVoucher(ctx, t, store, "hash-first", mac, 10_000_000_000)
	if matched, err := store.RecordGrantUsage(ctx, mac, "sess-a", "10.10.0.1", 400_000_000); err != nil || !matched {
		t.Fatalf("RecordGrantUsage: matched=%v err=%v", matched, err)
	}
	second := seedRedeemedVoucher(ctx, t, store, "hash-second", mac, 10_000_000_000)
	if matched, err := store.RecordGrantUsage(ctx, mac, "sess-a", "10.10.0.1", 500_000_000); err != nil || !matched {
		t.Fatalf("RecordGrantUsage: matched=%v err=%v", matched, err)
	}

	if used, _, _ := grantUsage(ctx, t, pool, first); used != 500_000_000 {
		t.Errorf("the session's own grant: want 500000000, got %d", used)
	}
	if used, _, _ := grantUsage(ctx, t, pool, second); used != 0 {
		t.Errorf("a grant the session was not authorised by must not be charged for it, got %d", used)
	}
}

// voucherPoD records the disconnects the quota scan sends.
type voucherPoD struct{ sent []string }

func (p *voucherPoD) Disconnect(_ context.Context, nasIP, sessionID string) error {
	p.sent = append(p.sent, nasIP+"/"+sessionID)
	return nil
}

// TestFR_HSP_001_AReconnectingDeviceStillRunsOutOfItsVoucher sends a
// voucher device's accounting the way a MikroTik does — over UDP to the real
// daemon, wired as cmd/radiusd wires it — through one session, a
// reconnection and part of a second, and then runs the real quota scan.
// Neither session reaches the cap; the two together do.
func TestFR_HSP_001_AReconnectingDeviceStillRunsOutOfItsVoucher(t *testing.T) {
	database, pool := newTestDB(t)
	ctx := context.Background()

	seedPlan(ctx, t, pool, 1, "Hotspot", "10M/10M", 0, "", "20.00")
	seedNAS(ctx, t, pool, 1, "203.0.113.10", true)
	store := database.Hotspot()

	const mac = "AA:BB:CC:DD:EE:21"
	grantID := seedRedeemedVoucher(ctx, t, store, "hash-e2e-reconnect", mac, 1_000_000_000)

	acctAddr := startAccountingDaemon(t, database, func(d *ispradius.RadiusDaemon) {
		d.SetGrantUsageDB(store)
	})
	send := func(session string, status rfc2866.AcctStatusType, in, out uint32) {
		t.Helper()
		sendAccounting(t, acctAddr, acctPacket(t, acctPacketOpts{
			SessionID: session, Username: mac, Status: status,
			InputOctets: in, OutputOctets: out, NASIP: "198.51.100.4",
		}))
	}

	send("hs-a", rfc2866.AcctStatusType_Value_Start, 0, 0)
	send("hs-a", rfc2866.AcctStatusType_Value_InterimUpdate, 300_000_000, 100_000_000)
	send("hs-a", rfc2866.AcctStatusType_Value_Stop, 500_000_000, 200_000_000)
	send("hs-b", rfc2866.AcctStatusType_Value_Start, 0, 0)
	send("hs-b", rfc2866.AcctStatusType_Value_InterimUpdate, 250_000_000, 150_000_000)

	if used, sid, nas := grantUsage(ctx, t, pool, grantID); used != 1_100_000_000 || sid != "hs-b" || nas != "198.51.100.4" {
		t.Fatalf("want 1100000000 used on hs-b at 198.51.100.4, got %d on %q at %q", used, sid, nas)
	}

	pod := &voucherPoD{}
	ended, err := hotspot.NewQuotaScanner(store, pod, 0).ScanOnce(ctx)
	if err != nil {
		t.Fatalf("ScanOnce: %v", err)
	}
	if ended != 1 {
		t.Fatalf("a voucher whose two sessions passed its cap must be ended, %d were", ended)
	}
	if len(pod.sent) != 1 || pod.sent[0] != "198.51.100.4/hs-b" {
		t.Errorf("the disconnect must go to the session that is running, got %v", pod.sent)
	}
	if sub, err := store.AuthorizeMAC(ctx, mac, 1); err != nil || sub != nil {
		t.Errorf("the spent voucher must stop authorising its device: sub=%+v err=%v", sub, err)
	}
}

// TestFR_HSP_001_TheAppRoleCanMeterAVoucher — radiusd runs as bss_app, and a
// table it cannot write fails every voucher record into an error counter,
// leaving every cap unenforced without a single failed request to show it.
func TestFR_HSP_001_TheAppRoleCanMeterAVoucher(t *testing.T) {
	_, pool := newTestDB(t)
	ctx := context.Background()

	var exists bool
	if err := pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT FROM pg_roles WHERE rolname = 'bss_app')`).Scan(&exists); err != nil {
		t.Fatalf("look up bss_app: %v", err)
	}
	if !exists {
		t.Skip("bss_app does not exist in this database; migration 019 did not run")
	}
	for _, table := range []string{"hotspot_grants", "hotspot_grant_sessions"} {
		for _, priv := range []string{"SELECT", "INSERT", "UPDATE"} {
			var ok bool
			if err := pool.QueryRow(ctx,
				`SELECT has_table_privilege('bss_app', $1, $2)`, table, priv).Scan(&ok); err != nil {
				t.Fatalf("has_table_privilege(%s, %s): %v", table, priv, err)
			}
			if !ok {
				t.Errorf("bss_app lacks %s on %s, which RecordGrantUsage needs", priv, table)
			}
		}
	}
}

func TestFR_HSP_001_OverCapScanSelectsOnlyExhaustedVoucherGrants(t *testing.T) {
	database, pool := newTestDB(t)
	ctx := context.Background()

	seedPlan(ctx, t, pool, 1, "Hotspot", "10M/10M", 0, "", "20.00")
	seedSubscriber(ctx, t, pool, 1, seedOpts{Username: "sub@isp", PlanID: 1})
	seedNAS(ctx, t, pool, 1, "203.0.113.10", true)
	store := database.Hotspot()

	// Over its cap — the one that should be selected.
	const overMAC = "AA:BB:CC:DD:EE:01"
	overID := seedRedeemedVoucher(ctx, t, store, "hash-over", overMAC, 1_000_000)
	if _, err := store.RecordGrantUsage(ctx, overMAC, "sess-over", "10.10.0.1", 1_500_000); err != nil {
		t.Fatalf("meter over: %v", err)
	}

	// Under its cap.
	const underMAC = "AA:BB:CC:DD:EE:02"
	seedRedeemedVoucher(ctx, t, store, "hash-under", underMAC, 1_000_000)
	if _, err := store.RecordGrantUsage(ctx, underMAC, "sess-under", "10.10.0.1", 400_000); err != nil {
		t.Fatalf("meter under: %v", err)
	}

	// Uncapped: 0 is the column default and means unlimited. Reading it as
	// "immediately exhausted" would cut off every voucher issued without a cap.
	const uncappedMAC = "AA:BB:CC:DD:EE:03"
	seedRedeemedVoucher(ctx, t, store, "hash-uncapped", uncappedMAC, 0)
	if _, err := store.RecordGrantUsage(ctx, uncappedMAC, "sess-unl", "10.10.0.1", 9_000_000_000); err != nil {
		t.Fatalf("meter uncapped: %v", err)
	}

	// A subscriber-backed grant with heavy usage. Metered in
	// subscriber_session_history and policed by FUP; this scan must ignore it,
	// or a subscriber the other path only throttled gets disconnected here.
	const subMAC = "AA:BB:CC:DD:EE:04"
	if _, err := store.GrantForSubscriber(ctx, subMAC, 1, nil, 120); err != nil {
		t.Fatalf("GrantForSubscriber: %v", err)
	}
	if _, err := store.RecordGrantUsage(ctx, subMAC, "sess-sub", "10.10.0.1", 9_000_000_000); err != nil {
		t.Fatalf("meter subscriber grant: %v", err)
	}

	over, err := store.ListGrantsOverCap(ctx, 100)
	if err != nil {
		t.Fatalf("ListGrantsOverCap: %v", err)
	}
	if len(over) != 1 {
		t.Fatalf("want exactly the exhausted voucher grant, got %d: %+v", len(over), over)
	}
	if over[0].GrantID != overID {
		t.Errorf("want grant %d, got %d", overID, over[0].GrantID)
	}
	if over[0].SessionID != "sess-over" || over[0].NASIP != "10.10.0.1" {
		t.Errorf("the scan must carry what a disconnect needs, got %+v", over[0])
	}
	if over[0].CapBytes != 1_000_000 || over[0].BytesUsed != 1_500_000 {
		t.Errorf("usage/cap: %+v", over[0])
	}
}

// TestFR_HSP_001_ExhaustionIsAConditionalClaim — two scanner replicas must not
// both count the same exhaustion, and the loser needs to know it lost.
func TestFR_HSP_001_ExhaustionIsAConditionalClaim(t *testing.T) {
	database, pool := newTestDB(t)
	ctx := context.Background()

	seedPlan(ctx, t, pool, 1, "Hotspot", "10M/10M", 0, "", "20.00")
	seedNAS(ctx, t, pool, 1, "203.0.113.10", true)
	store := database.Hotspot()

	const mac = "AA:BB:CC:DD:EE:05"
	grantID := seedRedeemedVoucher(ctx, t, store, "hash-race", mac, 1_000)
	if _, err := store.RecordGrantUsage(ctx, mac, "sess-race", "10.10.0.1", 5_000); err != nil {
		t.Fatalf("meter: %v", err)
	}

	const racers = 8
	results := make(chan bool, racers)
	start := make(chan struct{})
	for i := 0; i < racers; i++ {
		go func() {
			<-start
			ok, err := store.MarkGrantExhausted(ctx, grantID)
			if err != nil {
				t.Errorf("MarkGrantExhausted: %v", err)
			}
			results <- ok
		}()
	}
	close(start)

	won := 0
	for i := 0; i < racers; i++ {
		if <-results {
			won++
		}
	}
	if won != 1 {
		t.Fatalf("exactly one scan may claim an exhaustion, %d of %d did", won, racers)
	}

	// exhausted_at distinguishes "your data ran out" from "your time ran out" —
	// revoked_at alone cannot, and the two need different answers at a counter.
	var exhausted, revoked *string
	if err := pool.QueryRow(ctx,
		`SELECT exhausted_at::text, revoked_at::text FROM hotspot_grants WHERE id = $1`, grantID).
		Scan(&exhausted, &revoked); err != nil {
		t.Fatalf("read grant: %v", err)
	}
	if exhausted == nil || revoked == nil {
		t.Errorf("both timestamps must be set: exhausted=%v revoked=%v", exhausted, revoked)
	}

	// And it stops authorising immediately — the property that actually ends
	// access, since the NAS re-authenticates the MAC.
	sub, err := store.AuthorizeMAC(ctx, mac, 1)
	if err != nil {
		t.Fatalf("AuthorizeMAC: %v", err)
	}
	if sub != nil {
		t.Error("an exhausted voucher must stop authorising, or the device simply reconnects")
	}

	// It also drops out of the scan rather than being swept forever.
	over, err := store.ListGrantsOverCap(ctx, 100)
	if err != nil {
		t.Fatalf("ListGrantsOverCap: %v", err)
	}
	if len(over) != 0 {
		t.Errorf("a revoked grant must not remain in the over-cap scan, got %d", len(over))
	}
}

// TestFR_HSP_001_MeteringIgnoresDeadGrants — usage arriving for a voucher that
// already expired or was revoked must not resurrect it.
func TestFR_HSP_001_MeteringIgnoresDeadGrants(t *testing.T) {
	database, pool := newTestDB(t)
	ctx := context.Background()

	seedPlan(ctx, t, pool, 1, "Hotspot", "10M/10M", 0, "", "20.00")
	seedNAS(ctx, t, pool, 1, "203.0.113.10", true)
	store := database.Hotspot()

	const mac = "AA:BB:CC:DD:EE:06"
	grantID := seedRedeemedVoucher(ctx, t, store, "hash-dead", mac, 1_000_000)
	if ok, err := store.RevokeGrant(ctx, grantID); err != nil || !ok {
		t.Fatalf("RevokeGrant: ok=%v err=%v", ok, err)
	}

	matched, err := store.RecordGrantUsage(ctx, mac, "sess-dead", "10.10.0.1", 5_000_000)
	if err != nil {
		t.Fatalf("RecordGrantUsage: %v", err)
	}
	if matched {
		t.Error("a revoked grant must not accept usage — the caller counts these as unmatched, " +
			"which is how sessions outliving their authorisation become visible")
	}

	// And an unknown MAC likewise.
	if matched, err := store.RecordGrantUsage(ctx, "FF:FF:FF:FF:FF:FF", "s", "10.10.0.1", 1); err != nil {
		t.Fatalf("RecordGrantUsage(unknown): %v", err)
	} else if matched {
		t.Error("an unknown MAC must not match a grant")
	}
}
