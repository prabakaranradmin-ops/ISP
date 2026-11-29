// RADIUS accounting tests — FR-AAA-003 | DDS §5.2.
//
// Deliberately not behind the `integration` build tag, unlike this package's
// other internal tests. Everything here runs fully in-process — no external
// store at all since the move off Redis — and the defect these cover
// (accounting acknowledged and thrown away) survived precisely because the
// checks that would have caught it were not in the default `go test ./...`
// run.
package radius

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"layeh.com/radius"
	"layeh.com/radius/rfc2865"
	"layeh.com/radius/rfc2866"
	"layeh.com/radius/rfc2869"
	"layeh.com/radius/rfc3162"
	"layeh.com/radius/rfc4818"
)

var acctSecret = []byte("acct-testing123")

// ── Test doubles ────────────────────────────────────────────────────────────

// acctRecorder captures what the daemon asked the store to persist.
type acctRecorder struct {
	mu sync.Mutex

	starts   []acctStartCall
	updates  []acctOctetCall
	stops    []acctStopCall
	restarts []acctRestartCall

	// matched is what Update/Stop report; false models a record arriving for a
	// session this system has no open row for.
	matched bool
	err     error
}

// acctStartCall is what an Accounting-Start asked the store to record.
type acctStartCall = SessionStart

type acctOctetCall struct {
	NASIP     string
	SessionID string
	Username  string
	In, Out   int64
}

type acctStopCall struct {
	NASIP     string
	SessionID string
	Username  string
	In, Out   int64
	Cause     string
}

func (s *acctRecorder) OpenSession(_ context.Context, in SessionStart) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	s.starts = append(s.starts, in)
	return nil
}

func (s *acctRecorder) UpdateSessionOctets(_ context.Context, ref SessionRef, in, out int64) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return false, s.err
	}
	s.updates = append(s.updates, acctOctetCall{ref.NASIP, ref.SessionID, ref.Username, in, out})
	return s.matched, nil
}

func (s *acctRecorder) StopSession(_ context.Context, ref SessionRef, in, out int64, cause string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return false, s.err
	}
	s.stops = append(s.stops, acctStopCall{ref.NASIP, ref.SessionID, ref.Username, in, out, cause})
	return s.matched, nil
}

type acctRestartCall struct {
	NASIP string
	By    time.Time
	Cause string
}

func (s *acctRecorder) CloseNASSessions(_ context.Context, nasIP string, by time.Time, cause string) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return 0, s.err
	}
	s.restarts = append(s.restarts, acctRestartCall{nasIP, by, cause})
	return 3, nil
}

func (s *acctRecorder) restartCalls() []acctRestartCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]acctRestartCall(nil), s.restarts...)
}

func (s *acctRecorder) snapshot() ([]acctStartCall, []acctOctetCall, []acctStopCall) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]acctStartCall(nil), s.starts...),
		append([]acctOctetCall(nil), s.updates...),
		append([]acctStopCall(nil), s.stops...)
}

// acctSubscriberDB resolves usernames to subscribers.
type acctSubscriberDB struct {
	subs map[string]*Subscriber
}

func (db *acctSubscriberDB) GetSubscriberByUsername(_ context.Context, username string) (*Subscriber, error) {
	return db.subs[username], nil
}

// acctMABDB resolves MACs, standing in for the hotspot store.
type acctMABDB struct {
	byMAC map[string]*Subscriber
}

func (db *acctMABDB) AuthorizeMAC(_ context.Context, mac string, _ int) (*Subscriber, error) {
	return db.byMAC[mac], nil
}

// acctWriter captures the responses the handler writes.
type acctWriter struct {
	mu      sync.Mutex
	packets []*radius.Packet
}

func (w *acctWriter) Write(p *radius.Packet) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.packets = append(w.packets, p)
	return nil
}

func (w *acctWriter) count() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.packets)
}

func (w *acctWriter) last() *radius.Packet {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.packets) == 0 {
		return nil
	}
	return w.packets[len(w.packets)-1]
}

// ── Harness ─────────────────────────────────────────────────────────────────

func acctDaemon(t *testing.T, store AccountingStore) *RadiusDaemon {
	t.Helper()

	d := NewRadiusDaemon(":0", acctSecret, &acctSubscriberDB{
		subs: map[string]*Subscriber{
			"pppoe@isp": {ID: 42, Username: "pppoe@isp", Status: "active"},
		},
	}, []byte("verifier-secret-32-bytes-minimum-len"))
	d.SetAccountingStore(store)
	d.SetMABQuerier(&acctMABDB{byMAC: map[string]*Subscriber{
		"AA:BB:CC:DD:EE:FF": {ID: 77, Username: "hotspot@isp", Status: "active"},
		// A voucher-backed grant: authorised, but with no subscriber row behind
		// it, which AuthorizeMAC reports as id 0.
		"11:22:33:44:55:66": {ID: 0, Username: "voucher:9", Status: "active"},
	}})
	return d
}

// acctOpts describes one accounting packet.
type acctOpts struct {
	SessionID       string
	Username        string
	Status          rfc2866.AcctStatusType
	InputOctets     uint32
	OutputOctets    uint32
	InputGigawords  uint32
	OutputGigawords uint32
	NASIP           string
	FramedIP        string
	DelegatedIPv6   string
	FramedIPv6      string
	Cause           rfc2866.AcctTerminateCause
	OmitSessionID   bool
	CallingStation  string
	DelaySeconds    uint32
	SessionSeconds  uint32
}

func acctRequest(t *testing.T, o acctOpts) *radius.Request {
	t.Helper()
	pkt := radius.New(radius.CodeAccountingRequest, acctSecret)

	if err := rfc2866.AcctStatusType_Set(pkt, o.Status); err != nil {
		t.Fatalf("set Acct-Status-Type: %v", err)
	}
	if !o.OmitSessionID {
		if err := rfc2866.AcctSessionID_SetString(pkt, o.SessionID); err != nil {
			t.Fatalf("set Acct-Session-Id: %v", err)
		}
	}
	if o.Username != "" {
		if err := rfc2865.UserName_SetString(pkt, o.Username); err != nil {
			t.Fatalf("set User-Name: %v", err)
		}
	}
	if err := rfc2866.AcctInputOctets_Set(pkt, rfc2866.AcctInputOctets(o.InputOctets)); err != nil {
		t.Fatalf("set Acct-Input-Octets: %v", err)
	}
	if err := rfc2866.AcctOutputOctets_Set(pkt, rfc2866.AcctOutputOctets(o.OutputOctets)); err != nil {
		t.Fatalf("set Acct-Output-Octets: %v", err)
	}
	if o.InputGigawords > 0 {
		if err := rfc2869.AcctInputGigawords_Set(pkt, rfc2869.AcctInputGigawords(o.InputGigawords)); err != nil {
			t.Fatalf("set Acct-Input-Gigawords: %v", err)
		}
	}
	if o.OutputGigawords > 0 {
		if err := rfc2869.AcctOutputGigawords_Set(pkt, rfc2869.AcctOutputGigawords(o.OutputGigawords)); err != nil {
			t.Fatalf("set Acct-Output-Gigawords: %v", err)
		}
	}
	if o.DelegatedIPv6 != "" {
		_, ipnet, err := net.ParseCIDR(o.DelegatedIPv6)
		if err != nil {
			t.Fatalf("parse Delegated-IPv6-Prefix: %v", err)
		}
		if err := rfc4818.DelegatedIPv6Prefix_Set(pkt, ipnet); err != nil {
			t.Fatalf("set Delegated-IPv6-Prefix: %v", err)
		}
	}
	if o.FramedIPv6 != "" {
		_, ipnet, err := net.ParseCIDR(o.FramedIPv6)
		if err != nil {
			t.Fatalf("parse Framed-IPv6-Prefix: %v", err)
		}
		if err := rfc3162.FramedIPv6Prefix_Set(pkt, ipnet); err != nil {
			t.Fatalf("set Framed-IPv6-Prefix: %v", err)
		}
	}
	if o.NASIP != "" {
		if err := rfc2865.NASIPAddress_Set(pkt, net.ParseIP(o.NASIP)); err != nil {
			t.Fatalf("set NAS-IP-Address: %v", err)
		}
	}
	if o.FramedIP != "" {
		if err := rfc2865.FramedIPAddress_Set(pkt, net.ParseIP(o.FramedIP)); err != nil {
			t.Fatalf("set Framed-IP-Address: %v", err)
		}
	}
	if o.Cause != 0 {
		if err := rfc2866.AcctTerminateCause_Set(pkt, o.Cause); err != nil {
			t.Fatalf("set Acct-Terminate-Cause: %v", err)
		}
	}
	if o.CallingStation != "" {
		if err := rfc2865.CallingStationID_SetString(pkt, o.CallingStation); err != nil {
			t.Fatalf("set Calling-Station-Id: %v", err)
		}
	}
	if o.DelaySeconds > 0 {
		if err := rfc2866.AcctDelayTime_Set(pkt, rfc2866.AcctDelayTime(o.DelaySeconds)); err != nil {
			t.Fatalf("set Acct-Delay-Time: %v", err)
		}
	}
	if o.SessionSeconds > 0 {
		if err := rfc2866.AcctSessionTime_Set(pkt, rfc2866.AcctSessionTime(o.SessionSeconds)); err != nil {
			t.Fatalf("set Acct-Session-Time: %v", err)
		}
	}

	return &radius.Request{
		Packet:     pkt,
		RemoteAddr: &net.UDPAddr{IP: net.IPv4(203, 0, 113, 7), Port: 41000},
	}
}

func acctCounterVec(t *testing.T, v *prometheus.CounterVec, labels ...string) float64 {
	t.Helper()
	c, err := v.GetMetricWithLabelValues(labels...)
	if err != nil {
		t.Fatalf("counter vec %v: %v", labels, err)
	}
	var m dto.Metric
	if err := c.Write(&m); err != nil {
		t.Fatalf("read counter: %v", err)
	}
	return m.GetCounter().GetValue()
}

func acctCounter(t *testing.T, c prometheus.Counter) float64 {
	t.Helper()
	var m dto.Metric
	if err := c.Write(&m); err != nil {
		t.Fatalf("read counter: %v", err)
	}
	return m.GetCounter().GetValue()
}

// ── The session lifecycle actually reaches storage ──────────────────────────

// TestFR_AAA_003_SessionLifecycleIsPersisted is the regression this whole file
// exists for. The daemon used to answer Accounting-Response and record nothing,
// so subscriber_session_history stayed empty and every feature reading it — FUP
// enforcement, CoA targeting, LEA lookups, portal usage — silently had no data.
func TestFR_AAA_003_SessionLifecycleIsPersisted(t *testing.T) {
	store := &acctRecorder{matched: true}
	d := acctDaemon(t, store)
	ctx := context.Background()

	d.handleAccounting(ctx, &acctWriter{}, acctRequest(t, acctOpts{
		SessionID: "sess-1", Username: "pppoe@isp",
		Status: rfc2866.AcctStatusType_Value_Start,
		NASIP:  "10.10.0.1", FramedIP: "100.64.0.5",
	}))
	d.handleAccounting(ctx, &acctWriter{}, acctRequest(t, acctOpts{
		SessionID: "sess-1", Username: "pppoe@isp",
		Status:      rfc2866.AcctStatusType_Value_InterimUpdate,
		InputOctets: 1_000_000, OutputOctets: 2_000_000,
	}))
	d.handleAccounting(ctx, &acctWriter{}, acctRequest(t, acctOpts{
		SessionID: "sess-1", Username: "pppoe@isp",
		Status:      rfc2866.AcctStatusType_Value_Stop,
		InputOctets: 5_000_000, OutputOctets: 6_000_000,
		Cause: rfc2866.AcctTerminateCause_Value_UserRequest,
	}))

	starts, updates, stops := store.snapshot()

	if len(starts) != 1 {
		t.Fatalf("Accounting-Start must open a session row, got %d calls", len(starts))
	}
	if starts[0].SubscriberID != 42 {
		t.Errorf("session must be attributed to the authenticated subscriber: want 42, got %d", starts[0].SubscriberID)
	}
	if starts[0].SessionID != "sess-1" {
		t.Errorf("session id: want sess-1, got %q", starts[0].SessionID)
	}
	// The NAS's own address, not the packet source: CoA has to be sent back to
	// the former, and behind NAT they differ.
	if starts[0].NASIP != "10.10.0.1" {
		t.Errorf("nas ip: want the NAS-IP-Address attribute 10.10.0.1, got %q", starts[0].NASIP)
	}
	if starts[0].AssignedIP != "100.64.0.5" {
		t.Errorf("assigned ip: want 100.64.0.5, got %q — LEA lookups resolve against this", starts[0].AssignedIP)
	}

	if len(updates) != 1 || updates[0].In != 1_000_000 || updates[0].Out != 2_000_000 {
		t.Errorf("interim update must carry both counters, got %+v", updates)
	}
	if len(stops) != 1 || stops[0].In != 5_000_000 || stops[0].Out != 6_000_000 {
		t.Errorf("stop must carry final counters, got %+v", stops)
	}
	if len(stops) == 1 && stops[0].Cause != "User-Request" {
		t.Errorf("terminate cause: want User-Request, got %q", stops[0].Cause)
	}
}

// TestFR_AAA_003_GigawordsAreCombined covers the counter wrap.
//
// Acct-Input-Octets is 32 bits and wraps every 4 GiB, with the wrap count in
// Acct-Input-Gigawords (RFC 2869 §5.1). Reading only the low word makes usage
// appear to reset every 4 GiB — which would disable FUP enforcement for exactly
// the heavy users it exists to catch, and in the direction that never throttles.
func TestFR_AAA_003_GigawordsAreCombined(t *testing.T) {
	store := &acctRecorder{matched: true}
	d := acctDaemon(t, store)

	// 3 gigawords + 1000 bytes ≈ 12 GiB.
	d.handleAccounting(context.Background(), &acctWriter{}, acctRequest(t, acctOpts{
		SessionID: "sess-big", Username: "pppoe@isp",
		Status:         rfc2866.AcctStatusType_Value_InterimUpdate,
		InputOctets:    1000,
		InputGigawords: 3,
		OutputOctets:   500,
		// 2^32 * 1 + 500
		OutputGigawords: 1,
	}))

	_, updates, _ := store.snapshot()
	if len(updates) != 1 {
		t.Fatalf("want 1 update, got %d", len(updates))
	}
	const wantIn = int64(3)<<32 | 1000
	const wantOut = int64(1)<<32 | 500
	if updates[0].In != wantIn {
		t.Errorf("input octets: want %d (3 gigawords + 1000), got %d — a 32-bit read would "+
			"report %d and hide 12 GiB of usage", wantIn, updates[0].In, 1000)
	}
	if updates[0].Out != wantOut {
		t.Errorf("output octets: want %d, got %d", wantOut, updates[0].Out)
	}
}

// TestFR_AAA_003_HotspotSessionIsAttributedViaMAC — a MAB session's User-Name
// is the MAC, so resolving it as a username would find nobody and the session
// would go unrecorded. That would leave hotspot usage invisible to FUP, which
// is the enforcement FR-HSP-003 promises.
func TestFR_AAA_003_HotspotSessionIsAttributedViaMAC(t *testing.T) {
	store := &acctRecorder{matched: true}
	d := acctDaemon(t, store)

	d.handleAccounting(context.Background(), &acctWriter{}, acctRequest(t, acctOpts{
		SessionID: "sess-hs", Username: "aa-bb-cc-dd-ee-ff", // NAS spelling
		Status: rfc2866.AcctStatusType_Value_Start,
		NASIP:  "10.10.0.2",
	}))

	starts, _, _ := store.snapshot()
	if len(starts) != 1 {
		t.Fatalf("a MAB session must be recorded, got %d starts", len(starts))
	}
	if starts[0].SubscriberID != 77 {
		t.Errorf("subscriber: want 77 (resolved through the hotspot MAC lookup), got %d", starts[0].SubscriberID)
	}
}

// The device behind each session is recorded (migration 077): the router's
// Calling-Station-Id for a PPPoE login, the authenticating MAC for MAB, and
// nothing when the NAS sent nothing MAC-shaped. Deactivating a hotspot
// device finds its session by this, and the connection limit tells a
// router redialling from a second connection by it.
func TestFR_HSP_002_EachSessionRecordsItsDevice(t *testing.T) {
	store := &acctRecorder{matched: true}
	d := acctDaemon(t, store)
	live := &acctLiveRecorder{}
	d.SetLiveSessionStore(live)
	ctx := context.Background()
	for _, o := range []acctOpts{
		{SessionID: "pppoe", Username: "pppoe@isp", CallingStation: "d4-ca-6d-01-02-03"},
		{SessionID: "phone", Username: "aa:bb:cc:dd:ee:ff", CallingStation: "AA:BB:CC:DD:EE:FF"},
		{SessionID: "phone-odd", Username: "AA-BB-CC-DD-EE-FF", CallingStation: "something-else"},
		{SessionID: "no-mac", Username: "pppoe@isp", CallingStation: "port 7 vlan 120"},
		{SessionID: "none", Username: "pppoe@isp"},
	} {
		o.Status = rfc2866.AcctStatusType_Value_Start
		d.handleAccounting(ctx, &acctWriter{}, acctRequest(t, o))
	}
	starts, _, _ := store.snapshot()
	want := map[string]struct {
		mac string
		mab bool
	}{
		"pppoe":     {"D4:CA:6D:01:02:03", false},
		"phone":     {"AA:BB:CC:DD:EE:FF", true},
		"phone-odd": {"AA:BB:CC:DD:EE:FF", true}, // the MAC that authenticated wins
		"no-mac":    {"", false},
		"none":      {"", false},
	}
	if len(starts) != len(want) {
		t.Fatalf("%d starts", len(starts))
	}
	for _, s := range starts {
		w := want[s.SessionID]
		if s.DeviceMAC != w.mac || s.MAB != w.mab {
			t.Errorf("%s recorded device %q mab=%v, want %q mab=%v", s.SessionID, s.DeviceMAC, s.MAB, w.mac, w.mab)
		}
	}
	// The live-session cache gets the same device: it is how a router's
	// redial replaces its own row there and nobody else's.
	puts := live.snapshot()
	if len(puts) != len(want) {
		t.Fatalf("%d live sessions written, want %d", len(puts), len(want))
	}
	for _, p := range puts {
		w := want[p.SessionID]
		if p.DeviceMAC != w.mac || p.MAB != w.mab {
			t.Errorf("%s cached device %q mab=%v, want %q mab=%v", p.SessionID, p.DeviceMAC, p.MAB, w.mac, w.mab)
		}
	}
}

// acctLiveRecorder records what the daemon writes to the live-session
// cache, and holds a row for each session Put, as the table does.
type acctLiveRecorder struct {
	mu      sync.Mutex
	puts    []LiveSession
	updates []acctOctetCall
	rows    map[string]bool
}

func liveKey(nas, sid string) string { return nas + "/" + sid }

func (l *acctLiveRecorder) Put(_ context.Context, s LiveSession) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.puts = append(l.puts, s)
	if l.rows == nil {
		l.rows = map[string]bool{}
	}
	l.rows[liveKey(s.NasIP, s.SessionID)] = true
	return nil
}

func (l *acctLiveRecorder) UpdateOctets(_ context.Context, ref SessionRef, in, out int64) (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.updates = append(l.updates, acctOctetCall{SessionID: ref.SessionID, In: in, Out: out})
	return l.rows[liveKey(ref.NASIP, ref.SessionID)], nil
}

func (l *acctLiveRecorder) DeleteBySessionID(context.Context, SessionRef) error { return nil }

func (l *acctLiveRecorder) snapshot() []LiveSession {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]LiveSession(nil), l.puts...)
}

func (l *acctLiveRecorder) updateCalls() []acctOctetCall {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]acctOctetCall(nil), l.updates...)
}

// An Interim-Update for a session history has open, and the live table has
// lost, puts its row back: nothing else would until the subscriber
// reconnected, and until then they read as offline everywhere. Dated from
// Acct-Session-Time, and carrying the update's own counters.
func TestFR_AAA_003_AnInterimUpdatePutsBackALostLiveSession(t *testing.T) {
	store := &acctRecorder{matched: true}
	d := acctDaemon(t, store)
	live := &acctLiveRecorder{}
	d.SetLiveSessionStore(live)
	ctx := context.Background()
	before := acctCounter(t, radiusLiveSessionsRestored)

	interim := acctOpts{SessionID: "lost", Username: "pppoe@isp", Status: rfc2866.AcctStatusType_Value_InterimUpdate,
		NASIP: "10.0.0.1", FramedIP: "100.64.0.9", CallingStation: "D4:CA:6D:01:02:03",
		InputOctets: 500, OutputOctets: 600, SessionSeconds: 7200}
	d.handleAccounting(ctx, &acctWriter{}, acctRequest(t, interim))

	puts := live.snapshot()
	if len(puts) != 1 {
		t.Fatalf("%d live rows put back, want 1", len(puts))
	}
	p := puts[0]
	if p.SubscriberID != 42 || p.SessionID != "lost" || p.NasIP != "10.0.0.1" ||
		p.AssignedIP != "100.64.0.9" || p.DeviceMAC != "D4:CA:6D:01:02:03" {
		t.Errorf("restored row %+v", p)
	}
	if age := time.Since(p.StartedAt); age < 2*time.Hour-time.Minute || age > 2*time.Hour+time.Minute {
		t.Errorf("restored row started %v ago, want the session's own two hours", age)
	}
	ups := live.updateCalls()
	if len(ups) != 2 || ups[1].In != 500 || ups[1].Out != 600 {
		t.Errorf("updates %+v; the restored row must carry the record's counters", ups)
	}
	if got := acctCounter(t, radiusLiveSessionsRestored); got != before+1 {
		t.Errorf("radius_live_sessions_restored_total +%v, want +1", got-before)
	}

	// The next update finds the row, and puts nothing back.
	interim.InputOctets, interim.OutputOctets = 700, 800
	d.handleAccounting(ctx, &acctWriter{}, acctRequest(t, interim))
	if n := len(live.snapshot()); n != 1 {
		t.Errorf("%d rows put back after the row existed again, want still 1", n)
	}

	// A session history does not have open is not put back: it may be one
	// this system never authorised.
	other := acctDaemon(t, &acctRecorder{matched: false})
	otherLive := &acctLiveRecorder{}
	other.SetLiveSessionStore(otherLive)
	interim.SessionID = "unknown"
	other.handleAccounting(ctx, &acctWriter{}, acctRequest(t, interim))
	if n := len(otherLive.snapshot()); n != 0 {
		t.Errorf("a session with no open history row was given a live row")
	}
}

// acctGrantMeter records voucher-session metering.
type acctGrantMeter struct {
	mu      sync.Mutex
	calls   []acctGrantCall
	matched bool
	err     error
}

type acctGrantCall struct {
	MAC       string
	SessionID string
	NASIP     string
	Bytes     int64
}

func (m *acctGrantMeter) RecordGrantUsage(_ context.Context, mac, sessionID, nasIP string, bytesUsed int64) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return false, m.err
	}
	m.calls = append(m.calls, acctGrantCall{mac, sessionID, nasIP, bytesUsed})
	return m.matched, nil
}

func (m *acctGrantMeter) snapshot() []acctGrantCall {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]acctGrantCall(nil), m.calls...)
}

// TestFR_HSP_001_VoucherSessionIsMeteredOnItsGrant — a voucher grant has no
// subscriber row, so session history cannot hold it (its subscriber_id is NOT
// NULL with a foreign key). Before migration 035 the usage was simply
// discarded, which is why a voucher's data cap went unenforced.
func TestFR_HSP_001_VoucherSessionIsMeteredOnItsGrant(t *testing.T) {
	store := &acctRecorder{matched: true}
	meter := &acctGrantMeter{matched: true}
	d := acctDaemon(t, store)
	d.SetGrantUsageDB(meter)
	w := &acctWriter{}

	d.handleAccounting(context.Background(), w, acctRequest(t, acctOpts{
		SessionID: "sess-voucher", Username: "11:22:33:44:55:66",
		Status:      rfc2866.AcctStatusType_Value_InterimUpdate,
		InputOctets: 700_000_000, OutputOctets: 300_000_000,
		NASIP: "10.10.0.4",
	}))

	calls := meter.snapshot()
	if len(calls) != 1 {
		t.Fatalf("a voucher session must be metered on its grant, got %d calls", len(calls))
	}
	if calls[0].MAC != "11:22:33:44:55:66" {
		t.Errorf("mac: got %q", calls[0].MAC)
	}
	// Total, not per-direction: a voucher's cap is a single volume.
	if calls[0].Bytes != 1_000_000_000 {
		t.Errorf("want the combined total 1000000000, got %d", calls[0].Bytes)
	}
	// The session and NAS are captured so an exhausted voucher has something to
	// disconnect — a Disconnect-Request is addressed by Acct-Session-Id.
	if calls[0].SessionID != "sess-voucher" || calls[0].NASIP != "10.10.0.4" {
		t.Errorf("the grant must capture where to send a disconnect, got %+v", calls[0])
	}

	// It must not also be written to session history, which would violate the
	// foreign key.
	starts, updates, _ := store.snapshot()
	if len(starts) != 0 || len(updates) != 0 {
		t.Errorf("a voucher session must not reach subscriber session history: %+v %+v", starts, updates)
	}
	if w.count() != 1 {
		t.Error("the NAS must still be acknowledged")
	}
}

// TestFR_HSP_001_SubscriberMABSessionIsNotMeteredAsAVoucher — a registered
// device belongs to a subscriber and is metered the ordinary way, so that FUP
// throttles it rather than the quota scanner disconnecting it.
func TestFR_HSP_001_SubscriberMABSessionIsNotMeteredAsAVoucher(t *testing.T) {
	store := &acctRecorder{matched: true}
	meter := &acctGrantMeter{matched: true}
	d := acctDaemon(t, store)
	d.SetGrantUsageDB(meter)

	// AA:BB:CC:DD:EE:FF resolves to subscriber 77 in the harness.
	d.handleAccounting(context.Background(), &acctWriter{}, acctRequest(t, acctOpts{
		SessionID: "sess-mab", Username: "AA:BB:CC:DD:EE:FF",
		Status: rfc2866.AcctStatusType_Value_Start, NASIP: "10.10.0.2",
	}))

	if got := meter.snapshot(); len(got) != 0 {
		t.Errorf("a subscriber's MAB session must not be metered as a voucher, got %+v — it "+
			"would be disconnected on cap instead of throttled by FUP", got)
	}
	starts, _, _ := store.snapshot()
	if len(starts) != 1 || starts[0].SubscriberID != 77 {
		t.Errorf("it must go to session history against its subscriber, got %+v", starts)
	}
}

// TestFR_HSP_001_VoucherSessionWithNoLiveGrantIsCounted — the voucher expired
// or was revoked mid-session. Counted rather than dropped, since a rising
// number means sessions are outliving their authorisation.
func TestFR_HSP_001_VoucherSessionWithNoLiveGrantIsCounted(t *testing.T) {
	meter := &acctGrantMeter{matched: false}
	// matched: false because a voucher session has no session-history row:
	// once its grant has gone, nothing anywhere matches the record, and the
	// session-id path is what counts it.
	d := acctDaemon(t, &acctRecorder{matched: false})
	d.SetGrantUsageDB(meter)

	before := acctCounter(t, radiusAcctUnmatched)
	d.handleAccounting(context.Background(), &acctWriter{}, acctRequest(t, acctOpts{
		SessionID: "sess-gone", Username: "11:22:33:44:55:66",
		Status: rfc2866.AcctStatusType_Value_InterimUpdate, InputOctets: 10,
	}))

	if got := acctCounter(t, radiusAcctUnmatched); got != before+1 {
		t.Errorf("radius_acct_unmatched_total: want +1, got %v", got-before)
	}
}

// A subscriber's registered device deactivated mid-session (or their
// captive-portal grant expired): nothing authorises the MAC any more, but the
// session it started is in session history under the subscriber. Its updates
// and Stop must still land there. They used to be claimed by the voucher
// path and dropped, so the row stayed open for good, the subscriber showed as
// online forever, and the device's usage stopped counting towards FUP.
func TestFR_HSP_002_ASessionOutlivingItsDeviceIsStillAccounted(t *testing.T) {
	store := &acctRecorder{matched: true} // the row the Start opened
	meter := &acctGrantMeter{matched: false}
	d := acctDaemon(t, store)
	d.SetGrantUsageDB(meter)
	ctx := context.Background()
	const lapsed = "AA:BB:CC:00:00:01" // in no device or grant the harness knows

	before := acctCounter(t, radiusAcctUnmatched)
	d.handleAccounting(ctx, &acctWriter{}, acctRequest(t, acctOpts{
		SessionID: "sess-phone", Username: lapsed,
		Status:      rfc2866.AcctStatusType_Value_InterimUpdate,
		InputOctets: 4_000_000, OutputOctets: 1_000_000,
	}))
	d.handleAccounting(ctx, &acctWriter{}, acctRequest(t, acctOpts{
		SessionID: "sess-phone", Username: lapsed,
		Status:      rfc2866.AcctStatusType_Value_Stop,
		InputOctets: 9_000_000, OutputOctets: 2_000_000,
		Cause: rfc2866.AcctTerminateCause_Value_AdminReset,
	}))

	_, updates, stops := store.snapshot()
	if len(updates) != 1 || updates[0].SessionID != "sess-phone" || updates[0].In != 4_000_000 {
		t.Errorf("interim updates %+v; the device's usage must keep counting", updates)
	}
	if len(stops) != 1 || stops[0].SessionID != "sess-phone" {
		t.Errorf("stops %+v; without the Stop the row stays open and the subscriber looks online for good", stops)
	}
	if got := acctCounter(t, radiusAcctUnmatched); got != before {
		t.Errorf("radius_acct_unmatched_total rose by %v for records that matched a session", got-before)
	}

	// A Start for such a MAC is still the voucher path's to count.
	d.handleAccounting(ctx, &acctWriter{}, acctRequest(t, acctOpts{
		SessionID: "sess-new", Username: lapsed, Status: rfc2866.AcctStatusType_Value_Start,
	}))
	if starts, _, _ := store.snapshot(); len(starts) != 0 {
		t.Errorf("a Start for a MAC nothing authorises opened a row: %+v", starts)
	}
	if got := acctCounter(t, radiusAcctUnmatched); got != before+1 {
		t.Errorf("an unauthorised Start was not counted unmatched")
	}
}

// TestFR_HSP_001_NoGrantMeterFallsBackToTheOldBehaviour — without the meter
// wired, a voucher session is simply unrecorded, as before migration 035.
func TestFR_HSP_001_NoGrantMeterFallsBackToTheOldBehaviour(t *testing.T) {
	store := &acctRecorder{matched: true}
	d := acctDaemon(t, store)
	w := &acctWriter{}

	d.handleAccounting(context.Background(), w, acctRequest(t, acctOpts{
		SessionID: "sess-voucher", Username: "11:22:33:44:55:66",
		Status: rfc2866.AcctStatusType_Value_Start,
	}))

	starts, _, _ := store.snapshot()
	if len(starts) != 0 {
		t.Errorf("a voucher session has no subscriber to attribute to, got %+v", starts)
	}
	if w.count() != 1 {
		t.Error("the NAS must be acknowledged even when the record cannot be attributed")
	}
}

// ── The NAS is always answered ──────────────────────────────────────────────

// TestFR_AAA_003_NASIsAlwaysAcknowledged — RADIUS accounting has no "try later"
// reply. A NAS that gets no response retransmits, and on repeated failure many
// implementations discard the record or drop the session, so withholding the
// ACK turns a database blip into lost usage and disconnected customers.
func TestFR_AAA_003_NASIsAlwaysAcknowledged(t *testing.T) {
	tests := []struct {
		name  string
		store *acctRecorder
		opts  acctOpts
	}{
		{"store failure", &acctRecorder{err: errAcctBoom}, acctOpts{
			SessionID: "s", Username: "pppoe@isp", Status: rfc2866.AcctStatusType_Value_Start}},
		{"no session id", &acctRecorder{matched: true}, acctOpts{
			Username: "pppoe@isp", Status: rfc2866.AcctStatusType_Value_Start, OmitSessionID: true}},
		{"unknown user", &acctRecorder{matched: true}, acctOpts{
			SessionID: "s", Username: "ghost@isp", Status: rfc2866.AcctStatusType_Value_Start}},
		{"unmatched stop", &acctRecorder{matched: false}, acctOpts{
			SessionID: "s", Username: "pppoe@isp", Status: rfc2866.AcctStatusType_Value_Stop}},
		{"accounting-on", &acctRecorder{matched: true}, acctOpts{
			SessionID: "s", Status: rfc2866.AcctStatusType_Value_AccountingOn}},
		{"accounting-on, store failure", &acctRecorder{err: errAcctBoom}, acctOpts{
			Status: rfc2866.AcctStatusType_Value_AccountingOn, OmitSessionID: true}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d := acctDaemon(t, tc.store)
			w := &acctWriter{}
			d.handleAccounting(context.Background(), w, acctRequest(t, tc.opts))

			if w.count() != 1 {
				t.Fatalf("want exactly 1 response, got %d", w.count())
			}
			if got := w.last(); got == nil || got.Code != radius.CodeAccountingResponse {
				t.Errorf("want Accounting-Response, got %v", got)
			}
		})
	}
}

var errAcctBoom = &acctError{"database is down"}

type acctError struct{ msg string }

func (e *acctError) Error() string { return e.msg }

// TestFR_AAA_003_UnmatchedRecordsAreCounted — a Stop for a session that was
// never opened means usage is being lost, which must be visible rather than a
// silent no-op. This is the shape of a daemon restart mid-session.
func TestFR_AAA_003_UnmatchedRecordsAreCounted(t *testing.T) {
	store := &acctRecorder{matched: false}
	d := acctDaemon(t, store)

	before := acctCounter(t, radiusAcctUnmatched)
	d.handleAccounting(context.Background(), &acctWriter{}, acctRequest(t, acctOpts{
		SessionID: "sess-orphan", Username: "pppoe@isp",
		Status: rfc2866.AcctStatusType_Value_Stop, InputOctets: 10,
	}))

	if got := acctCounter(t, radiusAcctUnmatched); got != before+1 {
		t.Errorf("radius_acct_unmatched_total: want +1, got %v — a Stop with no open session "+
			"loses that session's usage and must not pass silently", got-before)
	}
}

// ── A NAS restarting ────────────────────────────────────────────────────────

// TestFR_AAA_003_ANASRestartClosesItsSessions — Accounting-On says the NAS
// has booted and Accounting-Off that it is going down; either way the
// sessions it had are over and their Stops are never coming. They used to be
// acknowledged and left open for good.
func TestFR_AAA_003_ANASRestartClosesItsSessions(t *testing.T) {
	for name, tc := range map[string]struct {
		opts    acctOpts
		nas     string
		cause   string
		delay   time.Duration
		outcome string
	}{
		"accounting-on": {
			opts: acctOpts{Status: rfc2866.AcctStatusType_Value_AccountingOn, NASIP: "10.10.0.1"},
			nas:  "10.10.0.1", cause: "NAS-Reboot",
		},
		// Sent at boot and retried while the server was unreachable: the
		// sessions it closes are those from before it was first sent.
		"accounting-on, delivered late": {
			opts: acctOpts{Status: rfc2866.AcctStatusType_Value_AccountingOn, NASIP: "10.10.0.1", DelaySeconds: 90},
			nas:  "10.10.0.1", cause: "NAS-Reboot", delay: 90 * time.Second,
		},
		"accounting-off": {
			opts: acctOpts{Status: rfc2866.AcctStatusType_Value_AccountingOff, NASIP: "10.10.0.1"},
			nas:  "10.10.0.1", cause: "Admin-Reboot",
		},
		"accounting-off saying why": {
			opts: acctOpts{Status: rfc2866.AcctStatusType_Value_AccountingOff, NASIP: "10.10.0.1",
				Cause: rfc2866.AcctTerminateCause_Value_AdminReset},
			nas: "10.10.0.1", cause: "Admin-Reset",
		},
		// Named the way its sessions were recorded, so the same ones match.
		"no NAS-IP-Address": {
			opts: acctOpts{Status: rfc2866.AcctStatusType_Value_AccountingOn},
			nas:  "203.0.113.7", cause: "NAS-Reboot",
		},
	} {
		t.Run(name, func(t *testing.T) {
			store := &acctRecorder{matched: true}
			d := acctDaemon(t, store)
			w := &acctWriter{}
			before := acctCounter(t, radiusAcctRestartClosed)
			tc.opts.OmitSessionID = true
			d.handleAccounting(context.Background(), w, acctRequest(t, tc.opts))
			sent := time.Now().Add(-tc.delay)

			if got := w.last(); got == nil || got.Code != radius.CodeAccountingResponse {
				t.Fatalf("want Accounting-Response, got %v", got)
			}
			calls := store.restartCalls()
			if len(calls) != 1 {
				t.Fatalf("want one close of the NAS's sessions, got %+v", calls)
			}
			c := calls[0]
			if c.NASIP != tc.nas || c.Cause != tc.cause {
				t.Errorf("closed %s with cause %q; want %s, %q", c.NASIP, c.Cause, tc.nas, tc.cause)
			}
			if off := sent.Sub(c.By); off < -2*time.Second || off > 2*time.Second {
				t.Errorf("closed sessions started up to %v; want about %v", c.By, sent)
			}
			if got := acctCounter(t, radiusAcctRestartClosed); got != before+3 {
				t.Errorf("radius_acct_nas_restart_sessions_closed_total: +%v, want +3", got-before)
			}
		})
	}
}

// TestFR_AAA_003_AStopThatGivesNoCauseRecordsNone — the attribute's String
// for a missing cause is "AcctTerminateCause(0)", which was being stored
// and shown under "Ended because".
func TestFR_AAA_003_AStopThatGivesNoCauseRecordsNone(t *testing.T) {
	store := &acctRecorder{matched: true}
	d := acctDaemon(t, store)
	d.handleAccounting(context.Background(), &acctWriter{}, acctRequest(t, acctOpts{
		SessionID: "no-cause", Username: "pppoe@isp", Status: rfc2866.AcctStatusType_Value_Stop,
	}))
	_, _, stops := store.snapshot()
	if len(stops) != 1 || stops[0].Cause != "" {
		t.Errorf("stops %+v; want one with no cause", stops)
	}
}

// ── Deduplication ───────────────────────────────────────────────────────────

// TestFR_AAA_003_RetransmitIsDedupedPerSession covers the retransmit a NAS
// sends when it sees no Accounting-Response.
//
// The key is per session, per record type, per counter value. The earlier
// implementation keyed on NAS-Identifier, which is per *device*: two
// subscribers on one NAS with equal octet counts would suppress each other's
// records.
func TestFR_AAA_003_RetransmitIsDedupedPerSession(t *testing.T) {
	store := &acctRecorder{matched: true}
	d := acctDaemon(t, store)
	ctx := context.Background()

	rec := func() *radius.Request {
		return acctRequest(t, acctOpts{
			SessionID: "sess-dup", Username: "pppoe@isp",
			Status: rfc2866.AcctStatusType_Value_InterimUpdate, InputOctets: 4242,
		})
	}

	before := acctCounter(t, radiusDedupSkipped)
	d.handleAccounting(ctx, &acctWriter{}, rec())
	d.handleAccounting(ctx, &acctWriter{}, rec())

	_, updates, _ := store.snapshot()
	if len(updates) != 1 {
		t.Errorf("an exact retransmit must reach the store once, got %d", len(updates))
	}
	if got := acctCounter(t, radiusDedupSkipped); got != before+1 {
		t.Errorf("radius_acct_dedup_skipped_total: want +1, got %v", got-before)
	}

	// A different session with identical counters is a different record, not a
	// duplicate — this is what the NAS-Identifier key got wrong.
	d.handleAccounting(ctx, &acctWriter{}, acctRequest(t, acctOpts{
		SessionID: "sess-other", Username: "pppoe@isp",
		Status: rfc2866.AcctStatusType_Value_InterimUpdate, InputOctets: 4242,
	}))
	_, updates, _ = store.snapshot()
	if len(updates) != 2 {
		t.Errorf("a second session with identical counters must not be deduped away, got %d updates", len(updates))
	}

	// And a counter advance on the same session is a new record.
	d.handleAccounting(ctx, &acctWriter{}, acctRequest(t, acctOpts{
		SessionID: "sess-dup", Username: "pppoe@isp",
		Status: rfc2866.AcctStatusType_Value_InterimUpdate, InputOctets: 9999,
	}))
	_, updates, _ = store.snapshot()
	if len(updates) != 3 {
		t.Errorf("an advanced counter must not be deduped, got %d updates", len(updates))
	}

	if got := d.acctDedupSize(); got != 3 {
		t.Errorf("want one dedup key per distinct record, got %d", got)
	}
}

// TestFR_AAA_003_ASessionIsItsNASAndItsID — two NASes can issue one
// Acct-Session-Id. Every record goes to the store with the NAS it came
// from, and the second NAS's Start, which carries the same zero counters as
// the first's, is not taken for a retransmit of it.
func TestFR_AAA_003_ASessionIsItsNASAndItsID(t *testing.T) {
	store := &acctRecorder{matched: true}
	d := acctDaemon(t, store)
	ctx := context.Background()
	for _, nas := range []string{"10.10.0.1", "10.10.0.2"} {
		for _, st := range []rfc2866.AcctStatusType{
			rfc2866.AcctStatusType_Value_Start,
			rfc2866.AcctStatusType_Value_InterimUpdate,
			rfc2866.AcctStatusType_Value_Stop,
		} {
			d.handleAccounting(ctx, &acctWriter{}, acctRequest(t, acctOpts{
				SessionID: "81200075", Username: "pppoe@isp", Status: st, NASIP: nas, InputOctets: 64,
			}))
		}
	}
	starts, updates, stops := store.snapshot()
	if len(starts) != 2 || starts[0].NASIP != "10.10.0.1" || starts[1].NASIP != "10.10.0.2" {
		t.Errorf("starts %+v; want one per NAS", starts)
	}
	if len(updates) != 2 || updates[0].NASIP != "10.10.0.1" || updates[1].NASIP != "10.10.0.2" {
		t.Errorf("updates %+v; each must name its NAS", updates)
	}
	if len(stops) != 2 || stops[0].NASIP != "10.10.0.1" || stops[1].NASIP != "10.10.0.2" {
		t.Errorf("stops %+v; each must name its NAS", stops)
	}
	// And the User-Name, the fallback for a NAS that names itself
	// differently from one record to the next.
	if len(updates) == 2 && len(stops) == 2 && (updates[1].Username != "pppoe@isp" || stops[1].Username != "pppoe@isp") {
		t.Errorf("update %+v / stop %+v do not carry the User-Name", updates[1], stops[1])
	}
}

// TestFR_AAA_003_StartAndStopAreDistinctRecords — a Start and a Stop for one
// session can carry identical counters (a session that moved no traffic).
// Without the record type in the key, the Stop would be swallowed as a
// duplicate of the Start and the session would never close.
func TestFR_AAA_003_StartAndStopAreDistinctRecords(t *testing.T) {
	store := &acctRecorder{matched: true}
	d := acctDaemon(t, store)
	ctx := context.Background()

	d.handleAccounting(ctx, &acctWriter{}, acctRequest(t, acctOpts{
		SessionID: "sess-idle", Username: "pppoe@isp",
		Status: rfc2866.AcctStatusType_Value_Start,
	}))
	d.handleAccounting(ctx, &acctWriter{}, acctRequest(t, acctOpts{
		SessionID: "sess-idle", Username: "pppoe@isp",
		Status: rfc2866.AcctStatusType_Value_Stop,
	}))

	starts, _, stops := store.snapshot()
	if len(starts) != 1 {
		t.Errorf("want 1 start, got %d", len(starts))
	}
	if len(stops) != 1 {
		t.Error("a Stop carrying the same counters as its Start must not be deduped away — " +
			"the session would stay open forever and keep counting toward FUP")
	}
}

// TestFR_AAA_003_NoStoreStillAcknowledges — a deployment that has not wired a
// store must not leave its NAS retransmitting forever.
func TestFR_AAA_003_NoStoreStillAcknowledges(t *testing.T) {
	d := acctDaemon(t, nil)
	d.SetAccountingStore(nil)

	w := &acctWriter{}
	d.handleAccounting(context.Background(), w, acctRequest(t, acctOpts{
		SessionID: "s", Username: "pppoe@isp", Status: rfc2866.AcctStatusType_Value_Start,
	}))

	if got := w.last(); got == nil || got.Code != radius.CodeAccountingResponse {
		t.Errorf("want Accounting-Response even with no store, got %v", got)
	}
}

// TestFR_AAA_003_StatusLabelsAreBounded keeps an exotic NAS from creating a new
// Prometheus time series per status value it invents.
func TestFR_AAA_003_StatusLabelsAreBounded(t *testing.T) {
	seen := map[string]bool{}
	for v := 0; v < 300; v++ {
		seen[acctStatusLabel(rfc2866.AcctStatusType(v))] = true //nolint:gosec // bounded loop
	}
	if len(seen) > 6 {
		t.Errorf("status labels must stay a bounded set, got %d distinct: %v", len(seen), seen)
	}
}

// TestFR_AAA_003_NASAddressFallsBackToPacketSource — some NAS firmware omits
// NAS-IP-Address. Falling back to the source address keeps the session
// attributable to a device rather than storing an empty string the CoA sender
// cannot dial.
func TestFR_AAA_003_NASAddressFallsBackToPacketSource(t *testing.T) {
	store := &acctRecorder{matched: true}
	d := acctDaemon(t, store)

	d.handleAccounting(context.Background(), &acctWriter{}, acctRequest(t, acctOpts{
		SessionID: "sess-nonas", Username: "pppoe@isp",
		Status: rfc2866.AcctStatusType_Value_Start, // no NASIP set
	}))

	starts, _, _ := store.snapshot()
	if len(starts) != 1 {
		t.Fatalf("want 1 start, got %d", len(starts))
	}
	if starts[0].NASIP != "203.0.113.7" {
		t.Errorf("nas ip must fall back to the packet source, want 203.0.113.7, got %q", starts[0].NASIP)
	}
	// Counters exist to make the metric name real, not just the behaviour.
	if acctCounterVec(t, radiusAcctProcessed, "start", "persisted") == 0 {
		t.Error("a persisted start must be counted")
	}
}

// ── FR-NET-003: IPv6 prefix delegation is recorded ──────────────────────────
//
// subscriber_session_history has carried assigned_ipv6_prefix since
// migration 010 and nothing ever wrote it. On an IPv6 subscriber that left
// the session row with no address at all: assigned_ipv4 is null for them,
// so a law-enforcement request naming an IPv6 address had nothing to match
// against (FR-OBS-003 reads this same table).

func TestFR_NET_003_AccountingStartRecordsDelegatedIPv6Prefix(t *testing.T) {
	store := &acctRecorder{matched: true}
	d := acctDaemon(t, store)

	d.handleAccounting(context.Background(), &acctWriter{}, acctRequest(t, acctOpts{
		SessionID: "sess-v6", Username: "pppoe@isp",
		Status: rfc2866.AcctStatusType_Value_Start,
		NASIP:  "10.10.0.1", DelegatedIPv6: "2001:db8:abcd::/56",
	}))

	starts, _, _ := store.snapshot()
	if len(starts) != 1 {
		t.Fatalf("want 1 start call, got %d", len(starts))
	}
	if starts[0].IPv6Prefix != "2001:db8:abcd::/56" {
		t.Errorf("assigned_ipv6_prefix: want 2001:db8:abcd::/56, got %q", starts[0].IPv6Prefix)
	}
}

// Where a NAS sends only the access-link prefix, that is still better than
// recording nothing.
func TestFR_NET_003_FallsBackToFramedIPv6Prefix(t *testing.T) {
	store := &acctRecorder{matched: true}
	d := acctDaemon(t, store)

	d.handleAccounting(context.Background(), &acctWriter{}, acctRequest(t, acctOpts{
		SessionID: "sess-v6b", Username: "pppoe@isp",
		Status: rfc2866.AcctStatusType_Value_Start,
		NASIP:  "10.10.0.1", FramedIPv6: "2001:db8:1234::/64",
	}))

	starts, _, _ := store.snapshot()
	if len(starts) != 1 {
		t.Fatalf("want 1 start call, got %d", len(starts))
	}
	if starts[0].IPv6Prefix != "2001:db8:1234::/64" {
		t.Errorf("assigned_ipv6_prefix: want the Framed-IPv6-Prefix, got %q", starts[0].IPv6Prefix)
	}
}

// Delegated wins when a NAS sends both: it is the range the subscriber's
// own devices appear from, so it is the one an address in a
// law-enforcement request would fall inside.
func TestFR_NET_003_DelegatedPrefixWinsOverFramed(t *testing.T) {
	store := &acctRecorder{matched: true}
	d := acctDaemon(t, store)

	d.handleAccounting(context.Background(), &acctWriter{}, acctRequest(t, acctOpts{
		SessionID: "sess-v6c", Username: "pppoe@isp",
		Status: rfc2866.AcctStatusType_Value_Start, NASIP: "10.10.0.1",
		DelegatedIPv6: "2001:db8:abcd::/56",
		FramedIPv6:    "2001:db8:1234::/64",
	}))

	starts, _, _ := store.snapshot()
	if len(starts) != 1 {
		t.Fatalf("want 1 start call, got %d", len(starts))
	}
	if starts[0].IPv6Prefix != "2001:db8:abcd::/56" {
		t.Errorf("want the delegated prefix to win, got %q", starts[0].IPv6Prefix)
	}
}

// An IPv4-only session must record an empty prefix, which the store writes
// as NULL rather than failing the insert on an invalid CIDR.
func TestFR_NET_003_IPv4OnlySessionRecordsNoPrefix(t *testing.T) {
	store := &acctRecorder{matched: true}
	d := acctDaemon(t, store)

	d.handleAccounting(context.Background(), &acctWriter{}, acctRequest(t, acctOpts{
		SessionID: "sess-v4", Username: "pppoe@isp",
		Status: rfc2866.AcctStatusType_Value_Start,
		NASIP:  "10.10.0.1", FramedIP: "100.64.0.5",
	}))

	starts, _, _ := store.snapshot()
	if len(starts) != 1 {
		t.Fatalf("want 1 start call, got %d", len(starts))
	}
	if starts[0].IPv6Prefix != "" {
		t.Errorf("an IPv4-only session must carry no prefix, got %q", starts[0].IPv6Prefix)
	}
}
