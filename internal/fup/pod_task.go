package fup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/maaransoft/isp-bss-oss/internal/jobqueue"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/rs/zerolog/log"
	"layeh.com/radius"

	"github.com/maaransoft/isp-bss-oss/internal/nas"
)

var podAckTotal = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "fup_pod_ack_total",
	Help: "PoD (Disconnect-Request) response counts by result",
}, []string{"result"})

// PoDPayload is the task payload for a forced disconnect.
//
// Either the session is named directly, or it is resolved from a subscriber.
// The direct form exists for voucher-backed hotspot sessions (FR-HSP-001),
// which have no subscriber row to look up — see migration 034's
// chk_grant_has_exactly_one_source.
type PoDPayload struct {
	SubscriberID int `json:"subscriber_id,omitempty"`
	// Username, when given, is dropped from radiusd's auth cache just before
	// the disconnect goes out. See PoDHandler.SetSubscriberCache.
	Username string `json:"username,omitempty"`
	// NasIP and SessionID, when both set, are used as-is and no subscriber
	// lookup happens.
	NasIP     string `json:"nas_ip,omitempty"`
	SessionID string `json:"session_id,omitempty"`
}

// direct reports whether the payload names its own session.
func (p PoDPayload) direct() bool { return p.NasIP != "" && p.SessionID != "" }

// PoDHandler processes forced-disconnect tasks with exponential backoff via
// queue retry, sharing CoAQuerier since both need the same NAS session lookup.
//
// FR: FR-NET-002, FR-NAS-002 | DDS §5.3 | MDS §4.11
type PoDHandler struct {
	db          CoAQuerier
	secret      []byte
	port        int
	nasResolver *nas.Resolver
	subCache    SubscriberCacheInvalidator
}

// SubscriberCacheInvalidator drops one subscriber from the RADIUS auth
// cache. Satisfied by *cache.SubscriberCache.
type SubscriberCacheInvalidator interface {
	InvalidateSubscriber(ctx context.Context, username string) error
}

// SetSubscriberCache attaches radiusd's auth cache, so a disconnect that
// names its subscriber clears them from it first.
//
// A disconnect after a status change is how the change reaches a live
// session: the router redials and the new Accept carries the new terms. But
// radiusd answers that redial from a cache that holds a subscriber for a
// minute after they last authenticated, and only radiusd can clear it. The
// API, which runs in another process, cannot. So a change made there within
// a minute of the subscriber's last login, such as a suspension reverted by
// the operator who made it, was answered on the old status. A subscriber
// just restored to active was walled in again, or one just suspended was
// back online. Clearing the entry here, in the process that holds it and
// just before the disconnect, closes that window whoever queued the task.
func (h *PoDHandler) SetSubscriberCache(c SubscriberCacheInvalidator) { h.subCache = c }

// NewPoDHandler constructs a PoDHandler targeting DefaultCoAPort.
func NewPoDHandler(db CoAQuerier, secret []byte) *PoDHandler {
	return &PoDHandler{db: db, secret: secret, port: DefaultCoAPort}
}

// SetPort overrides the NAS PoD destination port.
func (h *PoDHandler) SetPort(port int) {
	h.port = port
}

// SetNASResolver enables per-NAS secret/port resolution (FR-NAS-002, MDS
// §4.11). PoD carries no vendor-specific attribute for any vendor, so
// unlike CoAHandler this only affects which secret/port is used, never
// packet contents. Optional: unset behaves exactly as before.
func (h *PoDHandler) SetNASResolver(r *nas.Resolver) {
	h.nasResolver = r
}

// ProcessTask implements jobqueue.Handler.
func (h *PoDHandler) ProcessTask(ctx context.Context, t *jobqueue.Task) error {
	var p PoDPayload
	if err := json.Unmarshal(t.Payload(), &p); err != nil {
		return fmt.Errorf("pod: unmarshal payload: %w", err)
	}

	// First, and whether or not a session turns out to be live: a redial
	// already in flight should read the new status too.
	if h.subCache != nil && p.Username != "" {
		if err := h.subCache.InvalidateSubscriber(ctx, p.Username); err != nil {
			log.Warn().Err(err).Str("username", p.Username).Msg("pod: auth-cache invalidation failed")
		}
	}

	sessions := []NASSession{{NasIP: p.NasIP, SessionID: p.SessionID}}
	if !p.direct() {
		var err error
		// Every session the subscriber holds, not only the newest: a
		// suspension that cut the PPPoE line and left a hotspot phone online
		// would have suspended nothing that mattered. See subscriberSessions.
		sessions, _, _, err = subscriberSessions(ctx, h.db, p.SubscriberID)
		if errors.Is(err, ErrNoOpenSession) {
			// Offline: there is nothing to disconnect, which is the outcome
			// wanted. Done rather than dead-lettered (ErrNoOpenSession says
			// what the dead letter cost).
			log.Debug().Int("subscriber_id", p.SubscriberID).Msg("pod: no open session; nothing to disconnect")
			return nil
		}
		if err != nil {
			// The lookup failed, and the session may well be up: retried,
			// like a NAS that did not answer.
			return fmt.Errorf("pod: get NAS session for sub %d: %w", p.SubscriberID, err)
		}
	}

	// A failure on one session does not stop the others. If any failed, the
	// task is retried; by then the sessions that did end have usually sent
	// their Accounting-Stop and drop out of the list, and one that has not
	// is answered "no such session", which counts as done.
	var errs []error
	for _, s := range sessions {
		err := h.sendTo(s)
		closeIfGone(ctx, h.db, s, err)
		if err != nil && !errors.Is(err, ErrSessionNotFound) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// sendTo disconnects one session.
func (h *PoDHandler) sendTo(s NASSession) error {
	secret, port := h.secret, h.port
	if port == 0 {
		port = DefaultCoAPort
	}
	if h.nasResolver != nil {
		device := h.nasResolver.Resolve(s.NasIP)
		secret, port = device.Secret, device.PoDPort
	}
	return SendReliablePoD(s.NasIP, port, s.SessionID, secret)
}

// NewDirectPoDTask builds a disconnect task for a session named outright,
// used where there is no subscriber to resolve it from.
func NewDirectPoDTask(nasIP, sessionID string) (*jobqueue.Task, error) {
	payload, err := json.Marshal(PoDPayload{NasIP: nasIP, SessionID: sessionID})
	if err != nil {
		return nil, fmt.Errorf("pod: marshal payload: %w", err)
	}
	return jobqueue.NewTask(TaskTypePoD, payload,
		jobqueue.Queue(QueueNetCommands),
		jobqueue.MaxRetry(3)), nil
}

// SendReliablePoD sends a Disconnect-Request to the NAS and waits for
// Disconnect-ACK. Returns an error on NAK or timeout — the queue will retry with
// exponential backoff.
//
// DDS §5.3
func SendReliablePoD(nasIP string, port int, sessionID string, secret []byte) error {
	pkt := radius.New(radius.CodeDisconnectRequest, secret)
	pkt.Set(radius.Type(44), []byte(sessionID)) // Acct-Session-Id

	return sendReliableControl(nasIP, port, secret, pkt, radius.CodeDisconnectACK, podAckTotal)
}
