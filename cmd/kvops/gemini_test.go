package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"google.golang.org/genai"

	"github.com/iravelmakina/capstone-kv/internal/ops"
)

// The Gemini loop with a fake model (ADR-0041): deterministic, no API calls.

type geminiReply struct {
	calls []*genai.FunctionCall // the model's function calls this turn
	err   error
	hang  bool // blocks until the request's context ends
}

type fakeGemini struct {
	replies []geminiReply
	seen    [][]*genai.Content
	config  *genai.GenerateContentConfig
	model   string
}

func (f *fakeGemini) GenerateContent(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
	f.seen = append(f.seen, contents)
	f.config, f.model = config, model
	if len(f.replies) == 0 {
		return nil, errors.New("no more replies")
	}
	r := f.replies[0]
	f.replies = f.replies[1:]
	if r.err != nil {
		return nil, r.err
	}
	if r.hang {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	var parts []*genai.Part
	for _, c := range r.calls {
		parts = append(parts, &genai.Part{FunctionCall: c})
	}
	return &genai.GenerateContentResponse{Candidates: []*genai.Candidate{{Content: genai.NewContentFromParts(parts, genai.RoleModel)}}}, nil
}

func fcall(name, args string) *genai.FunctionCall {
	var m map[string]any
	if err := json.Unmarshal([]byte(args), &m); err != nil {
		panic(err)
	}
	return &genai.FunctionCall{ID: name + "-id", Name: name, Args: m}
}

func reply(calls ...*genai.FunctionCall) geminiReply { return geminiReply{calls: calls} }

var tooMany = genai.APIError{Code: 429, Message: "quota", Details: []map[string]any{
	{"@type": "type.googleapis.com/google.rpc.RetryInfo", "retryDelay": "7s"}}}

func noSleep(slept *[]time.Duration) func(time.Duration) {
	return func(d time.Duration) { *slept = append(*slept, d) }
}

// A function call, then the proposal: the run records both with provider and model, the
// tool's result goes back as a function response, and the request offered exactly the
// read-only tools plus propose, with a function call required every turn.
func TestRunGeminiToProposal(t *testing.T) {
	m := &fakeGemini{replies: []geminiReply{
		reply(fcall("query_metric", `{"name":"leaders_per_node"}`)),
		reply(fcall("propose", proposeJSON)),
	}}
	tools := &fakeTools{}
	var slept []time.Duration
	run, err := runGemini(context.Background(), m, tools, "gemini-x", "p-1", fixed, noSleep(&slept))
	if err != nil {
		t.Fatal(err)
	}
	if p := run.Proposal; p == nil || p.Kind != ops.TransferLeader || p.To != "1a" || p.ID != "p-1" || !p.Created.Equal(fixed()) {
		t.Fatalf("proposal %+v", run.Proposal)
	}
	if run.Provider != "gemini" || run.Model != "gemini-x" || m.model != "gemini-x" {
		t.Fatalf("run names %s/%s, request %s", run.Provider, run.Model, m.model)
	}
	if len(run.Calls) != 2 || tools.calls[0] != `query_metric {"name":"leaders_per_node"}` {
		t.Fatalf("calls %+v / %v", run.Calls, tools.calls)
	}
	// The second request carries the model's turn and the function response.
	last := m.seen[1][len(m.seen[1])-1]
	if fr := last.Parts[0].FunctionResponse; fr == nil || fr.Name != "query_metric" || fr.ID != "query_metric-id" || fr.Response["output"] == nil {
		t.Fatalf("function response %+v", last.Parts[0])
	}
	var names []string
	for _, d := range m.config.Tools[0].FunctionDeclarations {
		names = append(names, d.Name)
	}
	if got := strings.Join(names, ","); got != "get_alerts,query_metric,get_cluster,get_executor_decisions,get_release,propose" {
		t.Fatalf("functions offered: %s", got)
	}
	if m.config.ToolConfig.FunctionCallingConfig.Mode != genai.FunctionCallingConfigModeAny {
		t.Fatal("a function call is not required each turn")
	}
	if len(slept) != 0 {
		t.Fatalf("slept %v without a 429", slept)
	}
}

// A malformed proposal is sent back once; a second one ends the run without a proposal.
func TestRunGeminiMalformed(t *testing.T) {
	m := &fakeGemini{replies: []geminiReply{
		reply(fcall("propose", `{"kind":"delete_everything","reasoning":"x"}`)),
		reply(fcall("propose", proposeJSON)),
	}}
	run, err := runGemini(context.Background(), m, &fakeTools{}, "g", "p", fixed, nil)
	if err != nil || run.Proposal == nil || run.Calls[0].Error == "" {
		t.Fatalf("retry after a bad proposal: %v %+v", err, run)
	}
	m = &fakeGemini{replies: []geminiReply{
		reply(fcall("propose", `{"kind":"scale_up"}`)), // no reasoning
		reply(fcall("propose", `{"kind":"scale_down_all"}`)),
		reply(fcall("propose", proposeJSON)),
	}}
	run, err = runGemini(context.Background(), m, &fakeTools{}, "g", "p", fixed, nil)
	if !errors.Is(err, errMalformed) || run.Proposal != nil {
		t.Fatalf("two malformed proposals: %v %+v", err, run.Proposal)
	}
	if _, err := runGemini(context.Background(), &fakeGemini{replies: []geminiReply{reply()}}, &fakeTools{}, "g", "p", fixed, nil); !errors.Is(err, errNoProposal) {
		t.Fatalf("no function call: %v", err)
	}
}

// 429: waits as long as the API asks and retries; after three retries it is an error.
func TestRunGeminiRateLimit(t *testing.T) {
	var slept []time.Duration
	m := &fakeGemini{replies: []geminiReply{{err: tooMany}, {err: genai.APIError{Code: 429}}, reply(fcall("propose", proposeJSON))}}
	run, err := runGemini(context.Background(), m, &fakeTools{}, "g", "p", fixed, noSleep(&slept))
	if err != nil || run.Proposal == nil {
		t.Fatalf("after two 429s: %v", err)
	}
	if len(slept) != 2 || slept[0] != 8*time.Second || slept[1] != defaultRateDelay {
		t.Fatalf("slept %v", slept)
	}
	slept = nil
	m = &fakeGemini{replies: []geminiReply{{err: tooMany}, {err: tooMany}, {err: tooMany}, {err: tooMany}, reply(fcall("propose", proposeJSON))}}
	if _, err := runGemini(context.Background(), m, &fakeTools{}, "g", "p", fixed, noSleep(&slept)); !errors.Is(err, errRateLimited) || len(slept) != 3 {
		t.Fatalf("four 429s: %v, slept %v", err, slept)
	}
	// A daily quota: the API asks for hours; the run ends at once instead of sleeping.
	slept = nil
	daily := genai.APIError{Code: 429, Message: "quota", Details: []map[string]any{
		{"@type": "type.googleapis.com/google.rpc.RetryInfo", "retryDelay": "63400s"}}}
	m = &fakeGemini{replies: []geminiReply{{err: daily}, reply(fcall("propose", proposeJSON))}}
	if _, err := runGemini(context.Background(), m, &fakeTools{}, "g", "p", fixed, noSleep(&slept)); !errors.Is(err, errRateLimited) || len(slept) != 0 {
		t.Fatalf("daily quota: %v, slept %v", err, slept)
	}
	other := genai.APIError{Code: 400, Message: "bad"}
	if _, err := runGemini(context.Background(), &fakeGemini{replies: []geminiReply{{err: other}}}, &fakeTools{}, "g", "p", fixed, nil); err == nil || errors.Is(err, errRateLimited) {
		t.Fatalf("a 400 is not retried: %v", err)
	}
}

// The evaluation reports a run's error as an error, not as a wrong proposal, pauses between
// situations, and names provider and model.
func TestEvalReportsErrors(t *testing.T) {
	n := 0
	r := func(_ context.Context, _ Tools, _ string, _ func() time.Time) (*Run, error) {
		n++
		if n == 2 {
			return &Run{}, errRateLimited
		}
		return &Run{Proposal: &ops.Proposal{Kind: "no_action"}}, nil
	}
	var slept []time.Duration
	out := captureStdout(t, func() {
		if err := runEval(context.Background(), r, "gemini", "g", "testdata/eval", 30*time.Second, noSleep(&slept)); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(out, "error 02-latency-autoscaler-off") || !strings.Contains(out, "pass rate: 3/6 (provider gemini, model g); 1 not graded") {
		t.Fatalf("report:\n%s", out)
	}
	if len(slept) != 5 {
		t.Fatalf("paused %d times between 6 situations", len(slept))
	}
}

func captureStdout(t *testing.T, f func()) string {
	t.Helper()
	r, w, _ := os.Pipe()
	old := os.Stdout
	os.Stdout = w
	f()
	w.Close()
	os.Stdout = old
	b, _ := io.ReadAll(r)
	return string(b)
}

// A request that never answers ends at requestTimeout as an error (not graded), instead of
// hanging the run.
func TestRunGeminiTimeout(t *testing.T) {
	old := requestTimeout
	requestTimeout = 50 * time.Millisecond
	defer func() { requestTimeout = old }()
	m := &fakeGemini{replies: []geminiReply{{hang: true}}}
	_, err := runGemini(context.Background(), m, &fakeTools{}, "g", "p", fixed, nil)
	if err == nil || !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "no answer from the model") {
		t.Fatalf("hung request: %v", err)
	}
}
