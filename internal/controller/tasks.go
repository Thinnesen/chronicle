package controller

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/event"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	chroniclev1alpha1 "github.com/Thinnesen/chronicle/api/v1alpha1"
	"github.com/Thinnesen/chronicle/internal/archive"
	"github.com/Thinnesen/chronicle/internal/engine"
)

// TaskQueue holds the tasks of the task templates. The archive database implements it.
type TaskQueue interface {
	Enqueue(ctx context.Context, tasks ...archive.NewTask) error
	Cancel(ctx context.Context, id, reason string) error
	ForWorkflow(ctx context.Context, workflowUID string) ([]archive.Task, time.Time, error)
	CancelRun(ctx context.Context, workflowUID, reason string) error
}

// TaskEvents tells when a task of a run has a result, so that the run goes on at once. The archive database
// implements it. The check of open tasks every taskPollInterval stays as a fallback for lost notifications.
type TaskEvents interface {
	ListenTaskDone(ctx context.Context, fn func(namespace, workflow string)) error
}

// wakeRun queues a run for a reconcile.
func (r *WorkflowReconciler) wakeRun(namespace, name string) {
	wf := &chroniclev1alpha1.Workflow{Namespace: namespace, Name: name}
	select {
	case r.wake <- event.GenericEvent{Object: wf}:
	default: // The queue is full. The poll of the task wakes the run later.
	}
}

// observeTasks returns the state of the tasks of a workflow by task ID.
func (r *WorkflowReconciler) observeTasks(ctx context.Context, wf *chroniclev1alpha1.Workflow) (map[string]engine.TaskResult, error) {
	// Only an open task node needs the queue. So an outage of its database stops only the runs with task workers.
	if r.Tasks == nil || !slices.ContainsFunc(slices.Collect(maps.Values(wf.Status.Nodes)), openTask) {
		return nil, nil
	}
	list, dbNow, err := r.Tasks.ForWorkflow(ctx, string(wf.UID))
	if err != nil {
		return nil, queueDownError{err}
	}
	// The database clock writes the task times. The shift puts them into the controller clock, so that the
	// timeouts do not depend on the clock difference between the two hosts.
	shift := time.Since(dbNow)
	out := make(map[string]engine.TaskResult, len(list))
	for _, t := range list {
		out[t.ID] = taskResult(t, shift)
	}
	return out, nil
}

func openTask(n chroniclev1alpha1.NodeStatus) bool {
	return n.Type == chroniclev1alpha1.NodeTask && n.FinishedAt == nil
}

func taskResult(t archive.Task, shift time.Duration) engine.TaskResult {
	r := engine.TaskResult{Message: t.Message, Output: t.Output, EnqueuedAt: metav1.NewTime(t.CreatedAt.Add(shift)),
		StartedAt: metaTime(t.StartedAt, shift), HeartbeatAt: metaTime(t.HeartbeatAt, shift), FinishedAt: metaTime(t.FinishedAt, shift)}
	switch t.State {
	case archive.TaskPending:
		r.Phase = chroniclev1alpha1.NodePending
	case archive.TaskRunning:
		r.Phase = chroniclev1alpha1.NodeRunning
	case archive.TaskSucceeded:
		r.Phase = chroniclev1alpha1.NodeSucceeded
	case archive.TaskError:
		r.Phase = chroniclev1alpha1.NodeError
	default:
		// failed, and cancelled: the engine cancels a task only after it failed the node.
		r.Phase = chroniclev1alpha1.NodeFailed
	}
	return r
}

// splitEnqueues separates the task enqueues from the other actions.
func splitEnqueues(actions []engine.Action) (rest []engine.Action, tasks []engine.EnqueueTask) {
	for _, a := range actions {
		if t, ok := a.(engine.EnqueueTask); ok {
			tasks = append(tasks, t)
		} else {
			rest = append(rest, a)
		}
	}
	return rest, tasks
}

// enqueueTasks puts the tasks into the queue in one call. When the queue does not answer, it returns a problem for each
// node, so that the nodes show the wait.
func (r *WorkflowReconciler) enqueueTasks(ctx context.Context, wf *chroniclev1alpha1.Workflow, tasks []engine.EnqueueTask) []nodeProblem {
	if r.Tasks == nil || len(tasks) == 0 {
		return nil
	}
	add := make([]archive.NewTask, len(tasks))
	for i, a := range tasks {
		add[i] = archive.NewTask{
			ID: a.TaskID, Namespace: wf.Namespace, WorkflowUID: string(wf.UID), Workflow: wf.Name,
			NodeID: a.NodeID, NodeName: a.NodeName, IdempotencyKey: a.IdempotencyKey, Queue: a.Queue, Name: a.Name, Input: a.Input,
			Traceparent: r.traceparent(wf, a.NodeID),
		}
	}
	if err := r.Tasks.Enqueue(ctx, add...); err != nil {
		logf.FromContext(ctx).Error(err, "Failed to put the tasks into the queue", "tasks", len(tasks))
		problems := make([]nodeProblem, len(tasks))
		for i, a := range tasks {
			problems[i] = nodeProblem{nodeID: a.NodeID, err: errQueueDown}
		}
		return problems
	}
	for _, a := range tasks {
		countAction(a)
	}
	return nil
}

// cancelTask cancels a task in the queue.
func (r *WorkflowReconciler) cancelTask(ctx context.Context, a engine.CancelTask) error {
	if r.Tasks == nil {
		return nil
	}
	if err := r.Tasks.Cancel(ctx, a.TaskID, a.Reason); err != nil {
		return fmt.Errorf("cancel the task %s: %w", a.TaskID, err)
	}
	return nil
}

func metaTime(t *time.Time, shift time.Duration) *metav1.Time {
	if t == nil {
		return nil
	}
	m := metav1.NewTime(t.Add(shift))
	return &m
}
