package controller

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"golang.org/x/time/rate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	chroniclev1alpha1 "github.com/Thinnesen/chronicle/api/v1alpha1"
	"github.com/Thinnesen/chronicle/internal/engine"
)

func TestLimitCreates(t *testing.T) {
	pods := func(n int) []engine.Action {
		out := make([]engine.Action, n)
		for i := range out {
			out[i] = engine.CreatePod{NodeID: fmt.Sprint(i)}
		}
		return out
	}
	mixed := append(pods(maxCreates-1), engine.DeletePod{PodName: "old"}, engine.EnqueueTask{TaskID: "t"},
		engine.CreateWorkflow{Name: "child"}, engine.CancelTask{TaskID: "c"})
	tests := []struct {
		name    string
		actions []engine.Action
		limiter *rate.Limiter
		want    []engine.Action
		wait    time.Duration
	}{
		{"few creates", pods(3), nil, pods(3), 0},
		{"first creates of a large fan-out", pods(maxCreates + 5), nil, pods(maxCreates), nextBatch},
		{"other actions always", mixed, nil, append(pods(maxCreates-1), engine.DeletePod{PodName: "old"},
			engine.EnqueueTask{TaskID: "t"}, engine.CancelTask{TaskID: "c"}), nextBatch},
		{"rate limit", pods(5), rate.NewLimiter(0.5, 2), pods(2), 2 * time.Second},
		{"tasks pass a rate limit of Pods", []engine.Action{engine.CreatePod{}, engine.CreatePod{}, engine.EnqueueTask{}},
			rate.NewLimiter(20, 1), []engine.Action{engine.CreatePod{}, engine.EnqueueTask{}}, nextBatch},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, wait := limitCreates(tt.actions, tt.limiter)
			if !reflect.DeepEqual(got, tt.want) || wait != tt.wait {
				t.Errorf("limitCreates() = %d actions, wait %s; want %d, wait %s", len(got), wait, len(tt.want), tt.wait)
			}
		})
	}
}

var _ = Describe("a large fan-out", func() {
	ctx := context.Background()

	It("saves the status after each batch of creates, and creates the first items first", func() {
		key := newWorkflow(ctx, `
entrypoint: main
templates:
- name: main
  steps:
  - - {name: many, template: c, withSequence: {count: 1000}}
- name: c
  container: {image: alpine, command: ["true"]}
`)
		r := testReconciler()
		for batch := 1; batch <= 2; batch++ {
			res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.RequeueAfter).To(Equal(nextBatch))
			wf := &chroniclev1alpha1.Workflow{}
			Expect(k8sClient.Get(ctx, key, wf)).To(Succeed())
			Expect(wf.Status.Phase).To(Equal(chroniclev1alpha1.WorkflowRunning))
			Expect(len(wf.Status.Nodes)).To(BeNumerically(">", 1000))
			pods := podsOf(ctx, wf)
			items := make([]string, 0, len(pods))
			for _, p := range pods {
				items = append(items, p.Annotations[AnnotationNode])
			}
			Expect(items).To(HaveLen(batch * maxCreates))
			Expect(items).To(ContainElements(wf.Name+"[0].many(0:0)", fmt.Sprintf("%s[0].many(%d:%d)", wf.Name, batch*maxCreates-1, batch*maxCreates-1)))
		}
	})
})
