package radius

import (
	"testing"

	"github.com/maaransoft/isp-bss-oss/internal/nas"
	"layeh.com/radius"
	"layeh.com/radius/rfc2869"
)

// Every Access-Accept asks the NAS for interim accounting updates — FR-AAA-003.
//
// Without an interval in the Accept, a MikroTik configured as the
// integration guide says sends none: /ppp aaa interim-update defaults to 0s,
// and a hotspot profile's radius-interim-update defaults to "received",
// using only what RADIUS sends. Its sessions then report usage only when
// they end, so fair use never sees an always-on line's traffic, and every
// live session reads as offline 30 minutes in (cache.SessionTTL), which is
// also when a suspension stops sending the disconnect.

func interimOf(t *testing.T, resp *radius.Packet) (rfc2869.AcctInterimInterval, bool) {
	t.Helper()
	all, err := rfc2869.AcctInterimInterval_Gets(resp)
	if err != nil {
		t.Fatalf("read Acct-Interim-Interval: %v", err)
	}
	if len(all) > 1 {
		t.Fatalf("the Accept carries %d Acct-Interim-Interval attributes; a NAS may honour either", len(all))
	}
	if len(all) == 0 {
		return 0, false
	}
	return all[0], true
}

func TestFR_AAA_003_EveryAcceptAsksForInterimUpdates(t *testing.T) {
	for name, d := range map[string]*RadiusDaemon{
		"no resolver":   {},
		"with resolver": func() *RadiusDaemon { d := &RadiusDaemon{}; d.SetNASResolver(resolverWith(t)); return d }(),
	} {
		t.Run(name, func(t *testing.T) {
			for _, status := range []string{"active", "grace_period"} {
				resp := radius.New(radius.CodeAccessAccept, []byte("secret"))
				if err := d.applyRateLimit(resp, &Subscriber{
					Username: "line@isp", RateLimitStr: "50M/50M", PlanID: 7, Status: status,
				}, &radius.Request{}); err != nil {
					t.Fatalf("%s: applyRateLimit: %v", status, err)
				}
				got, ok := interimOf(t, resp)
				if !ok {
					t.Fatalf("%s: the Accept asks for no interim updates", status)
				}
				if want := rfc2869.AcctInterimInterval(AcctInterimInterval.Seconds()); got != want {
					t.Errorf("%s: Acct-Interim-Interval %d, want %d", status, got, want)
				}
			}
		})
	}
}

// The packets a NAS actually gets, from a password login and a hotspot MAC
// login, end to end through their handlers.
func TestFR_AAA_003_PAPAndMABAcceptsAskForInterimUpdates(t *testing.T) {
	d := wgDaemon(t, wgSubscriber(t, "active"))
	for name, resp := range map[string]*radius.Packet{
		"PAP": wgPAP(t, d, wgMikrotikIP),
		"MAB": wgMABLogin(t, d, wgMikrotikIP),
	} {
		if resp.Code != radius.CodeAccessAccept {
			t.Fatalf("%s: %v", name, resp.Code)
		}
		if got, ok := interimOf(t, resp); !ok || got != rfc2869.AcctInterimInterval(AcctInterimInterval.Seconds()) {
			t.Errorf("%s: Acct-Interim-Interval %d (present=%v), want %v", name, got, ok, AcctInterimInterval)
		}
	}
}

// A soft-suspended subscriber's session is walled in, not ended, and is
// still accounted: it needs its updates as much as any other.
func TestFR_AAA_003_AWalledInSessionIsStillAskedForInterimUpdates(t *testing.T) {
	d := &RadiusDaemon{}
	d.SetNASResolver(resolverWith(t))
	resp := radius.New(radius.CodeAccessAccept, []byte("secret"))
	if err := d.applyRateLimit(resp, &Subscriber{
		Username: "walled@isp", RateLimitStr: "50M/50M", PlanID: 7, Status: "soft_suspended",
	}, &radius.Request{}); err != nil {
		t.Fatalf("applyRateLimit: %v", err)
	}
	if _, ok := interimOf(t, resp); !ok {
		t.Error("a walled-in session's Accept asks for no interim updates")
	}
}

// An interval the operator set on the plan (FR-CAT-004) is the one sent,
// once: two in one packet leave the NAS to pick.
func TestFR_AAA_003_APlansOwnInterimIntervalWins(t *testing.T) {
	d := &RadiusDaemon{}
	d.SetNASResolver(resolverWith(t,
		nas.ReplyAttribute{PlanID: 7, Vendor: nas.VendorMikrotik,
			Name: "Acct-Interim-Interval", Value: "600", Enabled: true},
	))
	resp := radius.New(radius.CodeAccessAccept, []byte("secret"))
	if err := d.applyRateLimit(resp, &Subscriber{
		Username: "slow@isp", RateLimitStr: "50M/50M", PlanID: 7, Status: "active",
	}, &radius.Request{}); err != nil {
		t.Fatalf("applyRateLimit: %v", err)
	}
	if got, ok := interimOf(t, resp); !ok || got != 600 {
		t.Errorf("the plan's own interval: got %d (present=%v), want 600", got, ok)
	}

	// Another plan keeps the default.
	other := radius.New(radius.CodeAccessAccept, []byte("secret"))
	if err := d.applyRateLimit(other, &Subscriber{
		Username: "plain@isp", RateLimitStr: "50M/50M", PlanID: 8, Status: "active",
	}, &radius.Request{}); err != nil {
		t.Fatalf("applyRateLimit: %v", err)
	}
	if got, ok := interimOf(t, other); !ok || got != rfc2869.AcctInterimInterval(AcctInterimInterval.Seconds()) {
		t.Errorf("another plan: got %d (present=%v), want the default", got, ok)
	}
}

// The default must leave room for missed updates inside the window after
// which a live session reads as offline, or a single lost datagram puts an
// online subscriber offline. internal/cache asserts the same against
// cache.SessionTTL; this pins the floor RFC 2869 §5.16 sets.
func TestFR_AAA_003_TheInterimIntervalIsOneANASWillAccept(t *testing.T) {
	if AcctInterimInterval.Seconds() < 60 {
		t.Errorf("RFC 2869 §5.16: the interval MUST NOT be smaller than 60 seconds, got %v", AcctInterimInterval)
	}
}
