package billing_test

import (
	"context"
	"errors"
	"testing"

	"github.com/maaransoft/isp-bss-oss/internal/billing"
	"github.com/maaransoft/isp-bss-oss/internal/fup"
	"github.com/maaransoft/isp-bss-oss/internal/health"
)

// A renewal that applies a scheduled plan change re-rates the session the
// subscriber holds — FR-BIL-023.
//
// It asked only the live-session cache whether there was a session. That
// row ages out 30 minutes after the last accounting update, which a NAS
// sending no interim updates or a backhaul outage produces while the
// session is up, and the subscriber then kept the old plan's speed until
// they reconnected. Session history, which the CoA task works from, decides
// when the cache says offline.

type fakeSessionLookup struct{ online bool }

func (f fakeSessionLookup) GetActiveSession(context.Context, int) (*health.SessionSummary, error) {
	if !f.online {
		return nil, nil
	}
	return &health.SessionSummary{NasIP: "10.0.0.5"}, nil
}

type fakeOpenSessions struct {
	open bool
	err  error
}

func (f fakeOpenSessions) HasOpenSession(context.Context, int) (bool, error) { return f.open, f.err }

func TestFR_BIL_023_APlanChangeReRatesTheSessionHistoryKnows(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cache   bool
		history *fakeOpenSessions
		want    int
	}{
		{"online in the cache", true, nil, 1},
		{"aged out of the cache, open in history", false, &fakeOpenSessions{open: true}, 1},
		{"offline in both", false, &fakeOpenSessions{open: false}, 0},
		{"history unreadable", false, &fakeOpenSessions{err: errors.New("db: connection reset")}, 1},
		{"no history store", false, nil, 0},
	} {
		db := newFakeRenewalScanQuerier()
		db.states = map[int]billing.DunningState{1: billing.DunningActive}
		db.candidates = []billing.RenewalCandidate{basicCandidate(t)}
		db.duePlanChange[1] = scheduledChange(t, 77, scanDay(-1))

		scanner, _ := planChangeScanner(t, db, "5000.00")
		q := &recordingQueue{}
		scanner.SetTaskEnqueuer(q)
		scanner.SetSessionLookup(fakeSessionLookup{online: tc.cache})
		if tc.history != nil {
			scanner.SetOpenSessions(*tc.history)
		}
		if err := scanner.Scan(context.Background()); err != nil {
			t.Fatalf("%s: Scan: %v", tc.name, err)
		}
		if len(db.applied) != 1 {
			t.Fatalf("%s: the plan change was not applied", tc.name)
		}
		if got := len(q.ofType(fup.TaskTypeCoA)); got != tc.want {
			t.Errorf("%s: %d CoAs queued, want %d", tc.name, got, tc.want)
		}
	}
}
