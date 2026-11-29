package controller

import (
	"context"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	chroniclev1alpha1 "github.com/Thinnesen/chronicle/api/v1alpha1"
	"github.com/Thinnesen/chronicle/internal/archive"
	"github.com/Thinnesen/chronicle/internal/engine"
)

// TestObserveTasksOnlyWhenNeeded checks that a run without an open task node does not read the queue. So an outage of
// the database does not stop the runs without task workers.
func TestObserveTasksOnlyWhenNeeded(t *testing.T) {
	r := &WorkflowReconciler{Tasks: &downQueue{down: true}}
	run := func(nodes map[string]chroniclev1alpha1.NodeStatus) *chroniclev1alpha1.Workflow {
		return &chroniclev1alpha1.Workflow{Status: chroniclev1alpha1.WorkflowStatus{Nodes: nodes}}
	}
	end := run(nil).CreationTimestamp
	if _, err := r.observeTasks(context.Background(), run(map[string]chroniclev1alpha1.NodeStatus{
		"p": {Type: chroniclev1alpha1.NodePod},
		"t": {Type: chroniclev1alpha1.NodeTask, FinishedAt: &end},
	})); err != nil {
		t.Errorf("a run without an open task node read the queue: %v", err)
	}
	if _, err := r.observeTasks(context.Background(), run(map[string]chroniclev1alpha1.NodeStatus{
		"t": {Type: chroniclev1alpha1.NodeTask},
	})); err == nil {
		t.Error("a run with an open task node must read the queue")
	}
}

// TestObserveTasksClockSkew checks that the heartbeat timeout does not depend on the clock difference between the
// database and the controller.
func TestObserveTasksClockSkew(t *testing.T) {
	tests := []struct {
		name     string
		skew     time.Duration // The database clock minus the controller clock.
		age      time.Duration // The age of the last heartbeat in the database clock.
		wantFail bool
	}{
		{"database ahead, recent heartbeat", 2 * time.Minute, 5 * time.Second, false},
		{"database behind, recent heartbeat", -2 * time.Minute, 5 * time.Second, false},
		{"database ahead, old heartbeat", 2 * time.Minute, 90 * time.Second, true},
		{"database behind, old heartbeat", -2 * time.Minute, 90 * time.Second, true},
	}
	var spec chroniclev1alpha1.WorkflowTemplateSpec
	if err := yaml.UnmarshalStrict([]byte("entrypoint: t\ntemplates:\n- {name: t, task: {name: x, heartbeatTimeout: 1m}}"), &spec); err != nil {
		t.Fatal(err)
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := engine.Input{Name: "wf", Namespace: "ns", UID: "uid", Spec: &spec, Pods: map[string]engine.PodResult{},
				TasksEnabled: true, Now: metav1.Now()}
			first := engine.Run(in)
			var id string
			for _, a := range first.Actions {
				if e, ok := a.(engine.EnqueueTask); ok {
					id = e.TaskID
				}
			}
			dbNow := time.Now().Add(tt.skew)
			beat, started := dbNow.Add(-tt.age), dbNow.Add(-10*time.Minute)
			r := &WorkflowReconciler{Tasks: &fakeQueue{dbNow: dbNow, tasks: []archive.Task{{ID: id,
				State: archive.TaskRunning, CreatedAt: started, StartedAt: &started, HeartbeatAt: &beat}}}}
			tasks, err := r.observeTasks(context.Background(), &chroniclev1alpha1.Workflow{Status: first.Status})
			if err != nil {
				t.Fatal(err)
			}
			in.Status, in.Tasks, in.Now = first.Status, tasks, metav1.Now()
			if got := engine.Run(in).Status.Phase == chroniclev1alpha1.WorkflowFailed; got != tt.wantFail {
				t.Errorf("failed = %v, want %v", got, tt.wantFail)
			}
		})
	}
}
