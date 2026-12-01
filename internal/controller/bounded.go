package controller

import (
	"time"

	"golang.org/x/time/rate"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/Thinnesen/chronicle/internal/engine"
)

// maxCreates is the largest number of creates (Pods, tasks and child runs) that one reconcile applies. The status of a
// large fan-out is then saved after each batch. The engine asks again for the other creates in the next reconcile,
// because their objects do not exist yet.
const maxCreates = 100

// nextBatch is the wait before the reconcile that applies the next batch of creates.
const nextBatch = 100 * time.Millisecond

// limitCreates keeps all actions except the creates after the first maxCreates, in the order of the engine. A Pod
// create also needs a token of the limiter, if there is one. After the first refused token, no later Pod is created.
// It returns the wait before the next batch, or 0 when it kept all actions.
func limitCreates(actions []engine.Action, limiter *rate.Limiter) ([]engine.Action, time.Duration) {
	kept := make([]engine.Action, 0, len(actions))
	creates := 0
	full, throttled := false, false
	for _, a := range actions {
		switch a.(type) {
		case engine.CreatePod, engine.EnqueueTask, engine.CreateWorkflow:
		default:
			kept = append(kept, a)
			continue
		}
		if creates == maxCreates {
			full = true
			continue
		}
		if _, pod := a.(engine.CreatePod); pod && (throttled || (limiter != nil && !limiter.Allow())) {
			throttled = true
			continue
		}
		creates++
		kept = append(kept, a)
	}
	switch {
	case full:
		return kept, nextBatch
	case throttled:
		// The limiter has a new token after 1/limit seconds.
		return kept, max(nextBatch, time.Duration(float64(time.Second)/float64(limiter.Limit())))
	}
	return kept, 0
}

// requeueBefore makes the result run again after at most d. A d of 0 changes nothing.
func requeueBefore(result *ctrl.Result, d time.Duration) {
	if d > 0 && (result.RequeueAfter == 0 || d < result.RequeueAfter) {
		result.RequeueAfter = d
	}
}
