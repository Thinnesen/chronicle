package engine

import (
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/Thinnesen/chronicle/api/v1alpha1"
)

func TestEngineParametersAndOutputs(t *testing.T) {
	s := newSim(t, `
entrypoint: main
arguments: {parameters: [{name: who, value: world}]}
templates:
- name: main
  inputs: {parameters: [{name: who}]}
  outputs: {parameters: [{name: final, value: "{{tasks.b.outputs.parameters.p}}"}]}
  dag:
    tasks:
    - {name: a, template: echo, arguments: {parameters: [{name: msg, value: "hi {{inputs.parameters.who}} in {{workflow.namespace}}"}]}}
    - {name: b, template: echo, depends: a, arguments: {parameters: [{name: msg, value: "{{tasks.a.outputs.result}}"}]}}
    - {name: skip, template: echo, depends: a, when: "{{tasks.a.outputs.result}} == nothing", arguments: {parameters: [{name: msg, value: x}]}}
- name: echo
  inputs: {parameters: [{name: msg}, {name: color, default: blue}]}
  outputs: {parameters: [{name: p, valueFrom: {path: /tmp/p}}]}
  container: {image: "alpine:{{inputs.parameters.color}}", command: [echo], args: ["{{inputs.parameters.msg}}"], env: [{name: WF, value: "{{workflow.name}}"}, {name: AT, value: "{{workflow.scheduledTime}}"}]}
`, nil)
	s.outputs["wf.a"] = &v1alpha1.Outputs{Result: new("A-OUT")}
	s.outputs["wf.b"] = &v1alpha1.Outputs{Parameters: []v1alpha1.Parameter{{Name: "p", Value: new("pb")}}}
	st := s.run()
	if st.Phase != v1alpha1.WorkflowSucceeded {
		t.Fatalf("phase = %s: %s", st.Phase, st.Message)
	}
	a := s.pods["wf.a"].Template.Container
	if !reflect.DeepEqual(a.Args, []string{"hi world in ns"}) || a.Image != "alpine:blue" || a.Env[0].Value != wfName ||
		a.Env[1].Value != "0001-01-01T00:00:00Z" {
		t.Errorf("Pod a = %+v", a)
	}
	if got := s.pods["wf.b"].Template.Container.Args; !reflect.DeepEqual(got, []string{"A-OUT"}) {
		t.Errorf("Pod b args = %v", got)
	}
	if n := nodeByName(st, "wf.b"); len(n.Inputs.Parameters) != 2 || *n.Inputs.Parameters[0].Value != "A-OUT" {
		t.Errorf("node b inputs = %+v", n.Inputs)
	}
	if n := nodeByName(st, "wf.skip"); n.Phase != v1alpha1.NodeSkipped {
		t.Errorf("node skip = %s", n.Phase)
	}
	if root := nodeByName(st, "wf"); root.Outputs == nil || *root.Outputs.Parameters[0].Value != "pb" {
		t.Errorf("root outputs = %+v", root.Outputs)
	}
}

// TestEngineArtifacts passes an artifact key from one task to the next, also into each retry attempt.
func TestEngineArtifacts(t *testing.T) {
	s := newSim(t, dagSpec(`
    - {name: make, template: make}
    - {name: use, template: use, depends: make, arguments: {artifacts: [{name: data, from: "{{tasks.make.outputs.artifacts.data}}"}, {name: extra, from: "{{tasks.make.outputs.artifacts.none}}"}]}}`)+`
- {name: make, outputs: {artifacts: [{name: data, path: /out}, {name: none, path: /none, optional: true}]}, container: {image: alpine, command: [run]}}
- name: use
  retryStrategy: {limit: 1}
  inputs: {artifacts: [{name: data, path: /in}, {name: extra, path: /extra, optional: true}]}
  container: {image: alpine, command: [run]}`, map[string]v1alpha1.NodePhase{"wf.use(0)": failed})
	s.outputs["wf.make"] = &v1alpha1.Outputs{Artifacts: []v1alpha1.Artifact{{Name: "data", Path: "/out", Key: "k/data.tgz"}}}
	st := s.run()
	if st.Phase != v1alpha1.WorkflowSucceeded {
		t.Fatalf("phase = %s: %s", st.Phase, st.Message)
	}
	want := []v1alpha1.Artifact{{Name: "data", Path: "/in", Key: "k/data.tgz"}}
	if got := s.pods["wf.use(1)"].Inputs.Artifacts; !reflect.DeepEqual(got, want) {
		t.Errorf("attempt 1 artifacts = %+v, want %+v", got, want)
	}
}

func TestEngineFanOut(t *testing.T) {
	s := newSim(t, dagSpec(`
    - {name: gen, template: c}
    - {name: each, template: p, depends: gen, withParam: "{{tasks.gen.outputs.result}}", when: "{{item}} != y", arguments: {parameters: [{name: x, value: "{{item}}"}]}}
    - {name: lit, template: p, withItems: [{k: a}, {k: b}], arguments: {parameters: [{name: x, value: "{{item.k}}"}]}}
    - {name: anyok, template: c, depends: lit.AnySucceeded}
    - {name: allfail, template: c, depends: lit.AllFailed}
    - {name: none, template: c, depends: gen, withParam: "[]"}
    - {name: agg, template: p, depends: each && none, arguments: {parameters: [{name: x, value: "{{tasks.each.outputs.result}}"}]}}`)+`
- {name: p, inputs: {parameters: [{name: x}]}, container: {image: alpine, command: [run], args: ["{{inputs.parameters.x}}"]}}`,
		map[string]v1alpha1.NodePhase{`wf.lit(1:{"k":"b"})`: failed})
	s.outputs["wf.gen"] = &v1alpha1.Outputs{Result: new(`["x", "y", "z"]`)}
	st := s.run()
	if st.Phase != v1alpha1.WorkflowSucceeded {
		t.Fatalf("phase = %s: %s", st.Phase, st.Message)
	}
	want := map[string]v1alpha1.NodePhase{
		"wf.each": succeeded, "wf.each(0:x)": succeeded, "wf.each(1:y)": v1alpha1.NodeSkipped, "wf.each(2:z)": succeeded,
		"wf.lit": failed, "wf.anyok": succeeded, "wf.allfail": omitted, "wf.none": v1alpha1.NodeSkipped, "wf.agg": succeeded,
	}
	got := phases(st)
	for name, p := range want {
		if got[name] != p {
			t.Errorf("node %s = %q, want %q", name, got[name], p)
		}
	}
	if g := nodeByName(st, "wf.each"); g.Type != v1alpha1.NodeTaskGroup || len(g.Children) != 3 {
		t.Errorf("group = %+v", g)
	}
	if args := s.pods[`wf.lit(0:{"k":"a"})`].Template.Container.Args; args[0] != "a" {
		t.Errorf("item field = %v", args)
	}
	if args := s.pods["wf.agg"].Template.Container.Args; args[0] != `["out-each(0:x)","out-each(2:z)"]` {
		t.Errorf("aggregated outputs = %v", args)
	}
}

func TestEngineRuntimeErrors(t *testing.T) {
	const p = "\n- {name: p, inputs: {parameters: [{name: x, enum: [a, b]}]}, container: {image: alpine}}" +
		"\n- {name: a, inputs: {artifacts: [{name: in, path: /in}]}, container: {image: alpine, command: [run]}}"
	tests := []struct {
		name, task, want string
	}{
		{"withParam is not a list", `{name: t, template: c, depends: gen, withParam: "{{tasks.gen.outputs.result}}"}`, "withParam is not a JSON list"},
		{"value not in enum", `{name: t, template: p, depends: gen, arguments: {parameters: [{name: x, value: "{{tasks.gen.outputs.result}}"}]}}`, `is not one of`},
		{"too many items", `{name: t, template: c, depends: gen, withParam: "{{tasks.gen.outputs.parameters.many}}"}`, "more than the limit of 1000"},
		{"when is not a condition", `{name: t, template: c, depends: gen, when: "{{tasks.gen.outputs.result}}"}`, "is not true or false"},
		{"missing artifact", `{name: t, template: a, depends: gen, arguments: {artifacts: [{name: in, from: "{{tasks.gen.outputs.artifacts.none}}"}]}}`, `artifact "in" has no value`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := dagSpec("    - {name: gen, template: g}\n    - "+tt.task) + p +
				"\n- {name: g, outputs: {parameters: [{name: many, valueFrom: {path: /m}}], artifacts: [{name: none, path: /n, optional: true}]}, container: {image: x, command: [run]}}"
			s := newSim(t, spec, nil)
			s.outputs["wf.gen"] = &v1alpha1.Outputs{Result: new("not-json"),
				Parameters: []v1alpha1.Parameter{{Name: "many", Value: new("[" + strings.Repeat("1,", 1000) + "1]")}}}
			st := s.run()
			if st.Phase != v1alpha1.WorkflowError || !strings.Contains(nodeByName(st, "wf.t").Message, tt.want) {
				t.Errorf("phase %s, node t = %+v", st.Phase, nodeByName(st, "wf.t"))
			}
		})
	}
}

// TestWithSequence expands a sequence at run time, so that its count can come from a parameter.
func TestWithSequence(t *testing.T) {
	s := newSim(t, dagSpec(`
    - {name: seq, template: p, withSequence: {count: "{{workflow.parameters.n}}", start: 1, format: "r%d"}, arguments: {parameters: [{name: x, value: "{{item}}"}]}}
    - {name: none, template: p, withSequence: {count: 0, start: 1}, arguments: {parameters: [{name: x, value: "{{item}}"}]}}
    - {name: down, template: p, withSequence: {start: 3, end: 1}, arguments: {parameters: [{name: x, value: "{{item}}"}]}}`)+`
- {name: p, inputs: {parameters: [{name: x}]}, container: {image: alpine, command: [run], args: ["{{inputs.parameters.x}}"]}}`, nil)
	s.in.Spec.Arguments.Parameters = []v1alpha1.Parameter{{Name: "n", Value: new("3")}}
	st := s.run()
	if st.Phase != v1alpha1.WorkflowSucceeded {
		t.Fatalf("phase = %s: %s", st.Phase, st.Message)
	}
	var args []string
	for _, name := range []string{"wf.seq(0:r1)", "wf.seq(1:r2)", "wf.seq(2:r3)"} {
		if p, ok := s.pods[name]; ok {
			args = append(args, p.Template.Container.Args[0])
		}
	}
	if strings.Join(args, ",") != "r1,r2,r3" {
		t.Errorf("args = %v, pods %v", args, phases(st))
	}
	if got := phases(st)["wf.none"]; got != v1alpha1.NodeSkipped {
		t.Errorf("an empty sequence is %s", got)
	}
	// An end before the start counts down, as in Argo.
	if _, ok := s.pods["wf.down(2:1)"]; !ok {
		t.Errorf("no item 1 in a sequence from 3 down to 1: %v", phases(st))
	}
}

// TestFanOutTooLarge fails a fan-out at its expansion when its nodes would make the run too large.
func TestFanOutTooLarge(t *testing.T) {
	tests := []struct {
		name, tasks, retry, group string
		pods                      int
		want                      string
	}{
		{"1000 items", "    - {name: a, template: r, withSequence: {count: 1000}}", "", "wf.a", 1000, ""},
		{"1000 then 500 items", `
    - {name: a, template: r, withSequence: {count: 1000}}
    - {name: b, template: r, depends: a, withSequence: {count: 500}}`, "", "wf.b", 1000,
			"the fan-out of 500 items would make the run too large: about 1128 KiB, more than the limit of 1024 KiB"},
		{"650 items with retries", "    - {name: a, template: r, withSequence: {count: 650}}", "retryStrategy: {limit: 1}, ", "wf.a", 650, ""},
		{"681 items with retries", "    - {name: a, template: r, withSequence: {count: 681}}", "retryStrategy: {limit: 1}, ", "wf.a", 681, ""},
		{"682 items with retries", "    - {name: a, template: r, withSequence: {count: 682}}", "retryStrategy: {limit: 1}, ", "wf.a", 0,
			"the fan-out of 682 items with retries would make the run too large: about 1025 KiB, more than the limit of 1024 KiB"},
		{"1000 items with retries", "    - {name: a, template: r, withSequence: {count: 1000}}", "retryStrategy: {limit: 1}, ", "wf.a", 0,
			"the fan-out of 1000 items with retries would make the run too large: about 1502 KiB, more than the limit of 1024 KiB"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newSim(t, dagSpec(tt.tasks)+"\n- {name: r, "+tt.retry+"container: {image: alpine, command: [run]}}", nil)
			st := s.run()
			if g := nodeByName(st, tt.group); !strings.Contains(g.Message, tt.want) || len(s.pods) != tt.pods {
				t.Errorf("group %s %q, %d Pods, run %s", g.Phase, g.Message, len(s.pods), st.Phase)
			}
			if ok := st.Phase == v1alpha1.WorkflowSucceeded; ok != (tt.want == "") {
				t.Errorf("run phase = %s: %s", st.Phase, st.Message)
			}
		})
	}
}

// TestFanOutRetryFits retries a failed item of a large fan-out. The retry keeps the items that succeeded, and the size
// estimate does not count them twice.
func TestFanOutRetryFits(t *testing.T) {
	spec := dagSpec("    - {name: a, template: r, withSequence: {count: 1000}}") + "\n- {name: r, container: {image: alpine, command: [run]}}"
	s := retryRun(t, spec, "", map[string]v1alpha1.NodePhase{"wf.a(5:5)": failed}, nil)
	if st := s.in.Status; st.Phase != v1alpha1.WorkflowSucceeded {
		t.Errorf("run phase = %s, group %q", st.Phase, nodeByName(st, "wf.a").Message)
	}
	if len(s.pods) != 1 || s.pods["wf.a(5:5)"].NodeName == "" {
		t.Errorf("the retry ran %d Pods, want only wf.a(5:5)", len(s.pods))
	}
}

func TestSequenceItemsErrors(t *testing.T) {
	none := func(string) (string, bool) { return "", false }
	for _, seq := range []v1alpha1.Sequence{
		{Count: new(intstr.FromString("-1"))},
		{Count: new(intstr.FromInt(2)), Start: new(intstr.FromString("9223372036854775807"))},
		{End: new(intstr.FromString("9223372036854775807")), Start: new(intstr.FromString("-9223372036854775808"))},
	} {
		if _, err := sequenceItems(&seq, none); err == nil {
			t.Errorf("sequenceItems(%+v) returned no error", seq)
		}
	}
}
