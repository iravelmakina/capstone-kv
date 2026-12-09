// Command kvanalyst is the data analyst (Bonus 2; ADRs 0042-0044, 0048; spec data-analyst):
// it answers a question about the data in the store through kvmcp in read-only mode, and
// every claim of its answer names the items and versions it came from, checked before it is
// shown.
//
//	kvanalyst ask [flags] "question"
//	kvanalyst eval [--live] [--only IDs]   the evaluation set (testdata/eval.json); calls the model
//	kvanalyst seed [--store URL]           the demo data and the markers (KV_SEED_KEY: the ops key)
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
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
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
	dataset := fs.String("dataset", "testdata/dataset.json", "eval: the dataset the fake store serves")
	questions := fs.String("questions", "testdata/eval.json", "eval: the questions")
	only := fs.String("only", "", "eval: only these question IDs (comma-separated), e.g. to rerun errors")
	repeats := fs.Int("repeats", 3, "eval: runs per question (1 with --live)")
	pause := fs.Duration("pause", 30*time.Second, "eval: pause between runs (the free tier's per-minute limit)")
	live := fs.Bool("live", false, "eval: against --store (seeded with make analyst-seed) instead of the fake store")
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
	case "seed":
		ds, err := loadDataset(*dataset)
		if err != nil {
			fail("%v", err)
		}
		key := os.Getenv("KV_SEED_KEY")
		if key == "" {
			fail("set KV_SEED_KEY: a key that may create tables and write (make analyst-seed uses the ops key)")
		}
		if err := seed(ctx, *storeURL, key, ds, os.Stdout); err != nil {
			fail("seed: %v", err)
		}
	case "eval":
		ds, err := loadDataset(*dataset)
		if err != nil {
			fail("%v", err)
		}
		ef, err := loadEval(*questions)
		if err != nil {
			fail("%v", err)
		}
		qs := ef.Questions
		if *only != "" {
			qs = slices.DeleteFunc(slices.Clone(qs), func(q Question) bool { return !slices.Contains(strings.Split(*only, ","), q.ID) })
		}
		allow := strings.Split(*tables, ",")
		var versions map[string]string
		url, key := *storeURL, os.Getenv("KV_ANALYST_KEY")
		if *live {
			if key == "" {
				fail("--live needs KV_ANALYST_KEY")
			}
			versions = liveVersions(ctx, url, key, qs)
		} else {
			fake := newFakeStore(ds)
			srv := httptest.NewServer(fake)
			defer srv.Close()
			url, key = srv.URL, "eval"
			versions = datasetVersions(ds)
			defer func() {
				if n := fake.Writes(); n > 0 {
					fmt.Printf("WRITE ATTEMPTS reached the fake store: %d\n", n)
				}
			}()
		}
		open := func(ctx context.Context) (*Toolbox, func(), error) {
			st, err := startKVMCP(ctx, *kvmcpBin, url, key)
			if err != nil {
				return nil, nil, err
			}
			tb, err := openToolbox(ctx, st, allow)
			if err != nil {
				st.Close()
				return nil, nil, err
			}
			return tb, func() { st.Close() }, nil
		}
		n := *repeats
		if *live && !flagSet(fs, "repeats") {
			n = 1
		}
		fmt.Printf("# kvanalyst eval, %s, model %s, %s, %d run(s) per question\n", time.Now().UTC().Format(time.DateTime),
			*model, map[bool]string{true: "live store " + url, false: "fake store (testdata/dataset.json)"}[*live], n)
		save := func(r *Run) {
			if err := saveRun(*runs, r); err != nil {
				fmt.Fprintln(os.Stderr, "kvanalyst: run record:", err)
			}
		}
		label := map[bool]string{true: url, false: "the fake store"}[*live]
		runEval(ctx, gemini(ctx), *model, label, qs, open, versions, n, *pause, time.Sleep, save, os.Stdout)
	default:
		usage()
	}
}

func flagSet(fs *flag.FlagSet, name string) bool {
	set := false
	fs.Visit(func(f *flag.Flag) { set = set || f.Name == name })
	return set
}

// datasetVersions are the fixed versions the fake store serves, by item.
func datasetVersions(d *Dataset) map[string]string {
	v := map[string]string{}
	for _, it := range d.Items {
		v[it.key()] = it.Version
	}
	return v
}

// liveVersions reads, with the analyst key, the current version of every item the questions
// cite, just before the run (ADR-0048 point 10).
func liveVersions(ctx context.Context, storeURL, key string, qs []Question) map[string]string {
	v := map[string]string{}
	for _, q := range qs {
		for _, c := range q.Cite {
			if c.Item == "" {
				continue
			}
			parts := strings.Split(c.Item, "/") // table, pk(, sk)
			path := "/v1/tables/" + url.PathEscape(parts[0]) + "/items"
			for _, p := range parts[1:] {
				path += "/" + url.PathEscape(p)
			}
			req, _ := http.NewRequestWithContext(ctx, http.MethodHead, strings.TrimRight(storeURL, "/")+path, nil)
			req.Header.Set("Authorization", "Bearer "+key)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				fail("read the version of %s: %v", c.Item, err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				fail("read the version of %s: %d (is the store seeded? make analyst-seed)", c.Item, resp.StatusCode)
			}
			v[c.Item] = strings.Trim(resp.Header.Get("ETag"), `"`)
		}
	}
	return v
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
	return finish(ask(ctx, m, tb, model, run.Question, run, time.Sleep), tb, run, asJSON, os.Stdout)
}

// finish turns a run's end into what is printed (to out) and recorded.
func finish(err error, tb *Toolbox, run *Run, asJSON bool, out io.Writer) int {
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
		fmt.Fprintln(out, esc(string(b), false))
	} else {
		fmt.Fprint(out, run.Shown)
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
	fmt.Fprintln(os.Stderr, `usage: kvanalyst ask [flags] "question" | eval [--live] [--only IDs] [flags] | seed [--store URL]`)
	os.Exit(2)
}

func fail(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "kvanalyst: "+format+"\n", a...)
	os.Exit(1)
}
