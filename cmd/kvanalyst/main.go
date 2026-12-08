// Command kvanalyst is the data analyst (Bonus 2; ADRs 0042-0044, 0048; spec data-analyst):
// it answers a question about the data in the store through kvmcp in read-only mode, and
// every claim of its answer names the items and versions it came from, checked before it is
// shown.
//
//	kvanalyst ask [flags] "question"
//
// It runs in its container (make ask Q="…"): GEMINI_API_KEY for the model, KV_ANALYST_KEY
// (read scope only) for kvmcp, which it starts itself. Only allowlisted tables holding the
// _synthetic marker are served: their data goes to Gemini's free tier.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"google.golang.org/genai"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	cmd, args := os.Args[1], os.Args[2:]
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	storeURL := fs.String("store", envOr("KV_URL", "http://localhost:8080"), "the coordinator's base URL")
	kvmcpBin := fs.String("kvmcp", envOr("KVMCP", "/kvmcp"), "the kvmcp binary")
	tables := fs.String("tables", "customers,orders,users", "tables the analyst may serve (each also needs the _synthetic marker)")
	model := fs.String("model", defaultModel, "the Gemini model")
	runs := fs.String("runs", "analyst/runs", "where run records go")
	asJSON := fs.Bool("json", false, "print the answer and its checks as JSON")
	fs.Parse(args)
	ctx := context.Background()

	switch cmd {
	case "ask":
		question := strings.TrimSpace(strings.Join(fs.Args(), " "))
		if question == "" {
			usage()
		}
		m := gemini(ctx)
		run := &Run{ID: "a-" + time.Now().UTC().Format("20060102-150405"), Question: question, Started: time.Now().UTC(), Store: *storeURL}
		code := askOnce(ctx, m, *kvmcpBin, *storeURL, strings.Split(*tables, ","), *model, run, *asJSON)
		if err := saveRun(*runs, run); err != nil {
			fmt.Fprintln(os.Stderr, "kvanalyst: run record:", err)
		}
		os.Exit(code)
	default:
		usage()
	}
}

// askOnce answers one question and prints it; the exit code is 0 for a shown answer.
func askOnce(ctx context.Context, m GeminiModel, bin, storeURL string, allow []string, model string, run *Run, asJSON bool) int {
	key := os.Getenv("KV_ANALYST_KEY")
	if key == "" {
		run.Outcome, run.Error = "error", "KV_ANALYST_KEY is required (make analyst-key)"
		fmt.Fprintln(os.Stderr, "kvanalyst:", run.Error)
		return 1
	}
	st, err := startKVMCP(ctx, bin, storeURL, key)
	if err != nil {
		run.Outcome, run.Error = "error", "start kvmcp: "+err.Error()
		fmt.Fprintln(os.Stderr, "kvanalyst:", run.Error)
		return 1
	}
	defer st.Close()
	tb, err := openToolbox(ctx, st, allow)
	if err != nil {
		run.Outcome, run.Error = "error", err.Error()
		fmt.Fprintln(os.Stderr, "kvanalyst:", run.Error)
		return 1
	}
	return finish(ask(ctx, m, tb, model, run.Question, run, time.Sleep), tb, run, asJSON)
}

// finish turns a run's end into what is printed and recorded.
func finish(err error, tb *Toolbox, run *Run, asJSON bool) int {
	switch {
	case err != nil:
		run.Outcome, run.Error = "error", err.Error()
		fmt.Fprintln(os.Stderr, "kvanalyst:", err)
		return 1
	case run.answer == nil:
		run.Outcome = "withheld"
		failures := 0
		if n := len(run.Attempts); n > 0 {
			failures = len(run.Attempts[n-1].Failures)
		}
		run.Shown = withheld(failures, run.ID)
	default:
		run.Outcome, run.Status = "shown", run.answer.Status
		if len(run.verdict.Partial) > 0 {
			run.Status = "partial"
		}
		run.Shown = render(*run.answer, run.verdict, tb, Meta{ReadAt: time.Now(), StoreURL: run.Store, RunID: run.ID})
	}
	if asJSON {
		b, _ := json.MarshalIndent(map[string]any{"outcome": run.Outcome, "status": run.Status, "answer": run.answer,
			"partial": run.verdict.Partial, "attempts": run.Attempts, "shown": run.Shown}, "", "  ")
		fmt.Println(esc(string(b), false))
	} else {
		fmt.Print(run.Shown)
	}
	if run.Outcome != "shown" {
		return 1
	}
	return 0
}

func gemini(ctx context.Context) GeminiModel {
	key := os.Getenv("GEMINI_API_KEY")
	if key == "" {
		fail("set GEMINI_API_KEY (make ask reads it from secrets/gemini.key)")
	}
	client, err := genai.NewClient(ctx, &genai.ClientConfig{APIKey: key, Backend: genai.BackendGeminiAPI})
	if err != nil {
		fail("gemini client: %v", err)
	}
	return client.Models
}

func envOr(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

func usage() {
	fmt.Fprintln(os.Stderr, `usage: kvanalyst ask [flags] "question"`)
	os.Exit(2)
}

func fail(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "kvanalyst: "+format+"\n", a...)
	os.Exit(1)
}
