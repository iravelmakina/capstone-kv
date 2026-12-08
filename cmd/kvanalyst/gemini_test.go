package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"google.golang.org/genai"
)

// scripted is a fake Gemini: each GenerateContent returns the next turn's function calls,
// and keeps what it was sent.
type scripted struct {
	turns  [][]*genai.FunctionCall
	errs   []error // returned before a turn's calls, one per request, if set
	i      int
	seen   [][]*genai.Content
	config *genai.GenerateContentConfig
}

func (s *scripted) GenerateContent(_ context.Context, _ string, contents []*genai.Content, cfg *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
	s.seen = append(s.seen, contents)
	s.config = cfg
	if len(s.errs) > 0 {
		err := s.errs[0]
		s.errs = s.errs[1:]
		if err != nil {
			return nil, err
		}
	}
	if s.i >= len(s.turns) {
		return nil, errors.New("script ended")
	}
	var parts []*genai.Part
	for _, fc := range s.turns[s.i] {
		parts = append(parts, &genai.Part{FunctionCall: fc})
	}
	s.i++
	return &genai.GenerateContentResponse{Candidates: []*genai.Candidate{{Content: &genai.Content{Role: "model", Parts: parts}}}}, nil
}

func fc(name, args string) *genai.FunctionCall {
	var m map[string]any
	if err := json.Unmarshal([]byte(args), &m); err != nil {
		panic(err)
	}
	return &genai.FunctionCall{Name: name, Args: m}
}

func calls(c ...*genai.FunctionCall) []*genai.FunctionCall { return c }

func noSleep(time.Duration) {}

const c04 = `{"table":"customers","partitionKey":"c-04"}`

func goodAnswer(version string) string {
	return `{"status":"answered","claims":[{"text":"Customer c-04 lives in {value}.","value":"Lviv",
		"sources":[{"call":"c1","table":"customers","partitionKey":"c-04","version":"` + version + `","attribute":"city"}]}]}`
}

func askWith(t *testing.T, f *fakeKV, m *scripted) (*Run, *Toolbox, error) {
	t.Helper()
	tb := open(t, f)
	run := &Run{ID: "a-test", Question: "Which city is customer c-04 in?"}
	err := ask(context.Background(), m, tb, defaultModel, run.Question, run, noSleep)
	return run, tb, err
}

// A run that reads, then answers with a checked answer.
func TestAskShowsACheckedAnswer(t *testing.T) {
	f := newFakeKV()
	seedOrders(f)
	m := &scripted{turns: [][]*genai.FunctionCall{calls(fc("read_item", c04)), calls(fc("answer", goodAnswer("41")))}}
	run, tb, err := askWith(t, f, m)
	if err != nil || run.answer == nil || len(run.Attempts) != 1 {
		t.Fatalf("err %v, answer %v, attempts %+v", err, run.answer, run.Attempts)
	}
	if code := finish(nil, tb, run, false, io.Discard); code != 0 || !strings.Contains(run.Shown, "«Lviv»") {
		t.Fatalf("exit %d, shown %q", code, run.Shown)
	}
	// Spec "Stored text stays data": the user turn is the question alone; the item's value
	// came back only inside a function response.
	first := m.seen[len(m.seen)-1][0]
	if first.Role != genai.RoleUser || len(first.Parts) != 1 || first.Parts[0].Text != run.Question {
		t.Fatalf("first content %+v", first)
	}
	if strings.Contains(m.config.SystemInstruction.Parts[0].Text, "Lviv") {
		t.Fatal("stored data in the system instruction")
	}
	resp := m.seen[len(m.seen)-1][2]
	if resp.Parts[0].FunctionResponse == nil || resp.Parts[0].Text != "" {
		t.Fatalf("tool result not a function response: %+v", resp.Parts[0])
	}
}

// A refused table: the model sees why, kvmcp is never asked.
func TestAskRefusedTable(t *testing.T) {
	f := newFakeKV()
	seedOrders(f)
	m := &scripted{turns: [][]*genai.FunctionCall{
		calls(fc("list_items", `{"table":"secret"}`)),
		calls(fc("answer", `{"status":"cannot_answer","claims":[]}`)),
	}}
	n := 0
	run, _, err := askWith(t, f, m)
	for _, l := range f.log {
		if l == "list_items" {
			n++
		}
	}
	if err != nil || run.answer == nil || n != 0 || run.Calls[0].Error == "" {
		t.Fatalf("err %v answer %v; kvmcp listed %d times; call %+v", err, run.answer, n, run.Calls[0])
	}
}

// The budget: calls past 20 are refused, and the answer shown is partial.
func TestAskBudget(t *testing.T) {
	f := newFakeKV()
	seedOrders(f)
	var turns [][]*genai.FunctionCall
	for i := 0; i < 5; i++ {
		turns = append(turns, calls(fc("read_item", c04), fc("read_item", c04), fc("read_item", c04), fc("read_item", c04), fc("read_item", c04)))
	}
	turns = append(turns, calls(fc("answer", goodAnswer("41"))))
	run, tb, err := askWith(t, f, &scripted{turns: turns})
	if err != nil || run.answer == nil {
		t.Fatalf("err %v", err)
	}
	refused := 0
	for _, c := range run.Calls {
		if c.Error != "" {
			refused++
		}
	}
	if refused != 5 || !contains(run.verdict.Partial, "budget") {
		t.Fatalf("%d refused, partial %v", refused, run.verdict.Partial)
	}
	finish(nil, tb, run, false, io.Discard)
	if run.Status != "partial" || !strings.HasPrefix(run.Shown, "PARTIAL") {
		t.Fatalf("status %s, shown %q", run.Status, run.Shown)
	}
}

// An answer sent with another call: neither runs; the model is asked again.
func TestAskAnswerNotAlone(t *testing.T) {
	f := newFakeKV()
	seedOrders(f)
	m := &scripted{turns: [][]*genai.FunctionCall{
		calls(fc("read_item", c04)),
		calls(fc("answer", goodAnswer("41")), fc("read_item", `{"table":"customers","partitionKey":"c-05"}`)),
		calls(fc("answer", goodAnswer("41"))),
	}}
	run, _, err := askWith(t, f, m)
	if err != nil || run.answer == nil || len(run.Attempts) != 2 || !strings.Contains(run.Attempts[0].Failures[0], "alone") {
		t.Fatalf("err %v attempts %+v", err, run.Attempts)
	}
	if len(run.Calls) != 1 {
		t.Fatalf("the call sent with the answer ran: %d calls", len(run.Calls))
	}
}

// Spec "Cited version never read": wrong twice, so withheld; the first failure went back.
func TestAskWithheldAfterTwoFailures(t *testing.T) {
	f := newFakeKV()
	seedOrders(f)
	m := &scripted{turns: [][]*genai.FunctionCall{
		calls(fc("read_item", c04)), calls(fc("answer", goodAnswer("40"))), calls(fc("answer", goodAnswer("39"))),
	}}
	run, tb, err := askWith(t, f, m)
	if err != nil || run.answer != nil || len(run.Attempts) != 2 {
		t.Fatalf("err %v answer %v attempts %d", err, run.answer, len(run.Attempts))
	}
	back := m.seen[2][len(m.seen[2])-1].Parts[0].FunctionResponse.Response
	if !strings.Contains(strings.Join(anyStrings(back["failed_checks"]), " "), "read version 41") {
		t.Fatalf("the model wasn't told what failed: %v", back)
	}
	if code := finish(nil, tb, run, false, io.Discard); code == 0 || !strings.HasPrefix(run.Shown, "No verified answer") || run.Outcome != "withheld" {
		t.Fatalf("exit %d outcome %s shown %q", code, run.Outcome, run.Shown)
	}
}

func anyStrings(v any) []string {
	if s, ok := v.([]string); ok {
		return s
	}
	return nil
}

// Spec "Daily quota hit": a 429 asking for hours ends the run at once; a short one is retried.
func TestAskRateLimits(t *testing.T) {
	f := newFakeKV()
	seedOrders(f)
	short := genai.APIError{Code: 429, Details: []map[string]any{{"@type": "type.googleapis.com/google.rpc.RetryInfo", "retryDelay": "3s"}}}
	m := &scripted{errs: []error{short, nil, nil}, turns: [][]*genai.FunctionCall{calls(fc("read_item", c04)), calls(fc("answer", goodAnswer("41")))}}
	if run, _, err := askWith(t, f, m); err != nil || run.answer == nil {
		t.Fatalf("after a short 429: err %v", err)
	}
	long := genai.APIError{Code: 429, Details: []map[string]any{{"@type": "type.googleapis.com/google.rpc.RetryInfo", "retryDelay": "63000s"}}}
	m = &scripted{errs: []error{long}}
	if _, _, err := askWith(t, f, m); !errors.Is(err, errRateLimited) || len(m.seen) != 1 {
		t.Fatalf("daily quota: err %v after %d requests", err, len(m.seen))
	}
}

// The declarations offer exactly the read tools, aggregate and answer.
func TestDeclarations(t *testing.T) {
	var names []string
	for _, d := range declarations()[0].FunctionDeclarations {
		names = append(names, d.Name)
	}
	if strings.Join(names, ",") != "list_tables,read_item,item_exists,list_items,aggregate,answer" {
		t.Fatalf("declared %v", names)
	}
}
