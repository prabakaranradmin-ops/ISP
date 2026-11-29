//go:build integration

// Integration tests for the FUP scanner, CoA sender and dead-letter monitor.
//
// Covers INT-FUP-001 .. INT-FUP-004 and INT-NOTIF-005 from the Integration Tests
// tracker sheet. The tracker lists the last three under ./internal/tasks/; the
// task handlers actually live in this package, so they are exercised here.
//
// The queue runs against a real PostgreSQL (internal/jobqueue, migration
// 037), so queue routing, idempotency keys and dead-lettering are exercised
// through the genuine client and inspector rather than mocked. These ran
// against a real in-process Redis (miniredis) for the same reason before
// the queue moved off Asynq.
//
// Run: ./scripts/run_db_tests.sh, which sets TEST_DB_DSN
package fup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maaransoft/isp-bss-oss/internal/jobqueue"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"layeh.com/radius"
)

// ── Test doubles ────────────────────────────────────────────────────────────

// itFUPDB is an in-memory FUPQuerier.
type itFUPDB struct {
	mu          sync.Mutex
	changes     []ThrottleChange
	atWarning   []SessionStats
	fupActiveOn map[int]bool
	// appliedRates records what SetFUPAppliedRate was called with, so a
	// test can assert the rate the scanner committed rather than only that
	// a CoA was queued.
	appliedRates map[int]string
	// expiredOverrides is what ListExpiredSpeedOverrides reports; cleared
	// records which ids ClearSpeedOverride was actually called for, so a
	// test can assert the auto-revert swept what it claimed to.
	expiredOverrides []int
	cleared          map[int]bool
}

func (db *itFUPDB) SessionsNeedingThrottleChange(context.Context) ([]ThrottleChange, error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	return db.changes, nil
}

func (db *itFUPDB) SetFUPAppliedRate(_ context.Context, subscriberID int, rate string) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.appliedRates == nil {
		db.appliedRates = map[int]string{}
	}
	if db.fupActiveOn == nil {
		db.fupActiveOn = map[int]bool{}
	}
	db.appliedRates[subscriberID] = rate
	// The real store writes fup_active in the same UPDATE (FR-CAT-003), so
	// the fake does too. Letting them diverge here would make this fake
	// model a state the database cannot hold — and the tests asserting that
	// the legacy boolean stays in step would pass or fail for reasons that
	// have nothing to do with the code under test.
	db.fupActiveOn[subscriberID] = rate != ""
	return nil
}

func (db *itFUPDB) GetSessionsAtWarning(context.Context, int) ([]SessionStats, error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	return db.atWarning, nil
}

func (db *itFUPDB) SetFUPActive(_ context.Context, subscriberID int, active bool) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.fupActiveOn == nil {
		db.fupActiveOn = map[int]bool{}
	}
	db.fupActiveOn[subscriberID] = active
	return nil
}

func (db *itFUPDB) ListExpiredSpeedOverrides(context.Context) ([]int, error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	return db.expiredOverrides, nil
}

func (db *itFUPDB) ClearSpeedOverride(_ context.Context, subscriberID int) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.cleared == nil {
		db.cleared = map[int]bool{}
	}
	db.cleared[subscriberID] = true
	return nil
}

// clearedOverrides returns the ids ClearSpeedOverride was called for.
func (db *itFUPDB) clearedOverrides() map[int]bool {
	db.mu.Lock()
	defer db.mu.Unlock()
	out := make(map[int]bool, len(db.cleared))
	for id, v := range db.cleared {
		out[id] = v
	}
	return out
}

// itCoADB is an in-memory CoAQuerier pointing at a stub NAS.
type itCoADB struct {
	nasIP     string
	sessionID string
	rateLimit string
}

func (db *itCoADB) GetSubscriberNASSession(context.Context, int) (string, string, string, int, error) {
	return db.nasIP, db.sessionID, db.rateLimit, 0, nil
}

// itAlerter records the alerts fired at it.
type itAlerter struct {
	mu     sync.Mutex
	events []string
}

func (a *itAlerter) Trigger(event string, _ any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.events = append(a.events, event)
}

func (a *itAlerter) WasTriggered(event string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, e := range a.events {
		if e == event {
			return true
		}
	}
	return false
}

// itNotifier records the notifications the warning handler dispatches.
type itNotifier struct {
	mu    sync.Mutex
	calls []itNotifyCall
	err   error
}

type itNotifyCall struct {
	SubscriberID int
	TemplateID   string
	TriggerEvent string
	Vars         []string
}

func (n *itNotifier) Notify(_ context.Context, subscriberID int, templateID, triggerEvent string, vars []string, channels ...string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.err != nil {
		return n.err
	}
	n.calls = append(n.calls, itNotifyCall{subscriberID, templateID, triggerEvent, vars})
	return nil
}

func (n *itNotifier) snapshot() []itNotifyCall {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]itNotifyCall(nil), n.calls...)
}

// ── Helpers ─────────────────────────────────────────────────────────────────

// itQueue returns a pool, client and inspector against the real queue
// tables, emptied first so a test starts from a known state.
func itQueue(t *testing.T) (*pgxpool.Pool, *jobqueue.Client, *jobqueue.Inspector) {
	t.Helper()
	dsn := os.Getenv("TEST_DB_DSN")
	if dsn == "" {
		t.Skip("TEST_DB_DSN not set — run via ./scripts/run_db_tests.sh")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect to test database: %v", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		t.Fatalf("ping test database: %v", err)
	}
	t.Cleanup(pool.Close)

	if _, err := pool.Exec(ctx, `TRUNCATE TABLE jobqueue_tasks RESTART IDENTITY`); err != nil {
		t.Fatalf("truncate jobqueue_tasks: %v", err)
	}
	return pool, jobqueue.NewClient(pool), jobqueue.NewInspector(pool)
}

// itPendingTasks lists pending tasks on a queue.
func itPendingTasks(t *testing.T, inspector *jobqueue.Inspector, queue string) []jobqueue.PendingTask {
	t.Helper()
	tasks, err := inspector.ListPending(context.Background(), queue)
	if err != nil {
		t.Fatalf("list %s: %v", queue, err)
	}
	return tasks
}

// itDeadLetter drives a task to the terminal dead state directly.
//
// Exhausting retries is what dead-letters a task in production; forcing the
// state reaches the same place without burning the backoff delays, which is
// the same shortcut the Asynq version of these tests took with ArchiveTask.
func itDeadLetter(t *testing.T, pool *pgxpool.Pool, taskID int64) {
	t.Helper()
	_, err := pool.Exec(context.Background(),
		`UPDATE jobqueue_tasks SET status = 'dead', completed_at = now() WHERE id = $1`, taskID)
	if err != nil {
		t.Fatalf("dead-letter task %d: %v", taskID, err)
	}
}

func itCounterValue(t *testing.T, c prometheus.Counter) float64 {
	t.Helper()
	var m dto.Metric
	if err := c.Write(&m); err != nil {
		t.Fatalf("read counter: %v", err)
	}
	return m.GetCounter().GetValue()
}

func itCounterVecValue(t *testing.T, v *prometheus.CounterVec, labels ...string) float64 {
	t.Helper()
	c, err := v.GetMetricWithLabelValues(labels...)
	if err != nil {
		t.Fatalf("counter vec %v: %v", labels, err)
	}
	var m dto.Metric
	if err := c.Write(&m); err != nil {
		t.Fatalf("read counter vec: %v", err)
	}
	return m.GetCounter().GetValue()
}

// itStubNAS listens on 127.0.0.1 and answers CoA-Requests with the given code.
// It returns the port it bound and a channel counting received requests.
func itStubNAS(t *testing.T, secret []byte, respondWith radius.Code) (int, <-chan struct{}) {
	t.Helper()
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatalf("stub NAS listen: %v", err)
	}
	received := make(chan struct{}, 64)

	done := make(chan struct{})
	t.Cleanup(func() {
		close(done)
		_ = conn.Close()
	})

	go func() {
		buf := make([]byte, 4096)
		for {
			n, addr, err := conn.ReadFromUDP(buf)
			if err != nil {
				select {
				case <-done:
					return
				default:
					return
				}
			}
			req, err := radius.Parse(buf[:n], secret)
			if err != nil {
				continue
			}
			select {
			case received <- struct{}{}:
			default:
			}
			resp := req.Response(respondWith)
			encoded, err := resp.Encode()
			if err != nil {
				continue
			}
			_, _ = conn.WriteToUDP(encoded, addr)
		}
	}()

	return conn.LocalAddr().(*net.UDPAddr).Port, received
}

// The auto-revert sweep: an expired speed override is cleared and a CoA is
// queued to put the subscriber back on their real rate.
//
// This had no test at all. The stub carried `expiredOverrides` to feed
// ListExpiredSpeedOverrides and `cleared` to record what ClearSpeedOverride
// was called for, with a comment saying it existed "so a test can assert the
// auto-revert swept what it claimed to" — and nothing ever set the first or
// read the second, so scanExpiredOverrides was never exercised. Found on
// 2026-11-23 because `unused` flagged the accessor nobody called.
//
// Both halves matter. Clearing the override without the CoA leaves the
// subscriber throttled on the router until they next reconnect; the CoA
// without the clear un-throttles them and then re-throttles them on the next
// Access-Accept.
func TestFR_FUP_001_AnExpiredOverrideIsClearedAndReverted(t *testing.T) {
	_, client, inspector := itQueue(t)

	db := &itFUPDB{expiredOverrides: []int{7, 9}}
	scanner := NewScanner(db, client)
	if err := scanner.scan(context.Background()); err != nil {
		t.Fatalf("scan: %v", err)
	}

	cleared := db.clearedOverrides()
	for _, id := range []int{7, 9} {
		if !cleared[id] {
			t.Errorf("subscriber %d's expired override was not cleared", id)
		}
	}
	if len(cleared) != 2 {
		t.Errorf("cleared %d overrides, want exactly the 2 that expired: %v", len(cleared), cleared)
	}

	pending := itPendingTasks(t, inspector, QueueNetCommands)
	if len(pending) != 2 {
		t.Fatalf("%s queue: want one revert CoA per expired override (2), got %d",
			QueueNetCommands, len(pending))
	}
	queued := map[int]bool{}
	for _, task := range pending {
		if task.Type != TaskTypeCoA {
			t.Errorf("task type: want %q, got %q", TaskTypeCoA, task.Type)
		}
		var payload CoAPayload
		if err := json.Unmarshal(task.Payload, &payload); err != nil {
			t.Fatalf("unmarshal CoA payload: %v", err)
		}
		queued[payload.SubscriberID] = true
	}
	for _, id := range []int{7, 9} {
		if !queued[id] {
			t.Errorf("no revert CoA was queued for subscriber %d, so the router keeps throttling them", id)
		}
	}
}

// ── INT-FUP-001 ─────────────────────────────────────────────────────────────

// TestFR_FUP_001_FUPScanner_EnqueuesCoAOn100Pct verifies a session at or above its FUP
// threshold enqueues exactly one CoA task on the network_commands queue and
// flips fup_active.
//
// INT-FUP-001 | FR-FUP-001
func TestFR_FUP_001_FUPScanner_EnqueuesCoAOn100Pct(t *testing.T) {
	_, client, inspector := itQueue(t)

	const threshold = int64(1_771_674_009_600) // 1.65 TB
	db := &itFUPDB{
		changes: []ThrottleChange{{
			SubscriberID:    42,
			Username:        "heavy@isp",
			NasIP:           "10.10.0.1",
			TargetThreshold: threshold,
			BytesUsed:       threshold + 1,
			TargetRate:      "10M/10M",
		}},
	}

	scanner := NewScanner(db, client)
	if err := scanner.scan(context.Background()); err != nil {
		t.Fatalf("scan: %v", err)
	}

	pending := itPendingTasks(t, inspector, QueueNetCommands)
	if len(pending) != 1 {
		t.Fatalf("%s queue: want 1 task, got %d", QueueNetCommands, len(pending))
	}
	if pending[0].Type != TaskTypeCoA {
		t.Errorf("task type: want %q, got %q", TaskTypeCoA, pending[0].Type)
	}

	var payload CoAPayload
	if err := json.Unmarshal(pending[0].Payload, &payload); err != nil {
		t.Fatalf("unmarshal CoA payload: %v", err)
	}
	if payload.SubscriberID != 42 {
		t.Errorf("payload subscriber_id: want 42, got %d", payload.SubscriberID)
	}
	if payload.NasIP != "10.10.0.1" {
		t.Errorf("payload nas_ip: want 10.10.0.1, got %q", payload.NasIP)
	}
	if !db.fupActiveOn[42] {
		t.Error("expected fup_active to be set for the breaching subscriber")
	}
}

// TestFR_FUP_001_FUPScanner_SkipsUnlimitedAndAlreadyThrottled verifies unlimited plans and
// already-throttled sessions do not generate CoA traffic.
//
// INT-FUP-001 (supporting) | FR-FUP-001
// Deciding who needs a throttle change moved into SQL with FR-CAT-003:
// unlimited plans, subscribers already on the right rate, and subscribers
// under a manual speed override are all excluded by
// SessionsNeedingThrottleChange itself. That filtering is asserted against a
// real database in internal/db (TestFR_CAT_003_*) — what is left for the
// scanner is that it enqueues nothing when the query says nothing needs
// changing, which is the steady state on almost every one of its ticks.
func TestFR_FUP_001_FUPScanner_EnqueuesNothingWhenNoRateIsWrong(t *testing.T) {
	_, client, inspector := itQueue(t)

	scanner := NewScanner(&itFUPDB{}, client)
	if err := scanner.scan(context.Background()); err != nil {
		t.Fatalf("scan: %v", err)
	}

	if pending := itPendingTasks(t, inspector, QueueNetCommands); len(pending) != 0 {
		t.Errorf("want no CoA tasks, got %d", len(pending))
	}
}

// ── INT-FUP-002 ─────────────────────────────────────────────────────────────

// TestFR_FUP_004_FUPScanner_Warns80Pct verifies an 80%-of-quota session enqueues one
// warning notification, and that a repeat scan does not enqueue a second.
//
// INT-FUP-002 | FR-FUP-004
func TestFR_FUP_004_FUPScanner_Warns80Pct(t *testing.T) {
	_, client, inspector := itQueue(t)

	const threshold = int64(3_543_348_019_200) // 3.3 TB
	db := &itFUPDB{
		atWarning: []SessionStats{{
			SubscriberID: 77,
			Username:     "nearly@isp",
			NasIP:        "10.10.0.2",
			FUPThreshold: threshold,
			BytesUsed:    threshold * 82 / 100,
		}},
	}

	before := itCounterValue(t, fupWarningEnqueued)
	scanner := NewScanner(db, client)
	if err := scanner.scan(context.Background()); err != nil {
		t.Fatalf("first scan: %v", err)
	}

	pending := itPendingTasks(t, inspector, QueueNotifications)
	if len(pending) != 1 {
		t.Fatalf("%s queue: want 1 task, got %d", QueueNotifications, len(pending))
	}
	if pending[0].Type != TaskTypeFUPWarning {
		t.Errorf("task type: want %q, got %q", TaskTypeFUPWarning, pending[0].Type)
	}

	var payload WarningPayload
	if err := json.Unmarshal(pending[0].Payload, &payload); err != nil {
		t.Fatalf("unmarshal warning payload: %v", err)
	}
	if payload.SubscriberID != 77 || payload.Username != "nearly@isp" {
		t.Errorf("payload: got %+v", payload)
	}
	if payload.PctUsed < FUPWarningPct || payload.PctUsed >= 100 {
		t.Errorf("pct_used: want between %d and 99, got %d", FUPWarningPct, payload.PctUsed)
	}
	if got := itCounterValue(t, fupWarningEnqueued); got != before+1 {
		t.Errorf("fup_warning_enqueued_total: want +1, got %v", got-before)
	}

	// The scanner runs every 10s; the idempotency key must stop the same
	// subscriber being warned again on the next tick.
	if err := scanner.scan(context.Background()); err != nil {
		t.Fatalf("second scan: %v", err)
	}
	pending = itPendingTasks(t, inspector, QueueNotifications)
	if len(pending) != 1 {
		t.Errorf("idempotency key failed: want 1 task after rescan, got %d", len(pending))
	}
	if got := itCounterValue(t, fupWarningEnqueued); got != before+1 {
		t.Errorf("rescan must not count a second enqueue, delta %v", got-before)
	}
}

// TestFR_FUP_004_FUPScanner_WarningTaskIDIsPerQuotaCycle verifies the idempotency key
// distinguishes subscribers and quota cycles.
//
// INT-FUP-002 (supporting) | FR-FUP-004
func TestFR_FUP_004_FUPScanner_WarningTaskIDIsPerQuotaCycle(t *testing.T) {
	if a, b := WarningTaskID(1, 100), WarningTaskID(2, 100); a == b {
		t.Errorf("different subscribers must get different task IDs, both %q", a)
	}
	if a, b := WarningTaskID(1, 100), WarningTaskID(1, 200); a == b {
		t.Errorf("different quota cycles must get different task IDs, both %q", a)
	}
}

// ── INT-FUP-003 ─────────────────────────────────────────────────────────────

// TestFR_FUP_002_CoATask_RetriesOnNAK verifies a CoA-NAK from the NAS produces an error
// from ProcessTask (which is what drives the Asynq retry) and counts a nak.
//
// INT-FUP-003 | FR-FUP-002
func TestFR_FUP_002_CoATask_RetriesOnNAK(t *testing.T) {
	secret := []byte("coa-secret")
	port, received := itStubNAS(t, secret, radius.CodeCoANAK)

	handler := NewCoAHandler(&itCoADB{
		nasIP:     "127.0.0.1",
		sessionID: "sess-nak-001",
		rateLimit: "10M/10M",
	}, secret)
	handler.SetPort(port)

	beforeNAK := itCounterVecValue(t, coaAckTotal, "nak")

	payload, _ := json.Marshal(CoAPayload{SubscriberID: 9, NasIP: "127.0.0.1"})
	err := handler.ProcessTask(context.Background(), jobqueue.NewTask(TaskTypeCoA, payload))

	if err == nil {
		t.Fatal("CoA-NAK must return an error so Asynq retries the task")
	}
	select {
	case <-received:
	default:
		t.Error("stub NAS received no CoA-Request")
	}
	if got := itCounterVecValue(t, coaAckTotal, "nak"); got != beforeNAK+1 {
		t.Errorf("fup_coa_ack_total{result=nak}: want +1, got %v", got-beforeNAK)
	}
}

// TestFR_FUP_002_CoATask_SucceedsOnACK verifies a CoA-ACK completes the task without error.
//
// INT-FUP-003 (supporting) | FR-FUP-002
func TestFR_FUP_002_CoATask_SucceedsOnACK(t *testing.T) {
	secret := []byte("coa-secret")
	port, _ := itStubNAS(t, secret, radius.CodeCoAACK)

	handler := NewCoAHandler(&itCoADB{
		nasIP:     "127.0.0.1",
		sessionID: "sess-ack-001",
		rateLimit: "10M/10M",
	}, secret)
	handler.SetPort(port)

	beforeACK := itCounterVecValue(t, coaAckTotal, "ack")

	payload, _ := json.Marshal(CoAPayload{SubscriberID: 10, NasIP: "127.0.0.1"})
	if err := handler.ProcessTask(context.Background(), jobqueue.NewTask(TaskTypeCoA, payload)); err != nil {
		t.Fatalf("CoA-ACK must succeed, got: %v", err)
	}
	if got := itCounterVecValue(t, coaAckTotal, "ack"); got != beforeACK+1 {
		t.Errorf("fup_coa_ack_total{result=ack}: want +1, got %v", got-beforeACK)
	}
}

// TestFR_FUP_002_CoATask_QueueRetriesFailedTask drives the failure through a
// live worker pool and asserts the task is actually re-attempted rather than
// dropped.
//
// INT-FUP-003 | FR-FUP-002
func TestFR_FUP_002_CoATask_QueueRetriesFailedTask(t *testing.T) {
	pool, client, inspector := itQueue(t)

	secret := []byte("coa-secret")
	port, _ := itStubNAS(t, secret, radius.CodeCoANAK)
	handler := NewCoAHandler(&itCoADB{
		nasIP:     "127.0.0.1",
		sessionID: "sess-retry-001",
		rateLimit: "10M/10M",
	}, secret)
	handler.SetPort(port)

	srv := jobqueue.NewServer(pool, jobqueue.Config{
		Concurrency: 1,
		Queues:      map[string]int{QueueNetCommands: 1},
		// The production schedule starts at 10s, which would make this test
		// wait out a real backoff to observe a retry that is not about
		// timing.
		RetryDelay:   func(int) time.Duration { return 50 * time.Millisecond },
		PollInterval: 50 * time.Millisecond,
	})
	mux := jobqueue.NewServeMux()
	mux.Handle(TaskTypeCoA, handler)
	if err := srv.Start(mux); err != nil {
		t.Fatalf("start worker pool: %v", err)
	}
	defer srv.Shutdown()

	payload, _ := json.Marshal(CoAPayload{SubscriberID: 11, NasIP: "127.0.0.1"})
	info, err := client.Enqueue(
		jobqueue.NewTask(TaskTypeCoA, payload),
		jobqueue.Queue(QueueNetCommands),
		jobqueue.MaxRetry(5),
	)
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}

	deadline := time.Now().Add(20 * time.Second)
	for {
		task, err := inspector.TaskByID(context.Background(), info.ID)
		if err == nil && task != nil && task.RetryCount >= 1 {
			return // the NAK was retried, which is what INT-FUP-003 asserts
		}
		if time.Now().After(deadline) {
			retried := -1
			if err == nil && task != nil {
				retried = task.RetryCount
			}
			t.Fatalf("task was not retried after CoA-NAK (retried=%d, lookup err=%v)", retried, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// ── PoD (session-control disconnect) ────────────────────────────────────────

// TestFR_NET_002_PoDTask_SucceedsOnACK verifies a Disconnect-ACK completes the task
// without error.
//
// FR-NET-002
func TestFR_NET_002_PoDTask_SucceedsOnACK(t *testing.T) {
	secret := []byte("pod-secret")
	port, received := itStubNAS(t, secret, radius.CodeDisconnectACK)

	handler := NewPoDHandler(&itCoADB{
		nasIP:     "127.0.0.1",
		sessionID: "sess-pod-ack-001",
	}, secret)
	handler.SetPort(port)

	beforeACK := itCounterVecValue(t, podAckTotal, "ack")

	payload, _ := json.Marshal(PoDPayload{SubscriberID: 20})
	if err := handler.ProcessTask(context.Background(), jobqueue.NewTask(TaskTypePoD, payload)); err != nil {
		t.Fatalf("Disconnect-ACK must succeed, got: %v", err)
	}
	select {
	case <-received:
	default:
		t.Error("stub NAS received no Disconnect-Request")
	}
	if got := itCounterVecValue(t, podAckTotal, "ack"); got != beforeACK+1 {
		t.Errorf("fup_pod_ack_total{result=ack}: want +1, got %v", got-beforeACK)
	}
}

// TestFR_NET_002_PoDTask_RetriesOnNAK verifies a Disconnect-NAK produces an error so
// Asynq retries, mirroring the CoA-NAK behaviour.
//
// FR-NET-002
func TestFR_NET_002_PoDTask_RetriesOnNAK(t *testing.T) {
	secret := []byte("pod-secret")
	port, _ := itStubNAS(t, secret, radius.CodeDisconnectNAK)

	handler := NewPoDHandler(&itCoADB{
		nasIP:     "127.0.0.1",
		sessionID: "sess-pod-nak-001",
	}, secret)
	handler.SetPort(port)

	beforeNAK := itCounterVecValue(t, podAckTotal, "nak")

	payload, _ := json.Marshal(PoDPayload{SubscriberID: 21})
	err := handler.ProcessTask(context.Background(), jobqueue.NewTask(TaskTypePoD, payload))

	if err == nil {
		t.Fatal("Disconnect-NAK must return an error so Asynq retries the task")
	}
	if got := itCounterVecValue(t, podAckTotal, "nak"); got != beforeNAK+1 {
		t.Errorf("fup_pod_ack_total{result=nak}: want +1, got %v", got-beforeNAK)
	}
}

// TestFR_NET_002_PoDTask_NoLiveSessionIsDone verifies that a subscriber with
// no open session (already disconnected, or the task ran very late) is done:
// there is nothing left to disconnect, which is the outcome wanted.
//
// It used to skip retry, which the queue dead-letters, and the dead-letter
// monitor pages on every dead network command (ErrNoOpenSession).
//
// FR-NET-002
func TestFR_NET_002_PoDTask_NoLiveSessionIsDone(t *testing.T) {
	payload, _ := json.Marshal(PoDPayload{SubscriberID: 22})
	if err := NewPoDHandler(&itNoSessionDB{}, []byte("pod-secret")).
		ProcessTask(context.Background(), jobqueue.NewTask(TaskTypePoD, payload)); err != nil {
		t.Errorf("a disconnect with nobody online: %v, want done", err)
	}
	payload, _ = json.Marshal(CoAPayload{SubscriberID: 22})
	if err := NewCoAHandler(&itNoSessionDB{}, []byte("coa-secret")).
		ProcessTask(context.Background(), jobqueue.NewTask(TaskTypeCoA, payload)); err != nil {
		t.Errorf("a CoA with nobody online: %v, want done", err)
	}
}

// A lookup that fails is not "nobody online": the session may be up, and
// the task is retried like one whose NAS did not answer. It used to skip
// retry on any lookup error, so a database blip dropped a suspension's
// disconnect for good.
//
// FR-NET-002
func TestFR_NET_002_AFailedSessionLookupIsRetried(t *testing.T) {
	payload, _ := json.Marshal(PoDPayload{SubscriberID: 23})
	err := NewPoDHandler(itFailingSessionDB{}, []byte("pod-secret")).
		ProcessTask(context.Background(), jobqueue.NewTask(TaskTypePoD, payload))
	if err == nil || errorIsSkipRetry(err) {
		t.Errorf("a disconnect whose lookup failed: %v, want a retried failure", err)
	}
	payload, _ = json.Marshal(CoAPayload{SubscriberID: 23})
	err = NewCoAHandler(itFailingSessionDB{}, []byte("coa-secret")).
		ProcessTask(context.Background(), jobqueue.NewTask(TaskTypeCoA, payload))
	if err == nil || errorIsSkipRetry(err) {
		t.Errorf("a CoA whose lookup failed: %v, want a retried failure", err)
	}
}

// itNoSessionDB reports every subscriber as having no open session, the way
// db.FUPStore does: wrapping ErrNoOpenSession. (Not internal/db.ErrNotFound:
// this package cannot import internal/db without creating an import cycle,
// since internal/db already depends on this package's CoAQuerier interface.)
type itNoSessionDB struct{}

func (itNoSessionDB) GetSubscriberNASSession(context.Context, int) (string, string, string, int, error) {
	return "", "", "", 0, fmt.Errorf("no active session: %w", ErrNoOpenSession)
}

// itFailingSessionDB cannot read session history at all.
type itFailingSessionDB struct{}

func (itFailingSessionDB) GetSubscriberNASSession(context.Context, int) (string, string, string, int, error) {
	return "", "", "", 0, errors.New("db: connection reset by peer")
}

// ── INT-FUP-004 ─────────────────────────────────────────────────────────────

// TestFR_FUP_003_DeadLetterMonitor_AlertsOnNonZero verifies an archived (dead-lettered)
// task raises the dead_letter_queue_non_empty alert.
//
// INT-FUP-004 | FR-FUP-003
func TestFR_FUP_003_DeadLetterMonitor_AlertsOnNonZero(t *testing.T) {
	pool, client, inspector := itQueue(t)

	payload, _ := json.Marshal(CoAPayload{SubscriberID: 12, NasIP: "10.0.0.9"})
	info, err := client.Enqueue(jobqueue.NewTask(TaskTypeCoA, payload), jobqueue.Queue(QueueNetCommands))
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	itDeadLetter(t, pool, info.ID)

	alerter := &itAlerter{}
	monitor := NewDeadLetterMonitor(inspector, alerter)

	if err := monitor.checkOnce(context.Background()); err != nil {
		t.Fatalf("checkOnce: %v", err)
	}

	if !alerter.WasTriggered("dead_letter_queue_non_empty") {
		t.Error("expected dead_letter_queue_non_empty alert for a dead-lettered task")
	}
}

// TestFR_FUP_003_DeadLetterMonitor_SilentWhenEmpty verifies no alert fires on a clean queue.
//
// INT-FUP-004 (supporting) | FR-FUP-003
func TestFR_FUP_003_DeadLetterMonitor_SilentWhenEmpty(t *testing.T) {
	_, client, inspector := itQueue(t)

	payload, _ := json.Marshal(CoAPayload{SubscriberID: 13, NasIP: "10.0.0.10"})
	if _, err := client.Enqueue(jobqueue.NewTask(TaskTypeCoA, payload), jobqueue.Queue(QueueNetCommands)); err != nil {
		t.Fatalf("enqueue: %v", err)
	}

	alerter := &itAlerter{}
	monitor := NewDeadLetterMonitor(inspector, alerter)

	if err := monitor.checkOnce(context.Background()); err != nil {
		t.Fatalf("checkOnce: %v", err)
	}

	if alerter.WasTriggered("dead_letter_queue_non_empty") {
		t.Error("no alert expected while the queue has no dead-lettered tasks")
	}
}

// TestFR_FUP_003_DeadLetterMonitor_RunAlertsOnTick verifies the polling loop fires the
// alert without needing the caller to drive checkOnce.
//
// INT-FUP-004 (supporting) | FR-FUP-003
func TestFR_FUP_003_DeadLetterMonitor_RunAlertsOnTick(t *testing.T) {
	pool, client, inspector := itQueue(t)

	payload, _ := json.Marshal(CoAPayload{SubscriberID: 14, NasIP: "10.0.0.11"})
	info, err := client.Enqueue(jobqueue.NewTask(TaskTypeCoA, payload), jobqueue.Queue(QueueNetCommands))
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	itDeadLetter(t, pool, info.ID)

	alerter := &itAlerter{}
	monitor := NewDeadLetterMonitor(inspector, alerter)
	monitor.SetInterval(20 * time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go monitor.Run(ctx)

	deadline := time.Now().Add(5 * time.Second)
	for !alerter.WasTriggered("dead_letter_queue_non_empty") {
		if time.Now().After(deadline) {
			t.Fatal("monitor loop did not raise dead_letter_queue_non_empty within 5s")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// ── INT-NOTIF-005 ───────────────────────────────────────────────────────────

// TestFR_FUP_004_FUPWarningTask_DispatchesWhatsApp verifies the warning task handler
// dispatches template TMPL-001 for the subscriber in the payload.
//
// INT-NOTIF-005 | FR-FUP-004
func TestFR_FUP_004_FUPWarningTask_DispatchesWhatsApp(t *testing.T) {
	notifier := &itNotifier{}
	handler := NewWarningHandler(notifier)

	payload, _ := json.Marshal(WarningPayload{SubscriberID: 55, Username: "nearly@isp", PctUsed: 82})
	if err := handler.ProcessTask(context.Background(), jobqueue.NewTask(TaskTypeFUPWarning, payload)); err != nil {
		t.Fatalf("ProcessTask: %v", err)
	}

	calls := notifier.snapshot()
	if len(calls) != 1 {
		t.Fatalf("want 1 notification dispatched, got %d", len(calls))
	}
	if calls[0].TemplateID != TemplateFUPWarning {
		t.Errorf("template_id: want %q, got %q", TemplateFUPWarning, calls[0].TemplateID)
	}
	if calls[0].SubscriberID != 55 {
		t.Errorf("subscriber_id: want 55, got %d", calls[0].SubscriberID)
	}
	if calls[0].TriggerEvent != "fup_warning_80pct" {
		t.Errorf("trigger event: want fup_warning_80pct, got %q", calls[0].TriggerEvent)
	}
}

// TestFR_FUP_004_FUPWarningTask_MalformedPayloadSkipsRetry verifies an undecodable payload
// is not retried, since it can never succeed.
//
// INT-NOTIF-005 (supporting) | FR-FUP-004
func TestFR_FUP_004_FUPWarningTask_MalformedPayloadSkipsRetry(t *testing.T) {
	handler := NewWarningHandler(&itNotifier{})

	err := handler.ProcessTask(context.Background(), jobqueue.NewTask(TaskTypeFUPWarning, []byte("{not json")))
	if err == nil {
		t.Fatal("expected an error for a malformed payload")
	}
	if !errorIsSkipRetry(err) {
		t.Errorf("malformed payload must wrap jobqueue.ErrSkipRetry, got: %v", err)
	}
}

func errorIsSkipRetry(err error) bool {
	for e := err; e != nil; {
		if e == jobqueue.ErrSkipRetry { //nolint:errorlint,err113
			return true
		}
		unwrapper, ok := e.(interface{ Unwrap() []error })
		if ok {
			for _, sub := range unwrapper.Unwrap() {
				if errorIsSkipRetry(sub) {
					return true
				}
			}
			return false
		}
		single, ok := e.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		e = single.Unwrap()
	}
	return false
}

// ── FR-NOTIF-003 / FR-FUP-005: throttle-applied notification ────────────────
//
// Before this existed the breach path set fup_active, sent the CoA that
// actually slowed the line, and told the subscriber nothing. They received
// an 80% warning, then went quiet and got slower — which is the call the
// support desk then takes. TMPL-002 ("fup_throttled") had been sitting in
// internal/notifications' template map the whole time with nothing sending
// it.

func TestFR_NOTIF_003_FUPScanner_NotifiesOnThrottleApplied(t *testing.T) {
	_, client, inspector := itQueue(t)

	const threshold = int64(1_771_674_009_600)
	db := &itFUPDB{
		changes: []ThrottleChange{{
			SubscriberID:    42,
			Username:        "heavy@isp",
			NasIP:           "10.10.0.1",
			TargetThreshold: threshold,
			BytesUsed:       threshold + 1,
			TargetRate:      "10M/10M",
		}},
	}

	scanner := NewScanner(db, client)
	if err := scanner.scan(context.Background()); err != nil {
		t.Fatalf("scan: %v", err)
	}

	pending := itPendingTasks(t, inspector, QueueNotifications)
	if len(pending) != 1 {
		t.Fatalf("%s queue: want 1 task, got %d", QueueNotifications, len(pending))
	}
	if pending[0].Type != TaskTypeFUPThrottled {
		t.Fatalf("task type: want %q, got %q", TaskTypeFUPThrottled, pending[0].Type)
	}

	var payload ThrottledPayload
	if err := json.Unmarshal(pending[0].Payload, &payload); err != nil {
		t.Fatalf("unmarshal throttled payload: %v", err)
	}
	if payload.SubscriberID != 42 || payload.Username != "heavy@isp" {
		t.Errorf("payload identifies the wrong subscriber: %+v", payload)
	}
	// FR-FUP-005 wants the subscriber told what actually happened, and a
	// speed they cannot see is the difference between a useful message and
	// one that generates a support call.
	if payload.ThrottleSpeed != "10M/10M" {
		t.Errorf("throttle_speed: want 10M/10M, got %q", payload.ThrottleSpeed)
	}
}

// The notification must not fire again on the next 10-second pass, nor for
// a subscriber who was already throttled before this scan.
func TestFR_NOTIF_003_ThrottleNotificationIsOncePerQuotaCycle(t *testing.T) {
	_, client, inspector := itQueue(t)

	const threshold = int64(500)
	db := &itFUPDB{
		changes: []ThrottleChange{{
			SubscriberID: 7, Username: "sub7", NasIP: "10.0.0.1",
			TargetThreshold: threshold, BytesUsed: threshold + 1, TargetRate: "5M/5M",
		}},
	}
	scanner := NewScanner(db, client)

	if err := scanner.scan(context.Background()); err != nil {
		t.Fatalf("first scan: %v", err)
	}
	// The real scanner would see the rate already applied on the second
	// pass and return nothing, but the task ID is the guarantee that holds
	// even if it does not — a scan racing SetFUPAppliedRate must still not
	// double-notify.
	if err := scanner.scan(context.Background()); err != nil {
		t.Fatalf("second scan: %v", err)
	}

	pending := itPendingTasks(t, inspector, QueueNotifications)
	if len(pending) != 1 {
		t.Fatalf("want exactly 1 notification across two scans, got %d", len(pending))
	}
}

func TestFR_NOTIF_003_ThrottledTaskIDIsPerQuotaCycle(t *testing.T) {
	if a, b := ThrottledTaskID(1, 100), ThrottledTaskID(2, 100); a == b {
		t.Errorf("different subscribers must get different task IDs, both %q", a)
	}
	if a, b := ThrottledTaskID(1, 100), ThrottledTaskID(1, 200); a == b {
		t.Errorf("different quota cycles must get different task IDs, both %q", a)
	}
	// Must not collide with the 80% warning for the same cycle, or one
	// would suppress the other.
	if a, b := ThrottledTaskID(1, 100), WarningTaskID(1, 100); a == b {
		t.Errorf("throttle and warning task IDs collide, both %q", a)
	}
}

func TestFR_FUP_005_ThrottledHandler_SendsTemplateWithSpeed(t *testing.T) {
	n := &itNotifier{}
	h := NewThrottledHandler(n)

	payload, err := json.Marshal(ThrottledPayload{
		SubscriberID: 9, Username: "sub9", ThrottleSpeed: "10M/10M",
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := h.ProcessTask(context.Background(), jobqueue.NewTask(TaskTypeFUPThrottled, payload)); err != nil {
		t.Fatalf("ProcessTask: %v", err)
	}

	calls := n.snapshot()
	if len(calls) != 1 {
		t.Fatalf("want 1 notify call, got %d", len(calls))
	}
	if calls[0].TemplateID != TemplateFUPThrottled {
		t.Errorf("template: want %q, got %q", TemplateFUPThrottled, calls[0].TemplateID)
	}
	if len(calls[0].Vars) < 2 || calls[0].Vars[1] != "10M/10M" {
		t.Errorf("vars must carry the applied speed, got %v", calls[0].Vars)
	}
}

// A plan with no throttle string still slowed the subscriber down, so it
// still notifies — but must not print an empty speed at them.
func TestFR_FUP_005_ThrottledHandler_HandlesPlanWithNoThrottleString(t *testing.T) {
	n := &itNotifier{}
	h := NewThrottledHandler(n)

	payload, err := json.Marshal(ThrottledPayload{SubscriberID: 9, Username: "sub9"})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := h.ProcessTask(context.Background(), jobqueue.NewTask(TaskTypeFUPThrottled, payload)); err != nil {
		t.Fatalf("ProcessTask: %v", err)
	}

	calls := n.snapshot()
	if len(calls) != 1 {
		t.Fatalf("want 1 notify call, got %d", len(calls))
	}
	if len(calls[0].Vars) < 2 || calls[0].Vars[1] == "" {
		t.Errorf("an absent throttle string must still render as something readable, got %v", calls[0].Vars)
	}
}

// A release must not announce a throttle — FR-CAT-003.
//
// A top-up lifts the throttle, and the scanner's CoA restores the
// subscriber's speed. Telling them at that moment that their speed was
// reduced would be worse than saying nothing: they have just paid to undo
// exactly that, and the message would read as the payment having failed.
// Restoration is announced by the purchase path, which knows what was
// bought; the scanner only announces the throttling direction.
func TestFR_CAT_003_AReleaseDoesNotAnnounceAThrottle(t *testing.T) {
	_, client, inspector := itQueue(t)

	db := &itFUPDB{
		changes: []ThrottleChange{{
			SubscriberID: 9, Username: "toppedup@isp", NasIP: "10.0.0.9",
			BytesUsed: 600 << 30, ToppedUpBytes: 100 << 30,
			AppliedRate: "10M/10M",
			// Empty target: back to plan speed.
			TargetRate: "",
		}},
	}
	scanner := NewScanner(db, client)
	if err := scanner.scan(context.Background()); err != nil {
		t.Fatalf("scan: %v", err)
	}

	// The CoA still goes out — that is what actually restores the speed.
	if pending := itPendingTasks(t, inspector, QueueNetCommands); len(pending) != 1 {
		t.Errorf("a release queued %d CoA tasks, want 1", len(pending))
	}
	// But no throttle notification.
	for _, task := range itPendingTasks(t, inspector, QueueNotifications) {
		if task.Type == TaskTypeFUPThrottled {
			t.Error("lifting a throttle announced that the subscriber had been throttled")
		}
	}

	// And the release is recorded as the subscriber being back at plan
	// speed, not as some rate.
	db.mu.Lock()
	rate, ok := db.appliedRates[9]
	db.mu.Unlock()
	if !ok {
		t.Fatal("the release was not recorded at all")
	}
	if rate != "" {
		t.Errorf("the release recorded the rate %q, want it cleared", rate)
	}
}

// Moving to a harder tier must still announce, with the new speed — the
// subscriber's experience changed and the support desk needs the trail.
func TestFR_CAT_003_TighteningATierAnnouncesTheNewSpeed(t *testing.T) {
	_, client, inspector := itQueue(t)

	db := &itFUPDB{
		changes: []ThrottleChange{{
			SubscriberID: 11, Username: "heavier@isp", NasIP: "10.0.0.11",
			BytesUsed: 1100 << 30, TargetThreshold: 1000 << 30,
			AppliedRate: "10M/10M", TargetRate: "2M/2M",
		}},
	}
	scanner := NewScanner(db, client)
	if err := scanner.scan(context.Background()); err != nil {
		t.Fatalf("scan: %v", err)
	}

	pending := itPendingTasks(t, inspector, QueueNotifications)
	if len(pending) != 1 || pending[0].Type != TaskTypeFUPThrottled {
		t.Fatalf("tightening queued %+v, want one throttle notification", pending)
	}
	var payload ThrottledPayload
	if err := json.Unmarshal(pending[0].Payload, &payload); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	// The harder tier's rate, not the one they were already on — otherwise
	// the message tells them nothing changed.
	if payload.ThrottleSpeed != "2M/2M" {
		t.Errorf("throttle_speed %q, want the harder tier 2M/2M", payload.ThrottleSpeed)
	}
}
