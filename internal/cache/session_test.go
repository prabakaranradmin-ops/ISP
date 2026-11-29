package cache

import (
	"testing"

	"github.com/maaransoft/isp-bss-oss/internal/radius"
)

// TestSessionTTLOutlastsMissedInterimUpdates — a live session reads as
// offline once SessionTTL passes without an accounting update, and the NAS
// is asked for one every radius.AcctInterimInterval. Reading offline is what
// stops a suspension sending its disconnect, so the window must survive a
// few lost datagrams, not one.
func TestSessionTTLOutlastsMissedInterimUpdates(t *testing.T) {
	if SessionTTL < 3*radius.AcctInterimInterval {
		t.Errorf("SessionTTL %v leaves room for fewer than three interim updates at %v",
			SessionTTL, radius.AcctInterimInterval)
	}
}
