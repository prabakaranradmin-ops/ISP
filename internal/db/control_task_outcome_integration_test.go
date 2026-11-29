//go:build integration

package db_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/maaransoft/isp-bss-oss/internal/fup"
	"github.com/maaransoft/isp-bss-oss/internal/jobqueue"
)

// A disconnect or CoA that finds the subscriber offline has nothing to do,
// and is done — FR-NET-002, FR-FUP-003.
//
// It used to end as a dead letter: the handlers returned jobqueue.ErrSkipRetry
// so it would not be retried, and the queue dead-letters a task that skips
// retry. The dead-letter monitor pages on any dead network command. The
// dunning scanner queues a disconnect for every subscriber it hard-suspends,
// online or not, so suspending one who was offline paged the operator, for a
// disconnect that had nothing to disconnect. Run here through the real queue,
// the real handlers and the real session store.
func TestFR_NET_002_AControlForAnOfflineSubscriberIsDoneNotDeadLettered(t *testing.T) {
	ctx := context.Background()
	d, pool := newTestDB(t)
	seedPlan(ctx, t, pool, 1, "Home 50", "50M/50M", 0, "", "500.00")
	seedSubscriber(ctx, t, pool, 1, seedOpts{Username: "offline", MobileNumber: "+919820000701"})

	secret := []byte("control-secret")
	mux := jobqueue.NewServeMux()
	mux.Handle(fup.TaskTypePoD, fup.NewPoDHandler(d.FUP(), secret))
	mux.Handle(fup.TaskTypeCoA, fup.NewCoAHandler(d.FUP(), secret))
	srv := jobqueue.NewServer(pool, jobqueue.Config{
		Concurrency:  1,
		Queues:       map[string]int{fup.QueueNetCommands: 1},
		PollInterval: 50 * time.Millisecond,
		RetryDelay:   func(int) time.Duration { return 10 * time.Millisecond },
	})
	if err := srv.Start(mux); err != nil {
		t.Fatalf("start the queue: %v", err)
	}
	t.Cleanup(srv.Shutdown)

	client := jobqueue.NewClient(pool)
	var ids []int64
	for typ, payload := range map[string]any{
		fup.TaskTypePoD: fup.PoDPayload{SubscriberID: 1, Username: "offline"},
		fup.TaskTypeCoA: fup.CoAPayload{SubscriberID: 1},
	} {
		raw, _ := json.Marshal(payload)
		// Retained as production's are, so a completed task leaves its row.
		info, err := client.Enqueue(jobqueue.NewTask(typ, raw,
			jobqueue.Queue(fup.QueueNetCommands), jobqueue.MaxRetry(5), jobqueue.Retention(time.Hour)))
		if err != nil {
			t.Fatalf("enqueue %s: %v", typ, err)
		}
		ids = append(ids, info.ID)
	}

	deadline := time.Now().Add(15 * time.Second)
	for {
		var settled int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM jobqueue_tasks
		                               WHERE id = ANY($1) AND status IN ('completed','dead')`, ids).Scan(&settled); err != nil {
			t.Fatal(err)
		}
		if settled == len(ids) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("only %d of %d tasks settled", settled, len(ids))
		}
		time.Sleep(20 * time.Millisecond)
	}

	// These tasks only: DeadCount, which the monitor reads, counts the
	// whole queue.
	var dead int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM jobqueue_tasks
	                               WHERE id = ANY($1) AND status = 'dead'`, ids).Scan(&dead); err != nil {
		t.Fatal(err)
	}
	if dead != 0 {
		t.Errorf("%d dead network commands for a subscriber who was simply offline; "+
			"the dead-letter monitor pages on each", dead)
	}
}
