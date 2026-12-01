package archive

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func newTask(i int) NewTask {
	return NewTask{
		ID: fmt.Sprintf("u1/n%d", i), Namespace: "team-a", WorkflowUID: "11111111-0000-0000-0000-000000000001", Workflow: "wf",
		NodeID: fmt.Sprintf("n%d", i), NodeName: fmt.Sprintf("wf.t%d", i), IdempotencyKey: fmt.Sprintf("u1/wf.t%d", i),
		Queue: "default", Name: "greet", Input: `{"who":"world"}`, Traceparent: fmt.Sprintf("00-%032d-%016d-01", 1, i),
	}
}

// TestTaskQueue covers the delivery rules. Each task has one worker. A lease covers heartbeats and results. A cancelled
// task takes no result.
func TestTaskQueue(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	for i := range 3 {
		if err := s.Enqueue(ctx, newTask(i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Enqueue(ctx, newTask(0)); err != nil {
		t.Fatalf("a second enqueue must do nothing: %v", err)
	}

	// Four workers poll at the same time: each of the three tasks goes to exactly one of them.
	type taken struct{ id, lease string }
	var mu sync.Mutex
	var got []taken
	var wg sync.WaitGroup
	for w := range 4 {
		wg.Go(func() {
			task, lease, err := s.Poll(ctx, "team-a", "default", []string{"greet"}, fmt.Sprintf("w%d", w))
			if err != nil {
				t.Error(err)
			}
			if task != nil {
				if task.Traceparent != fmt.Sprintf("00-%032d-%016d-01", 1, task.NodeID[1]-'0') {
					t.Errorf("traceparent of %s = %q", task.ID, task.Traceparent)
				}
				mu.Lock()
				got = append(got, taken{task.ID, lease})
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if len(got) != 3 || got[0].id == got[1].id || got[1].id == got[2].id || got[0].id == got[2].id {
		t.Fatalf("taken = %+v", got)
	}
	if task, _, _ := s.Poll(ctx, "team-b", "default", []string{"greet"}, "w9"); task != nil {
		t.Fatalf("a worker of another namespace got %s", task.ID)
	}

	a, b, c := got[0], got[1], got[2]
	if err := s.Complete(ctx, "team-a", a.id, "wrong", `{}`, "", false); !errors.Is(err, ErrLeaseLost) {
		t.Errorf("a result with the wrong lease: %v", err)
	}
	if cancelled, err := s.Heartbeat(ctx, "team-a", a.id, a.lease); err != nil || cancelled {
		t.Errorf("heartbeat: %v %v", cancelled, err)
	}
	if err := s.Complete(ctx, "team-a", a.id, a.lease, `{"greeting":"hi"}`, "", false); err != nil {
		t.Fatal(err)
	}
	if err := s.Complete(ctx, "team-a", a.id, a.lease, `{}`, "", false); !errors.Is(err, ErrLeaseLost) {
		t.Errorf("a second result: %v", err)
	}

	if err := s.Cancel(ctx, b.id, "the workflow was stopped"); err != nil {
		t.Fatal(err)
	}
	if cancelled, err := s.Heartbeat(ctx, "team-a", b.id, b.lease); err != nil || !cancelled {
		t.Errorf("heartbeat after cancel: %v %v", cancelled, err)
	}
	if err := s.Complete(ctx, "team-a", b.id, b.lease, `{}`, "", false); !errors.Is(err, ErrLeaseLost) {
		t.Errorf("a result after cancel: %v", err)
	}
	if err := s.Complete(ctx, "team-a", c.id, c.lease, "", "timeout of the mail server", true); err != nil {
		t.Fatal(err)
	}

	checkList(t, s, []string{TaskFailed, TaskCancelled}, 2)
	checkList(t, s, nil, 3) // The API gives nil for "all states".
	tasks, _, err := s.ForWorkflow(ctx, "11111111-0000-0000-0000-000000000001")
	if err != nil || len(tasks) != 3 {
		t.Fatalf("tasks: %v %d", err, len(tasks))
	}
	states := map[string]string{}
	for _, task := range tasks {
		states[task.ID] = task.State + " " + task.Output
	}
	want := map[string]string{a.id: TaskSucceeded + ` {"greeting": "hi"}`, b.id: TaskCancelled + " ", c.id: TaskFailed + " "}
	for id, w := range want {
		if states[id] != w {
			t.Errorf("task %s = %q, want %q", id, states[id], w)
		}
	}
}

func checkList(t *testing.T, s *Store, states []string, want int) {
	t.Helper()
	if tasks, err := s.ListTasks(context.Background(), "team-a", states, 10); err != nil || len(tasks) != want {
		t.Errorf("list the tasks in %v: %v, %d tasks, want %d", states, err, len(tasks), want)
	}
}

// TestPollNames covers a poll for more than one name. The worker gets the oldest task of all its names.
func TestPollNames(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	for i, name := range []string{"greet", "wave", "greet"} {
		task := newTask(i)
		task.Name = name
		if err := s.Enqueue(ctx, task); err != nil {
			t.Fatal(err)
		}
	}
	var got []string
	for range 4 {
		task, _, err := s.Poll(ctx, "team-a", "default", []string{"idle", "wave", "greet"}, "w1")
		if err != nil {
			t.Fatal(err)
		}
		if task != nil {
			got = append(got, task.ID)
		}
	}
	if want := []string{"u1/n0", "u1/n1", "u1/n2"}; !slices.Equal(got, want) {
		t.Fatalf("taken = %v, want %v", got, want)
	}
}

// TestOpenRuns lists each run with a pending or a running task one time, and CancelRun cancels only the open tasks
// of one run.
func TestOpenRuns(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	other := newTask(9)
	other.ID, other.WorkflowUID, other.Workflow, other.Queue = "u2/n9", "22222222-0000-0000-0000-000000000002", "wf2", "other"
	for _, task := range []NewTask{newTask(0), newTask(1), newTask(2), other} {
		if err := s.Enqueue(ctx, task); err != nil {
			t.Fatal(err)
		}
	}
	task, lease, err := s.Poll(ctx, "team-a", "default", []string{"greet"}, "w1")
	if err != nil || task == nil {
		t.Fatalf("poll: %v %v", task, err)
	}
	if err := s.Complete(ctx, "team-a", task.ID, lease, `{}`, "", false); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Poll(ctx, "team-a", "default", []string{"greet"}, "w1"); err != nil {
		t.Fatal(err)
	}
	runs, err := s.OpenRuns(ctx)
	if err != nil || len(runs) != 2 {
		t.Fatalf("open runs: %v %+v", err, runs)
	}

	if err := s.CancelRun(ctx, newTask(0).WorkflowUID, "the run was deleted"); err != nil {
		t.Fatal(err)
	}
	runs, err = s.OpenRuns(ctx)
	if err != nil || len(runs) != 1 || runs[0] != (OpenRun{"team-a", "wf2", other.WorkflowUID}) {
		t.Fatalf("open runs after the cancel: %v %+v", err, runs)
	}
	tasks, _, err := s.ForWorkflow(ctx, newTask(0).WorkflowUID)
	if err != nil {
		t.Fatal(err)
	}
	states := map[string]int{}
	for _, task := range tasks {
		states[task.State]++
	}
	if states[TaskSucceeded] != 1 || states[TaskCancelled] != 2 {
		t.Errorf("states = %v", states)
	}
}

// TestCompleteKinds covers the kinds of results: a final failure is an Error, and a result must be JSON.
func TestCompleteKinds(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	if err := s.Enqueue(ctx, newTask(0)); err != nil {
		t.Fatal(err)
	}
	task, lease, err := s.Poll(ctx, "team-a", "default", []string{"greet"}, "w1")
	if err != nil || task == nil {
		t.Fatalf("poll: %v %v", task, err)
	}
	if err := s.Complete(ctx, "team-a", task.ID, lease, "not json", "", false); err == nil || !strings.Contains(err.Error(), "not JSON") {
		t.Errorf("a result that is not JSON: %v", err)
	}
	if err := s.Complete(ctx, "team-a", task.ID, lease, "", "the address is invalid", false); err != nil {
		t.Fatal(err)
	}
	tasks, dbNow, err := s.ForWorkflow(ctx, task.WorkflowUID)
	if err != nil || len(tasks) != 1 || tasks[0].State != TaskError || tasks[0].Message != "the address is invalid" {
		t.Fatalf("tasks = %+v, %v", tasks, err)
	}
	// The controller measures the task times from the database time of the read.
	if dbNow.Before(*tasks[0].FinishedAt) || dbNow.Sub(tasks[0].CreatedAt) > time.Minute {
		t.Errorf("database time %v, task created %v and finished %v", dbNow, tasks[0].CreatedAt, *tasks[0].FinishedAt)
	}
}

// TestTaskNotifications covers the wake-ups: an enqueue notifies each of its queues once, a result notifies its
// workflow, and a second enqueue of the same tasks notifies nobody.
func TestTaskNotifications(t *testing.T) {
	s := openTest(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	got := make(chan string, 8)
	go func() {
		_ = s.ListenTaskQueued(ctx, func(ns, queue string) { got <- "queued " + ns + "/" + queue })
	}()
	go func() {
		_ = s.ListenTaskDone(ctx, func(ns, wf string) { got <- "done " + ns + "/" + wf })
	}()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		var n int
		if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE query LIKE 'LISTEN chronicle_task_%'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d of 2 listeners after 5 s", n)
		}
	}
	other := newTask(2)
	other.Queue = "other"
	for range 2 {
		if err := s.Enqueue(ctx, newTask(0), newTask(1), other); err != nil {
			t.Fatal(err)
		}
	}
	task, lease, err := s.Poll(ctx, "team-a", "default", []string{"greet"}, "w1")
	if err != nil || task == nil {
		t.Fatalf("poll: %v %v", task, err)
	}
	if err := s.Complete(ctx, "team-a", task.ID, lease, `{}`, "", false); err != nil {
		t.Fatal(err)
	}
	// The two listeners use separate connections, so the order of their notifications is not fixed.
	var msgs []string
	for range 3 {
		select {
		case msg := <-got:
			msgs = append(msgs, msg)
		case <-time.After(5 * time.Second):
			t.Fatalf("notifications %q, want 3", msgs)
		}
	}
	slices.Sort(msgs)
	select {
	case msg := <-got:
		msgs = append(msgs, msg)
	case <-time.After(200 * time.Millisecond):
	}
	if want := []string{"done team-a/wf", "queued team-a/default", "queued team-a/other"}; !slices.Equal(msgs, want) {
		t.Errorf("notifications %q, want %q", msgs, want)
	}
}

// TestEnqueueBatch covers an enqueue of many tasks: one row for each ID, and the workers take them in the given order.
func TestEnqueueBatch(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	if err := s.Enqueue(ctx, newTask(4), newTask(3), newTask(2), newTask(3), newTask(1), newTask(0)); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for {
		task, _, err := s.Poll(ctx, "team-a", "default", []string{"greet"}, "w1")
		if err != nil {
			t.Fatal(err)
		}
		if task == nil {
			break
		}
		ids = append(ids, task.NodeID)
	}
	if want := []string{"n4", "n3", "n2", "n1", "n0"}; !slices.Equal(ids, want) {
		t.Errorf("polled %q, want %q", ids, want)
	}
}
