package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/maaransoft/isp-bss-oss/internal/jobqueue"
	"github.com/rs/zerolog/log"
	"github.com/shopspring/decimal"

	"github.com/maaransoft/isp-bss-oss/internal/billing"
	"github.com/maaransoft/isp-bss-oss/internal/fup"
	"github.com/maaransoft/isp-bss-oss/internal/middleware"
	"github.com/maaransoft/isp-bss-oss/internal/radius"
	"github.com/maaransoft/isp-bss-oss/internal/workflow"
)

// Subscriber lifecycle endpoints — FR-BIL-008..011, FR-LC-001..003 | MDS §4.14.
//
// Plan change and termination are deliberately separate endpoints from
// PATCH /subscribers/{id} rather than extensions of it: PATCH already has
// call sites that expect a bare field write with no side effects, and
// overloading it to sometimes prorate, invalidate cache and fire a CoA/PoD —
// based on which field changed — would make its behavior conditional on
// intent invisible in the request body.

// ErrInvalidPlan is returned by LifecycleQuerier.GetPlanChangeInfo when the
// requested new_plan_id does not exist.
var ErrInvalidPlan = errors.New("api: unknown plan id")

// ErrSubscriberNotFound is returned by changeSubscriberPlan (and reused by
// the bulk plan-change loop in subscribers_bulk.go) when the subscriber id
// does not exist.
var ErrSubscriberNotFound = errors.New("api: subscriber not found")

// PlanChangeInfo carries what plan-change proration needs: both plans'
// price/validity and the subscriber's current plan_expiry.
type PlanChangeInfo struct {
	Username        string
	CurrentExpiry   *time.Time
	OldPrice        decimal.Decimal
	OldValidityDays int
	NewPrice        decimal.Decimal
	NewValidityDays int
}

// LifecycleQuerier is the DB surface subscriber lifecycle actions need.
// Satisfied by *db.APIStore.
type LifecycleQuerier interface {
	// GetPlanChangeInfo returns (nil, nil) for an unknown subscriber, and
	// (nil, ErrInvalidPlan) for an unknown newPlanID.
	GetPlanChangeInfo(ctx context.Context, subscriberID, newPlanID int) (*PlanChangeInfo, error)
	SetSubscriberPlan(ctx context.Context, subscriberID, newPlanID int, newExpiry time.Time) (*SubscriberRecord, error)
	TerminateSubscriber(ctx context.Context, subscriberID int) (*SubscriberRecord, error)
}

// RefundQuerier persists a staff-issued refund's business record. Satisfied
// by *db.BillingStore.
type RefundQuerier interface {
	CreateRefund(ctx context.Context, subscriberID, ledgerEntryID int, amount decimal.Decimal, reason, refundedBy string) (int, error)
}

// SubscriberCacheInvalidator drops a cached auth-cache record so the next
// authentication reloads plan/status changes. Satisfied by
// *cache.SubscriberCache.
type SubscriberCacheInvalidator interface {
	InvalidateSubscriber(ctx context.Context, username string) error
}

// ── FR-LC-001: Plan change ──────────────────────────────────────────────────

type planChangeRequest struct {
	NewPlanID int `json:"new_plan_id"`
}

// ChangeSubscriberPlan handles POST /api/v1/subscribers/{id}/plan-change.
//
// Prorates the unused value of the old plan into bonus days on the new one,
// invalidates the subscriber's auth-cache entry, and enqueues a CoA to any active
// session — closing FR-AAA-007, which was specified but never implemented.
//
// FR: FR-LC-001 | MDS §4.14
func (h *Handler) ChangeSubscriberPlan(w http.ResponseWriter, r *http.Request) {
	id, err := pathInt(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "ERR_BAD_REQUEST", "invalid id")
		return
	}
	if h.lifecycle == nil {
		writeError(w, http.StatusServiceUnavailable, "ERR_UNAVAILABLE", "lifecycle store not configured")
		return
	}

	var req planChangeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "ERR_BAD_REQUEST", err.Error())
		return
	}
	if req.NewPlanID <= 0 {
		writeError(w, http.StatusUnprocessableEntity, "ERR_VALIDATION", "new_plan_id is required")
		return
	}

	updated, err := h.changeSubscriberPlan(r.Context(), id, req.NewPlanID)
	switch {
	case errors.Is(err, ErrInvalidPlan):
		writeError(w, http.StatusUnprocessableEntity, "ERR_VALIDATION", "new_plan_id does not exist")
		return
	case errors.Is(err, ErrSubscriberNotFound):
		writeError(w, http.StatusNotFound, "ERR_SUBSCRIBER_NOT_FOUND", "subscriber not found")
		return
	case err != nil:
		writeError(w, http.StatusInternalServerError, "ERR_INTERNAL", "plan change failed")
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

// changeSubscriberPlan runs the actual plan-change logic — proration, cache
// invalidation, CoA push, metric and audit — shared by ChangeSubscriberPlan
// (one subscriber, over HTTP) and BulkChangeSubscriberPlan (many, looped).
// Extracted so a bulk change is exactly N single changes rather than a
// second implementation that could drift from what proration and CoA-push
// actually do for one subscriber.
func (h *Handler) changeSubscriberPlan(ctx context.Context, id, newPlanID int) (*SubscriberRecord, error) {
	info, err := h.lifecycle.GetPlanChangeInfo(ctx, id, newPlanID)
	if errors.Is(err, ErrInvalidPlan) {
		return nil, ErrInvalidPlan
	}
	if err != nil {
		return nil, fmt.Errorf("plan change lookup: %w", err)
	}
	if info == nil {
		return nil, ErrSubscriberNotFound
	}

	newExpiry := computePlanChangeExpiry(info, time.Now())

	updated, err := h.lifecycle.SetSubscriberPlan(ctx, id, newPlanID, newExpiry)
	if err != nil {
		return nil, fmt.Errorf("set subscriber plan: %w", err)
	}
	if updated == nil {
		return nil, ErrSubscriberNotFound
	}

	if h.subCache != nil {
		if err := h.subCache.InvalidateSubscriber(ctx, info.Username); err != nil {
			log.Error().Err(err).Int("subscriber_id", id).Msg("api: auth-cache invalidation failed after plan change")
		}
	}
	enqueueCoAIfSessionActive(ctx, h, id)

	billing.LifecycleActionsTotal.WithLabelValues("plan_change").Inc()
	middleware.Audit(ctx, "subscriber.plan_change", strconv.Itoa(id), map[string]any{
		"new_plan_id": newPlanID, "new_plan_expiry": newExpiry,
	})
	return updated, nil
}

// computePlanChangeExpiry applies the proration rule from MDS §4.14: the
// subscriber always gets the new plan's full validity from now, plus bonus
// days converted from whatever value remained unused on the old plan.
//
// All money math stays in decimal.Decimal — remaining validity is converted
// from a time.Duration via integer nanoseconds rather than float division,
// so day-fraction rounding never enters a currency computation (FR-BIL-002).
func computePlanChangeExpiry(info *PlanChangeInfo, now time.Time) time.Time {
	remaining := time.Duration(0)
	if info.CurrentExpiry != nil {
		if d := info.CurrentExpiry.Sub(now); d > 0 {
			remaining = d
		}
	}
	remainingDays := decimal.NewFromInt(int64(remaining)).Div(decimal.NewFromInt(int64(24 * time.Hour)))

	bonusDays := 0
	if info.OldValidityDays > 0 && info.NewValidityDays > 0 && info.NewPrice.IsPositive() {
		oldDaily := info.OldPrice.Div(decimal.NewFromInt(int64(info.OldValidityDays)))
		credit := oldDaily.Mul(remainingDays)
		newDaily := info.NewPrice.Div(decimal.NewFromInt(int64(info.NewValidityDays)))
		bonusDays = int(credit.Div(newDaily).Floor().IntPart())
	}

	return now.AddDate(0, 0, info.NewValidityDays+bonusDays)
}

// ── FR-LC-002: Termination ──────────────────────────────────────────────────

// terminateRequest is the POST /api/v1/subscribers/{id}/terminate body.
// A reason is required because this endpoint no longer acts directly: it
// files an approval request somebody else has to judge, and they need to
// know what they are signing off on.
type terminateRequest struct {
	Reason string `json:"reason"`
}

// TerminateSubscriber handles POST /api/v1/subscribers/{id}/terminate.
//
// Gated behind second-approver sign-off (FR-WFL-001): this files a pending
// approval request and returns 202. The actual status change and PoD run in
// performGatedAction once a different staff member approves.
//
// FR: FR-LC-002, FR-WFL-001 | MDS §4.14, §4.15
func (h *Handler) TerminateSubscriber(w http.ResponseWriter, r *http.Request) {
	id, err := pathInt(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "ERR_BAD_REQUEST", "invalid id")
		return
	}
	if h.lifecycle == nil || h.approvals == nil {
		writeError(w, http.StatusServiceUnavailable, "ERR_UNAVAILABLE", "lifecycle store not configured")
		return
	}

	var body terminateRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "ERR_BAD_REQUEST", err.Error())
		return
	}
	if body.Reason == "" {
		writeError(w, http.StatusUnprocessableEntity, "ERR_VALIDATION", "reason is required")
		return
	}

	h.requestApproval(w, r, workflow.ApprovalRequest{
		ActionType:   workflow.ActionTerminate,
		SubscriberID: id,
		Reason:       body.Reason,
	})
}

// ── FR-BIL-010: Staff adjustments ───────────────────────────────────────────

type adjustmentRequest struct {
	Amount    string `json:"amount"`
	Direction string `json:"direction"` // "credit" | "debit"
	Reason    string `json:"reason"`
}

// CreateAdjustment handles POST /api/v1/subscribers/{id}/adjustments.
//
// A credit is gated behind second-approver sign-off (FR-WFL-001) and returns
// 202; a debit executes immediately. The asymmetry is deliberate (MDS §4.15):
// a debit only ever reduces what a subscriber can spend and is usually itself
// a correction of an earlier erroneous credit, so gating it would add friction
// to the safer direction of the same feature.
//
// FR: FR-BIL-010, FR-WFL-001 | MDS §4.14, §4.15
func (h *Handler) CreateAdjustment(w http.ResponseWriter, r *http.Request) {
	id, err := pathInt(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "ERR_BAD_REQUEST", "invalid id")
		return
	}
	if h.walletSvc == nil {
		writeError(w, http.StatusServiceUnavailable, "ERR_UNAVAILABLE", "wallet service not configured")
		return
	}

	var req adjustmentRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "ERR_BAD_REQUEST", err.Error())
		return
	}
	if req.Direction != "credit" && req.Direction != "debit" {
		writeError(w, http.StatusUnprocessableEntity, "ERR_VALIDATION", "direction must be \"credit\" or \"debit\"")
		return
	}
	if req.Reason == "" {
		writeError(w, http.StatusUnprocessableEntity, "ERR_VALIDATION", "reason is required")
		return
	}
	amount, err := decimal.NewFromString(req.Amount)
	if err != nil || amount.LessThanOrEqual(decimal.Zero) {
		writeError(w, http.StatusUnprocessableEntity, "ERR_VALIDATION", "amount must be a positive decimal")
		return
	}

	if req.Direction == "credit" {
		if h.approvals == nil {
			writeError(w, http.StatusServiceUnavailable, "ERR_UNAVAILABLE", "approval store not configured")
			return
		}
		h.requestApproval(w, r, workflow.ApprovalRequest{
			ActionType:   workflow.ActionWalletCredit,
			SubscriberID: id,
			Amount:       amountPtr(amount),
			Reason:       req.Reason,
		})
		return
	}

	staffUsername := middleware.SubjectFromContext(r.Context())
	tx, err := h.walletSvc.Post(r.Context(), billing.PostRequest{
		SubscriberID:   id,
		Amount:         amount,
		Direction:      req.Direction,
		CounterAccount: billing.AccountAdjustmentClearing,
		AdjustedBy:     staffUsername,
		Description:    "staff adjustment: " + req.Reason,
	})
	if errors.Is(err, billing.ErrInsufficientBalance) {
		writeError(w, http.StatusUnprocessableEntity, "ERR_VALIDATION", "debit exceeds current wallet balance")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "ERR_INTERNAL", "adjustment failed")
		return
	}

	billing.LifecycleActionsTotal.WithLabelValues("adjustment").Inc()
	middleware.Audit(r.Context(), "subscriber.adjustment", strconv.Itoa(id), map[string]any{
		"amount": amount.StringFixed(2), "direction": req.Direction, "reason": req.Reason,
	})
	writeJSON(w, http.StatusCreated, map[string]string{
		"transaction_id": strconv.Itoa(tx.ID), "wallet_balance": tx.BalanceAfter.StringFixed(2),
	})
}

// ── FR-BIL-011: Refunds ─────────────────────────────────────────────────────

type refundRequest struct {
	Amount string `json:"amount"`
	Reason string `json:"reason"`
}

// CreateRefund handles POST /api/v1/subscribers/{id}/refunds.
//
// Gated behind second-approver sign-off (FR-WFL-001): this files a pending
// approval request and returns 202. The wallet debit and payment_refunds row
// are written in performGatedAction once a different staff member approves.
//
// FR: FR-BIL-011, FR-WFL-001 | MDS §4.14, §4.15
func (h *Handler) CreateRefund(w http.ResponseWriter, r *http.Request) {
	id, err := pathInt(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "ERR_BAD_REQUEST", "invalid id")
		return
	}
	if h.walletSvc == nil || h.refunds == nil || h.approvals == nil {
		writeError(w, http.StatusServiceUnavailable, "ERR_UNAVAILABLE", "refund processing not configured")
		return
	}

	var req refundRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "ERR_BAD_REQUEST", err.Error())
		return
	}
	if req.Reason == "" {
		writeError(w, http.StatusUnprocessableEntity, "ERR_VALIDATION", "reason is required")
		return
	}
	amount, err := decimal.NewFromString(req.Amount)
	if err != nil || amount.LessThanOrEqual(decimal.Zero) {
		writeError(w, http.StatusUnprocessableEntity, "ERR_VALIDATION", "amount must be a positive decimal")
		return
	}

	h.requestApproval(w, r, workflow.ApprovalRequest{
		ActionType:   workflow.ActionRefund,
		SubscriberID: id,
		Amount:       amountPtr(amount),
		Reason:       req.Reason,
	})
}

// ── Session-control helpers ─────────────────────────────────────────────────

const lifecycleTaskRetention = 24 * time.Hour

// enqueueCoAIfSessionActive mirrors FUPOverride's CoA-enqueue pattern
// (internal/api/sessions.go), but starting from a subscriber_id rather than
// a session_id: it looks up whether a session is active first, since a
// plan-change endpoint has no session_id in its URL. A subscriber with no
// active session needs no CoA — their next login already sees the new plan.
func enqueueCoAIfSessionActive(ctx context.Context, h *Handler, subscriberID int) {
	if h.tasks == nil {
		return
	}
	nasIP, ok := sessionToReach(ctx, h, subscriberID)
	if !ok {
		return
	}
	payload, _ := json.Marshal(fup.CoAPayload{SubscriberID: subscriberID, NasIP: nasIP}) //nolint:errcheck
	task := jobqueue.NewTask(fup.TaskTypeCoA, payload,
		jobqueue.Queue(fup.QueueNetCommands), jobqueue.MaxRetry(5), jobqueue.Retention(lifecycleTaskRetention))
	if _, err := h.tasks.Enqueue(task); err != nil {
		log.Error().Err(err).Int("subscriber_id", subscriberID).Msg("api: enqueue CoA task failed")
	}
}

// endSessionIfTermsChanged ends a subscriber's live session after a status
// change that alters what RADIUS would now accept them with:
// radius.LiveSessionMustEnd decides, so the API and the login path cannot
// disagree.
//
// PATCH /subscribers/{id} and the console's bulk status change set such
// statuses and, until 2026-11-28, left the login already in progress alone.
// A subscriber hard-suspended by hand kept full service until the line
// dropped, which on always-on PPPoE can be weeks. Soft suspension has the
// same shape in both directions now that it walls the session in at login.
// A session up before the change keeps full service unless it is ended, and
// one walled in before a restore stays walled in.
//
// before is the status ahead of the change, "" if it could not be read,
// which counts as a change (see LiveSessionMustEnd).
//
// The subscriber's username rides on the disconnect, so radiusd clears its
// own auth cache before the redial; the invalidation here reaches only this
// process. See fup.PoDHandler.SetSubscriberCache.
func (h *Handler) endSessionIfTermsChanged(ctx context.Context, before string, sub *SubscriberRecord) {
	if sub == nil || !radius.LiveSessionMustEnd(before, sub.Status) {
		return
	}
	h.invalidateSubscriberCache(ctx, sub.Username)
	enqueuePoDIfSessionActive(ctx, h, sub.ID, sub.Username)
}

// statusBefore reads a subscriber's status ahead of a change, or "" when it
// cannot be read. A failed read is not a reason to refuse the change; the
// change itself will report whether the subscriber exists.
func (h *Handler) statusBefore(ctx context.Context, id int) string {
	sub, err := h.db.GetSubscriberByID(ctx, id)
	if err != nil || sub == nil {
		return ""
	}
	return sub.Status
}

// sessionToReach reports whether a CoA or disconnect for the subscriber has
// a session to reach, with the NAS of their newest live one when the
// live-session cache knows it.
//
// The cache answers first, and is right whenever it says online. It is not
// the record, though: its row ages out 30 minutes after the last accounting
// update, which a NAS that sends no interim updates, a backhaul outage or a
// lost write all produce while the session is still up. Asked alone, it
// left a hard-suspended subscriber on such a session at full service.
// Session history, which the task resolves its sessions from when it runs,
// decides then. A failure to read it counts as a session: an unneeded
// disconnect is a task that finds nothing to do, and a missed one is a
// suspended account at full speed.
func sessionToReach(ctx context.Context, h *Handler, subscriberID int) (nasIP string, ok bool) {
	if h.sessions != nil {
		if sess, err := h.sessions.GetActiveSession(ctx, subscriberID); err == nil && sess != nil {
			return sess.NasIP, true
		}
	}
	if h.openSessions == nil {
		return "", false
	}
	open, err := h.openSessions.HasOpenSession(ctx, subscriberID)
	if err != nil {
		log.Warn().Err(err).Int("subscriber_id", subscriberID).
			Msg("api: could not read session history; queueing the session change anyway")
		return "", true
	}
	return "", open
}

// enqueuePoDIfSessionActive mirrors DisconnectSession's PoD-enqueue pattern,
// starting from a subscriber_id. A subscriber with no active session has
// nothing to disconnect.
func enqueuePoDIfSessionActive(ctx context.Context, h *Handler, subscriberID int, username string) {
	if h.tasks == nil {
		return
	}
	if _, ok := sessionToReach(ctx, h, subscriberID); !ok {
		return
	}
	payload, _ := json.Marshal(fup.PoDPayload{SubscriberID: subscriberID, Username: username}) //nolint:errcheck
	task := jobqueue.NewTask(fup.TaskTypePoD, payload,
		jobqueue.Queue(fup.QueueNetCommands), jobqueue.MaxRetry(5), jobqueue.Retention(lifecycleTaskRetention))
	if _, err := h.tasks.Enqueue(task); err != nil {
		log.Error().Err(err).Int("subscriber_id", subscriberID).Msg("api: enqueue PoD task failed")
	}
}
