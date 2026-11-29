package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/maaransoft/isp-bss-oss/internal/fup"
	"github.com/maaransoft/isp-bss-oss/internal/health"
	"github.com/maaransoft/isp-bss-oss/internal/jobqueue"
	"github.com/maaransoft/isp-bss-oss/internal/middleware"
	"github.com/maaransoft/isp-bss-oss/internal/nas"
	"github.com/rs/zerolog/log"
)

// sessionTaskRetention bounds how long a completed session-control task's
// result is kept in the queue, matching the retention the FUP scanner already uses
// for CoA tasks.
const sessionTaskRetention = 24 * time.Hour

// SessionReader serves the NOC-facing live session view.
// Satisfied by *cache.SessionStore.
type SessionReader interface {
	GetActiveSession(ctx context.Context, subscriberID int) (*health.SessionSummary, error)
}

// OpenSessionChecker reports whether session history has a session open for
// a subscriber: the record a CoA or disconnect task resolves its sessions
// from when it runs. Satisfied by *db.FUPStore.
type OpenSessionChecker interface {
	HasOpenSession(ctx context.Context, subscriberID int) (bool, error)
}

// SessionController resolves a NAS-issued session_id to the subscriber and NAS
// address that own it, and flips FUP throttle state. Satisfied by
// *db.FUPStore.
type SessionController interface {
	// ResolveSessionSubscriber takes the NAS as well when the caller knows it
	// (onNAS), since two NASes can issue one session id; with "" it reports
	// ErrSessionAmbiguous when more than one has the id open.
	ResolveSessionSubscriber(ctx context.Context, sessionID, onNAS string) (subscriberID int, nasIP string, err error)
	SetFUPActive(ctx context.Context, subscriberID int, active bool) error
	// SetSpeedOverride and ClearSpeedOverride back the owner's temporary
	// speed override (distinct from FUP: a manual, time-boxed rate change
	// that leaves the billed plan untouched). expiresAt nil means "until
	// manually cleared".
	SetSpeedOverride(ctx context.Context, subscriberID int, rateLimit string, expiresAt *time.Time) error
	ClearSpeedOverride(ctx context.Context, subscriberID int) error
}

// TaskEnqueuer is the subset of *jobqueue.Client the API needs to trigger
// session-control tasks that the radiusd worker pool executes.
type TaskEnqueuer interface {
	Enqueue(task *jobqueue.Task, opts ...jobqueue.Option) (*jobqueue.TaskInfo, error)
}

// GetActiveSession handles GET /api/v1/sessions/{subscriber_id}/active.
func (h *Handler) GetActiveSession(w http.ResponseWriter, r *http.Request) {
	subscriberID, err := pathInt(r, "subscriber_id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "ERR_BAD_REQUEST", "invalid subscriber_id")
		return
	}
	if h.sessions == nil {
		writeError(w, http.StatusServiceUnavailable, "ERR_UNAVAILABLE", "session store not configured")
		return
	}

	sess, err := h.sessions.GetActiveSession(r.Context(), subscriberID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "ERR_INTERNAL", "session lookup failed")
		return
	}
	if sess == nil {
		writeError(w, http.StatusNotFound, "ERR_NO_ACTIVE_SESSION", "no active session found")
		return
	}
	writeJSON(w, http.StatusOK, sess)
}

// Errors RequestDisconnect reports, so each caller can word them its own way
// (a JSON error code for the API, a sentence for the console).
var (
	ErrSessionControlUnavailable = errors.New("api: session control not configured")
	ErrSessionNotFound           = errors.New("api: no active session with that id")
	// ErrSessionAmbiguous: more than one NAS has a session open with the id
	// and the caller did not say which. Acct-Session-Id is only unique per
	// NAS, and not always that (see radius.AccountingStore).
	ErrSessionAmbiguous = errors.New("api: more than one router has a session with that id")
)

// RequestDisconnect enqueues a PoD (Disconnect-Request) for a live session and
// writes the audit entry. The radiusd worker pool sends the packet and retries
// with backoff, so this returns once the task is queued, not once the NAS has
// answered. It returns the subscriber the session belonged to.
//
// nasIP names the NAS the session is on, when the caller knows it; "" lets
// the session id alone find it, which is refused (ErrSessionAmbiguous) when
// more than one NAS has the id open. Taking either used to send the
// disconnect to whichever came first, ending another subscriber's session.
//
// Shared by the API route and the operations console, the same way the
// console delegates password resets and bulk actions here: one code path, one
// audit line, whichever screen the disconnect came from.
func (h *Handler) RequestDisconnect(ctx context.Context, sessionID, nasIP string) (int, error) {
	if h.sessionCtl == nil || h.tasks == nil {
		return 0, ErrSessionControlUnavailable
	}
	subscriberID, nasIP, err := h.sessionCtl.ResolveSessionSubscriber(ctx, sessionID, nasIP)
	if errors.Is(err, ErrSessionAmbiguous) {
		return 0, err
	}
	if err != nil {
		return 0, fmt.Errorf("%w: %v", ErrSessionNotFound, err)
	}

	// The session the operator chose, named outright. A payload naming only
	// the subscriber is resolved by the handler to whatever sessions they
	// hold. That used to mean the newest one, which need not be the session
	// clicked on; since disconnects reach every session it would mean all
	// of them, taking down a subscriber's other connections along with the
	// one meant.
	payload, _ := json.Marshal(fup.PoDPayload{NasIP: nasIP, SessionID: sessionID}) //nolint:errcheck // static struct, cannot fail
	task := jobqueue.NewTask(fup.TaskTypePoD, payload,
		jobqueue.Queue(fup.QueueNetCommands), jobqueue.MaxRetry(5), jobqueue.Retention(sessionTaskRetention))
	if _, err := h.tasks.Enqueue(task); err != nil {
		log.Error().Err(err).Str("session_id", sessionID).Msg("api: enqueue PoD task failed")
		return 0, fmt.Errorf("api: enqueue disconnect: %w", err)
	}

	middleware.Audit(ctx, "session.disconnect", sessionID, map[string]any{
		"subscriber_id": subscriberID, "nas_ip": nasIP,
	})
	return subscriberID, nil
}

// sessionNAS reads the optional nas_ip query parameter naming the NAS a
// session is on, writing a 400 and reporting false when it is not an IP.
func sessionNAS(w http.ResponseWriter, r *http.Request) (string, bool) {
	raw := strings.TrimSpace(r.URL.Query().Get("nas_ip"))
	if raw == "" {
		return "", true
	}
	ip := net.ParseIP(raw)
	if ip == nil {
		writeError(w, http.StatusBadRequest, "ERR_BAD_REQUEST", "nas_ip must be an IP address")
		return "", false
	}
	return ip.String(), true
}

// writeSessionAmbiguous is the 409 for a session id open on several NASes.
func writeSessionAmbiguous(w http.ResponseWriter) {
	writeError(w, http.StatusConflict, "ERR_SESSION_AMBIGUOUS",
		"more than one router has a session with that id; name the router with ?nas_ip=")
}

// DisconnectSession handles POST /api/v1/sessions/{session_id}/disconnect,
// with an optional ?nas_ip= naming the NAS the session is on.
// Returns 202 rather than waiting for the NAS round trip; see
// RequestDisconnect.
//
// API §7 | DDS §5.3
func (h *Handler) DisconnectSession(w http.ResponseWriter, r *http.Request) {
	sessionID := r.PathValue("session_id")
	if sessionID == "" {
		writeError(w, http.StatusBadRequest, "ERR_BAD_REQUEST", "session_id is required")
		return
	}
	nasIP, ok := sessionNAS(w, r)
	if !ok {
		return
	}
	_, err := h.RequestDisconnect(r.Context(), sessionID, nasIP)
	switch {
	case errors.Is(err, ErrSessionControlUnavailable):
		writeError(w, http.StatusServiceUnavailable, "ERR_UNAVAILABLE", "session control not configured")
	case errors.Is(err, ErrSessionAmbiguous):
		writeSessionAmbiguous(w)
	case errors.Is(err, ErrSessionNotFound):
		writeError(w, http.StatusNotFound, "ERR_SESSION_NOT_FOUND", "no active session with that id")
	case err != nil:
		writeError(w, http.StatusInternalServerError, "ERR_INTERNAL", "could not enqueue disconnect")
	default:
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "pod_enqueued"})
	}
}

// fupOverrideRequest is the POST /api/v1/sessions/{session_id}/fup-override body.
type fupOverrideRequest struct {
	Action string `json:"action"` // "apply" | "remove"
}

// FUPOverride handles POST /api/v1/sessions/{session_id}/fup-override, with
// the same optional ?nas_ip= as DisconnectSession.
// Sets fup_active directly, then enqueues the same CoA task the scanner would:
// GetSubscriberNASSession picks the throttled or full rate based on that flag,
// so one code path drives both automatic and manual throttling.
//
// API §7 | DDS §5.3
func (h *Handler) FUPOverride(w http.ResponseWriter, r *http.Request) {
	sessionID := r.PathValue("session_id")
	if sessionID == "" {
		writeError(w, http.StatusBadRequest, "ERR_BAD_REQUEST", "session_id is required")
		return
	}
	if h.sessionCtl == nil || h.tasks == nil {
		writeError(w, http.StatusServiceUnavailable, "ERR_UNAVAILABLE", "session control not configured")
		return
	}
	onNAS, ok := sessionNAS(w, r)
	if !ok {
		return
	}

	var req fupOverrideRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "ERR_BAD_REQUEST", err.Error())
		return
	}
	if req.Action != "apply" && req.Action != "remove" {
		writeError(w, http.StatusUnprocessableEntity, "ERR_VALIDATION", "action must be \"apply\" or \"remove\"")
		return
	}

	// Resolving the wrong NAS's session here would throttle or release the
	// wrong subscriber, whose fup_active is what gets set.
	subscriberID, nasIP, err := h.sessionCtl.ResolveSessionSubscriber(r.Context(), sessionID, onNAS)
	if errors.Is(err, ErrSessionAmbiguous) {
		writeSessionAmbiguous(w)
		return
	}
	if err != nil {
		writeError(w, http.StatusNotFound, "ERR_SESSION_NOT_FOUND", "no active session with that id")
		return
	}

	active := req.Action == "apply"
	if err := h.sessionCtl.SetFUPActive(r.Context(), subscriberID, active); err != nil {
		writeError(w, http.StatusInternalServerError, "ERR_INTERNAL", "could not update FUP state")
		return
	}

	payload, _ := json.Marshal(fup.CoAPayload{SubscriberID: subscriberID, NasIP: nasIP}) //nolint:errcheck
	task := jobqueue.NewTask(fup.TaskTypeCoA, payload,
		jobqueue.Queue(fup.QueueNetCommands), jobqueue.MaxRetry(5), jobqueue.Retention(sessionTaskRetention))
	if _, err := h.tasks.Enqueue(task); err != nil {
		log.Error().Err(err).Str("session_id", sessionID).Msg("api: enqueue CoA task failed")
		writeError(w, http.StatusInternalServerError, "ERR_INTERNAL", "could not enqueue CoA")
		return
	}

	middleware.Audit(r.Context(), "session.fup_override", sessionID, map[string]any{
		"subscriber_id": subscriberID, "action": req.Action,
	})
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "coa_enqueued"})
}

// speedOverrideRequest is the POST /api/v1/subscribers/{id}/speed-override body.
type speedOverrideRequest struct {
	RateLimitString string `json:"rate_limit_string"`
	// DurationMinutes 0 or absent means "until manually cleared".
	DurationMinutes int `json:"duration_minutes,omitempty"`
}

// SpeedOverride handles POST /api/v1/subscribers/{id}/speed-override —
// an owner-triggered temporary rate change, independent of the billed plan.
// Restricted to isp_owner (see routes.go's ownerOnly), unlike FUPOverride
// and DisconnectSession which noc_engineer can also use: this changes what
// a specific customer is being charged to receive, not a network-health
// action.
func (h *Handler) SpeedOverride(w http.ResponseWriter, r *http.Request) {
	subscriberID, err := pathInt(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "ERR_BAD_REQUEST", "id must be numeric")
		return
	}
	if h.sessionCtl == nil || h.tasks == nil {
		writeError(w, http.StatusServiceUnavailable, "ERR_UNAVAILABLE", "session control not configured")
		return
	}

	var req speedOverrideRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "ERR_BAD_REQUEST", err.Error())
		return
	}
	req.RateLimitString = strings.TrimSpace(req.RateLimitString)
	if req.RateLimitString == "" {
		writeError(w, http.StatusUnprocessableEntity, "ERR_VALIDATION", "rate_limit_string is required")
		return
	}
	// Checked with the parser the vendor builders use. A rate they cannot
	// render is not refused at authentication: the Accept goes out with no
	// bandwidth attribute, and the subscriber is unshaped until the override
	// is cleared — the opposite of what an override is usually for.
	if err := nas.ValidatePlainRateLimit(req.RateLimitString); err != nil {
		writeError(w, http.StatusUnprocessableEntity, "ERR_VALIDATION",
			"rate_limit_string must be a plain down/up rate such as \"10M/10M\" or \"512k/256k\"")
		return
	}
	if req.DurationMinutes < 0 {
		writeError(w, http.StatusUnprocessableEntity, "ERR_VALIDATION", "duration_minutes must not be negative")
		return
	}

	var expiresAt *time.Time
	if req.DurationMinutes > 0 {
		t := time.Now().Add(time.Duration(req.DurationMinutes) * time.Minute)
		expiresAt = &t
	}

	if err := h.sessionCtl.SetSpeedOverride(r.Context(), subscriberID, req.RateLimitString, expiresAt); err != nil {
		writeError(w, http.StatusInternalServerError, "ERR_INTERNAL", "could not set speed override")
		return
	}

	h.enqueueSpeedOverrideCoA(r.Context(), subscriberID)

	middleware.Audit(r.Context(), "subscriber.speed_override", strconv.Itoa(subscriberID), map[string]any{
		"rate_limit_string": req.RateLimitString, "duration_minutes": req.DurationMinutes,
	})
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "coa_enqueued"})
}

// ClearSpeedOverride handles POST /api/v1/subscribers/{id}/speed-override/clear.
func (h *Handler) ClearSpeedOverride(w http.ResponseWriter, r *http.Request) {
	subscriberID, err := pathInt(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "ERR_BAD_REQUEST", "id must be numeric")
		return
	}
	if h.sessionCtl == nil || h.tasks == nil {
		writeError(w, http.StatusServiceUnavailable, "ERR_UNAVAILABLE", "session control not configured")
		return
	}

	if err := h.sessionCtl.ClearSpeedOverride(r.Context(), subscriberID); err != nil {
		writeError(w, http.StatusInternalServerError, "ERR_INTERNAL", "could not clear speed override")
		return
	}

	h.enqueueSpeedOverrideCoA(r.Context(), subscriberID)

	middleware.Audit(r.Context(), "subscriber.speed_override_cleared", strconv.Itoa(subscriberID), nil)
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "coa_enqueued"})
}

// enqueueSpeedOverrideCoA pushes the same CoA task the FUP scanner uses.
// NasIP is left blank deliberately: fup.CoAHandler.ProcessTask resolves the
// live NAS session fresh from GetSubscriberNASSession at execution time
// rather than trusting a snapshot (see that type's own doc comment), so the
// payload only needs the subscriber id. If the subscriber has no active
// session right now, the task fails harmlessly — the override is already
// stored and takes effect on their next Access-Accept regardless.
func (h *Handler) enqueueSpeedOverrideCoA(_ context.Context, subscriberID int) {
	payload, _ := json.Marshal(fup.CoAPayload{SubscriberID: subscriberID}) //nolint:errcheck
	task := jobqueue.NewTask(fup.TaskTypeCoA, payload,
		jobqueue.Queue(fup.QueueNetCommands), jobqueue.MaxRetry(5), jobqueue.Retention(sessionTaskRetention))
	if _, err := h.tasks.Enqueue(task); err != nil {
		log.Error().Err(err).Int("subscriber_id", subscriberID).Msg("api: enqueue speed-override CoA task failed")
	}
}
