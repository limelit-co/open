// Copyright 2026 Limelit. Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the repository root for the full terms.

package provider

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// The answer fixtures are AskCrawl's public samples as its demo key returns
// them (recorded 2026-12-15), trimmed to the fields the adapter reads. The AI
// Mode sample's markdown is left out: it repeats the text with Google
// click-tracking parameters on its links, and the adapter reads markdown only
// when text is empty. The job replies are written inline: they are a few
// fields each.

const askCrawlTestJob = "6f1c2a8e-3b4d-4e5f-8a9b-0c1d2e3f4a5b"

// askCrawlFake answers the three endpoints a run uses. Each queue is consumed
// in order and its last reply repeats.
type askCrawlFake struct {
	t       *testing.T
	mu      sync.Mutex
	submits []askCrawlReply
	jobs    []askCrawlReply
	answers []askCrawlReply

	submitBodies []map[string]any
	jobChecks    int
	paths        []string
}

type askCrawlReply struct {
	status int
	body   string
}

func askCrawlJobReply(status string, retryAfter any) askCrawlReply {
	b, _ := json.Marshal(map[string]any{
		"code": "ok",
		"data": map[string]any{"item": map[string]any{
			"id": askCrawlTestJob, "status": status, "total": 1, "retry_after_seconds": retryAfter,
		}},
	})
	return askCrawlReply{status: http.StatusAccepted, body: string(b)}
}

func askCrawlAnswerReply(answer map[string]any) askCrawlReply {
	b, _ := json.Marshal(map[string]any{"code": "ok", "data": map[string]any{"items": []any{answer}}})
	return askCrawlReply{status: http.StatusOK, body: string(b)}
}

func askCrawlFixture(t *testing.T, name string) askCrawlReply {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	return askCrawlReply{status: http.StatusOK, body: string(b)}
}

func askCrawlErrorReply(status int, code string) askCrawlReply {
	b, _ := json.Marshal(map[string]any{"code": code, "message": "fixture " + code, "charged": false})
	return askCrawlReply{status: status, body: string(b)}
}

func askCrawlNext(queue *[]askCrawlReply) askCrawlReply {
	r := (*queue)[0]
	if len(*queue) > 1 {
		*queue = (*queue)[1:]
	}
	return r
}

func (f *askCrawlFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if got := r.Header.Get("Authorization"); got != "Bearer ac-test" {
		f.t.Errorf("Authorization = %q", got)
	}
	f.paths = append(f.paths, r.Method+" "+r.URL.RequestURI())
	var reply askCrawlReply
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/v1/answers":
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		f.submitBodies = append(f.submitBodies, body)
		reply = askCrawlNext(&f.submits)
	case r.Method == http.MethodGet && r.URL.Path == "/v1/jobs/"+askCrawlTestJob:
		f.jobChecks++
		reply = askCrawlNext(&f.jobs)
	case r.Method == http.MethodGet && r.URL.Path == "/v1/answers":
		if got := r.URL.Query().Get("job_id"); got != askCrawlTestJob {
			f.t.Errorf("answers read for job %q", got)
		}
		reply = askCrawlNext(&f.answers)
	case r.Method == http.MethodGet && r.URL.Path == "/v1/account":
		reply = askCrawlNext(&f.answers)
	default:
		f.t.Errorf("unexpected request %s %s", r.Method, r.URL)
		reply = askCrawlErrorReply(http.StatusNotFound, "unknown_endpoint")
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(reply.status)
	w.Write([]byte(reply.body))
}

// newAskCrawlAgainst points the provider at f, and records the waits between
// status checks instead of sleeping through them.
func newAskCrawlAgainst(t *testing.T, f *askCrawlFake) (*askCrawlProvider, *[]time.Duration) {
	t.Helper()
	f.t = t
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	p, err := NewAskCrawl("ac-test")
	if err != nil {
		t.Fatal(err)
	}
	ap := p.(*askCrawlProvider)
	ap.base = srv.URL
	var waits []time.Duration
	ap.sleep = func(ctx context.Context, d time.Duration) error {
		waits = append(waits, d)
		return ctx.Err()
	}
	return ap, &waits
}

func TestAskCrawlParsesAChatGPTAnswer(t *testing.T) {
	f := &askCrawlFake{
		submits: []askCrawlReply{askCrawlJobReply("completed", nil)},
		answers: []askCrawlReply{askCrawlFixture(t, "askcrawl_chatgpt.json")},
	}
	p, _ := newAskCrawlAgainst(t, f)

	resp, err := p.Run(context.Background(), Request{
		Engine: ChatGPTEngine, Prompt: "Which running shoes are best for flat feet?", LocationCountry: "us",
	})
	if err != nil {
		t.Fatal(err)
	}

	want := map[string]any{
		"prompts": []any{"Which running shoes are best for flat feet?"},
		"engines": []any{"chatgpt.web"},
		"samples": float64(1),
		"wait":    float64(askCrawlWaitSeconds),
		"country": "US",
	}
	if got, _ := json.Marshal(f.submitBodies[0]); string(got) != mustJSON(t, want) {
		t.Errorf("submitted %s, want %s", got, mustJSON(t, want))
	}
	if f.jobChecks != 0 {
		t.Errorf("checked a finished job %d times", f.jobChecks)
	}

	if !strings.Contains(resp.Text, "stability running shoes") {
		t.Errorf("answer text missing: %q", resp.Text)
	}
	// Twelve sources in the sample; eight were found while searching but not
	// used in the answer, so four are citations.
	if len(resp.Citations) != 4 {
		t.Fatalf("got %d citations, want 4: %+v", len(resp.Citations), resp.Citations)
	}
	first := resp.Citations[0]
	if first.URL != "https://www.runnersworld.com/gear/a25750345/running-shoes-flat-feet/" ||
		first.Title != "The 9 Best Running Shoes for Flat Feet in 2026" || first.Position != 1 {
		t.Errorf("first citation = %+v", first)
	}
	if resp.Citations[3].Position != 4 {
		t.Errorf("citations are not numbered in order: %+v", resp.Citations)
	}
	if len(resp.FanOut) != 1 || resp.FanOut[0] != "best running shoes for flat feet stability shoes guide 2026" {
		t.Errorf("fan-out = %q", resp.FanOut)
	}
	if resp.Model != "gpt-6" {
		t.Errorf("model = %q", resp.Model)
	}
	if resp.Calls != 1 || resp.InputTokens != 0 || resp.OutputTokens != 0 {
		t.Errorf("usage = calls %d, tokens %d/%d", resp.Calls, resp.InputTokens, resp.OutputTokens)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestAskCrawlKeepsSourcesWhereTheSurfaceCannotTell(t *testing.T) {
	// Bing Copilot does not show which sources the answer used, so every one
	// is cited: null and kept. The surface takes no country, and AskCrawl
	// rejects one there, so none is sent.
	f := &askCrawlFake{
		submits: []askCrawlReply{askCrawlJobReply("completed", nil)},
		answers: []askCrawlReply{askCrawlFixture(t, "askcrawl_bing_copilot.json")},
	}
	p, _ := newAskCrawlAgainst(t, f)

	resp, err := p.Run(context.Background(), Request{
		Engine: BingCopilotEngine, Prompt: "What is the best CRM for a small business?", LocationCountry: "US",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, sent := f.submitBodies[0]["country"]; sent {
		t.Errorf("sent a country to bing_copilot: %v", f.submitBodies[0])
	}
	if got := f.submitBodies[0]["engines"]; mustJSON(t, got) != `["bing.copilot_search"]` {
		t.Errorf("engines = %v", got)
	}
	if len(resp.Citations) != 7 {
		t.Errorf("got %d citations, want all 7", len(resp.Citations))
	}
	// The surface reports no searches. That is no evidence it ran none.
	if len(resp.FanOut) != 0 {
		t.Errorf("fan-out = %q", resp.FanOut)
	}
	if resp.Model != "" {
		t.Errorf("scraped surface reported model %q", resp.Model)
	}
}

func TestAskCrawlParsesAnAIOverview(t *testing.T) {
	f := &askCrawlFake{
		submits: []askCrawlReply{askCrawlJobReply("completed", nil)},
		answers: []askCrawlReply{askCrawlFixture(t, "askcrawl_ai_overview.json")},
	}
	p, _ := newAskCrawlAgainst(t, f)

	resp, err := p.Run(context.Background(), Request{Engine: AIOverviewEngine, Prompt: "best CRM for small business"})
	if err != nil {
		t.Fatal(err)
	}
	if _, sent := f.submitBodies[0]["country"]; sent {
		t.Errorf("sent a country nobody asked for: %v", f.submitBodies[0])
	}
	if !strings.Contains(resp.Text, "CRM") || len(resp.Citations) != 6 {
		t.Errorf("text %q, %d citations", resp.Text, len(resp.Citations))
	}
	// A source the engine gave no title keeps an empty one.
	if resp.Citations[0].Title != "" {
		t.Errorf("first citation title = %q", resp.Citations[0].Title)
	}
}

func TestAskCrawlWaitsAsLongAsTheJobAsks(t *testing.T) {
	f := &askCrawlFake{
		submits: []askCrawlReply{askCrawlJobReply("running", 7)},
		jobs: []askCrawlReply{
			askCrawlJobReply("running", 4),
			askCrawlJobReply("running", nil),
			askCrawlJobReply("completed", nil),
		},
		answers: []askCrawlReply{askCrawlFixture(t, "askcrawl_chatgpt.json")},
	}
	p, waits := newAskCrawlAgainst(t, f)

	if _, err := p.Run(context.Background(), Request{Engine: ChatGPTEngine, Prompt: "q"}); err != nil {
		t.Fatal(err)
	}
	want := []time.Duration{7 * time.Second, 4 * time.Second, askCrawlDefaultPoll}
	if mustJSON(t, *waits) != mustJSON(t, want) {
		t.Errorf("waited %v, want %v", *waits, want)
	}
	if f.jobChecks != 3 {
		t.Errorf("checked the job %d times, want 3", f.jobChecks)
	}
}

func TestAskCrawlNoAnswerIsAnAbsentSurface(t *testing.T) {
	// A results page with no AI Overview. Billed, but not a miss for the
	// brand: it must stay out of every denominator.
	f := &askCrawlFake{
		submits: []askCrawlReply{askCrawlJobReply("completed", nil)},
		answers: []askCrawlReply{askCrawlAnswerReply(map[string]any{
			"engine": "google.ai_overview", "status": "no_answer", "failure_reason": nil,
			"text": nil, "markdown": nil, "citations": []any{}, "search_queries": nil,
		})},
	}
	p, _ := newAskCrawlAgainst(t, f)

	_, err := p.Run(context.Background(), Request{Engine: AIOverviewEngine, Prompt: "acme invoice portal login"})
	if !errors.Is(err, ErrNoAnswerSurface) {
		t.Fatalf("err = %v, want ErrNoAnswerSurface", err)
	}
}

func TestAskCrawlFailedAnswerIsAnError(t *testing.T) {
	f := &askCrawlFake{
		submits: []askCrawlReply{askCrawlJobReply("running", 1)},
		jobs:    []askCrawlReply{askCrawlJobReply("failed", nil)},
		answers: []askCrawlReply{askCrawlAnswerReply(map[string]any{
			"engine": "gemini.web", "status": "failed", "failure_reason": "timeout",
			"text": nil, "citations": []any{},
		})},
	}
	p, _ := newAskCrawlAgainst(t, f)

	_, err := p.Run(context.Background(), Request{Engine: GeminiEngine, Prompt: "q"})
	if err == nil || errors.Is(err, ErrNoAnswerSurface) {
		t.Fatalf("err = %v, want a plain failure", err)
	}
	if !strings.Contains(err.Error(), "timeout") {
		t.Errorf("error does not say why: %v", err)
	}
}

func TestAskCrawlDoesNotRetry(t *testing.T) {
	// The runner owns retries. A failed submission, status check or answer
	// read is one request and a typed error.
	cases := []struct {
		name string
		f    *askCrawlFake
		want string
	}{
		{"submit", &askCrawlFake{
			submits: []askCrawlReply{askCrawlErrorReply(http.StatusServiceUnavailable, "overloaded")},
		}, "POST /v1/answers"},
		{"status check", &askCrawlFake{
			submits: []askCrawlReply{askCrawlJobReply("queued", 2)},
			jobs:    []askCrawlReply{askCrawlErrorReply(http.StatusBadGateway, "upstream_failed")},
		}, "GET /v1/jobs/" + askCrawlTestJob},
		{"answer read", &askCrawlFake{
			submits: []askCrawlReply{askCrawlJobReply("completed", nil)},
			answers: []askCrawlReply{askCrawlErrorReply(http.StatusServiceUnavailable, "upstream_busy")},
		}, "GET /v1/answers?job_id=" + askCrawlTestJob},
	}
	for _, c := range cases {
		p, _ := newAskCrawlAgainst(t, c.f)
		_, err := p.Run(context.Background(), Request{Engine: ChatGPTEngine, Prompt: "q"})
		if !errors.Is(err, ErrRateLimited) {
			t.Errorf("%s: err = %v, want ErrRateLimited", c.name, err)
		}
		last := c.f.paths[len(c.f.paths)-1]
		if last != c.want {
			t.Errorf("%s: last request %q, want %q", c.name, last, c.want)
		}
		n := 0
		for _, path := range c.f.paths {
			if path == c.want {
				n++
			}
		}
		if n != 1 {
			t.Errorf("%s: sent %q %d times, want once", c.name, c.want, n)
		}
	}
}

func TestAskCrawlReadsTheAnswerFromTheAskedSurface(t *testing.T) {
	// The answer list is matched on engine, not taken by position.
	other := map[string]any{
		"engine": "gemini.web", "status": "answered", "text": "not this one", "citations": []any{},
	}
	b, _ := json.Marshal(map[string]any{"code": "ok", "data": map[string]any{"items": []any{other}}})
	raw, err := os.ReadFile("testdata/askcrawl_ai_mode.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Data struct {
			Items []any `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	both, _ := json.Marshal(map[string]any{"code": "ok", "data": map[string]any{"items": append([]any{other}, fixture.Data.Items...)}})

	f := &askCrawlFake{
		submits: []askCrawlReply{askCrawlJobReply("completed", nil)},
		answers: []askCrawlReply{{status: http.StatusOK, body: string(both)}},
	}
	p, _ := newAskCrawlAgainst(t, f)
	resp, err := p.Run(context.Background(), Request{Engine: AIModeEngine, Prompt: "Which running shoes are best for flat feet?", LocationCountry: "gb"})
	if err != nil {
		t.Fatal(err)
	}
	if got := f.submitBodies[0]["country"]; got != "GB" {
		t.Errorf("country = %v, want GB", got)
	}
	if !strings.Contains(resp.Text, "stability trainers") {
		t.Errorf("read the wrong answer: %q", resp.Text)
	}
	// Every source in the AI Mode sample is marked as used.
	if len(resp.Citations) != 12 || resp.Citations[11].Position != 12 {
		t.Errorf("got %d citations: %+v", len(resp.Citations), resp.Citations)
	}

	f = &askCrawlFake{
		submits: []askCrawlReply{askCrawlJobReply("completed", nil)},
		answers: []askCrawlReply{{status: http.StatusOK, body: string(b)}},
	}
	p, _ = newAskCrawlAgainst(t, f)
	if _, err := p.Run(context.Background(), Request{Engine: AIModeEngine, Prompt: "q"}); err == nil ||
		!strings.Contains(err.Error(), "google.ai_mode") {
		t.Errorf("err = %v, want a missing google.ai_mode answer", err)
	}
}

func TestAskCrawlMapsRefusalsOntoTypedErrors(t *testing.T) {
	cases := []struct {
		reply askCrawlReply
		want  error
	}{
		{askCrawlErrorReply(http.StatusUnauthorized, "unauthorized"), ErrAuth},
		{askCrawlErrorReply(http.StatusForbidden, "key_scope_denied"), ErrAuth},
		{askCrawlErrorReply(http.StatusForbidden, "trial_not_available"), ErrQuota},
		{askCrawlErrorReply(http.StatusPaymentRequired, "insufficient_balance"), ErrQuota},
		{askCrawlErrorReply(http.StatusPaymentRequired, "key_budget_exceeded"), ErrQuota},
		// A daily allowance is a billing state, though it arrives as a 429.
		{askCrawlErrorReply(http.StatusTooManyRequests, "cost_cap_exceeded"), ErrQuota},
		{askCrawlErrorReply(http.StatusTooManyRequests, "rate_limited"), ErrRateLimited},
	}
	for _, c := range cases {
		f := &askCrawlFake{submits: []askCrawlReply{c.reply}}
		p, _ := newAskCrawlAgainst(t, f)
		_, err := p.Run(context.Background(), Request{Engine: ChatGPTEngine, Prompt: "q"})
		if !errors.Is(err, c.want) {
			t.Errorf("%s: err = %v, want %v", c.reply.body, err, c.want)
		}
		if len(f.submitBodies) != 1 {
			t.Errorf("%s: sent %d times, want once", c.reply.body, len(f.submitBodies))
		}
	}

	// A request AskCrawl cannot run, such as a country it has not verified
	// for the surface, names the reason.
	f := &askCrawlFake{submits: []askCrawlReply{askCrawlErrorReply(http.StatusBadRequest, "parameter_not_supported")}}
	p, _ := newAskCrawlAgainst(t, f)
	_, err := p.Run(context.Background(), Request{Engine: ChatGPTEngine, Prompt: "q", LocationCountry: "BR"})
	if err == nil || !strings.Contains(err.Error(), "parameter_not_supported") {
		t.Errorf("err = %v, want the parameter_not_supported reason", err)
	}
	if len(f.submitBodies) != 1 {
		t.Errorf("a rejected request was sent %d times", len(f.submitBodies))
	}
}

func TestAskCrawlRejectsAnEngineItDoesNotReach(t *testing.T) {
	p, _ := newAskCrawlAgainst(t, &askCrawlFake{})
	for _, engine := range []string{ClaudeEngine, PerplexityEngine} {
		_, err := p.Run(context.Background(), Request{Engine: engine, Prompt: "q"})
		if !errors.Is(err, ErrUnsupportedEngine) {
			t.Errorf("%s: err = %v, want ErrUnsupportedEngine", engine, err)
		}
	}
}

func TestAskCrawlTestReadsTheAccount(t *testing.T) {
	f := &askCrawlFake{answers: []askCrawlReply{{status: http.StatusOK, body: `{"code":"ok","data":{}}`}}}
	p, _ := newAskCrawlAgainst(t, f)
	if err := p.Test(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(f.paths) != 1 || f.paths[0] != "GET /v1/account" {
		t.Errorf("Test called %q", f.paths)
	}

	f = &askCrawlFake{answers: []askCrawlReply{askCrawlErrorReply(http.StatusUnauthorized, "unauthorized")}}
	p, _ = newAskCrawlAgainst(t, f)
	if err := p.Test(context.Background()); !errors.Is(err, ErrAuth) {
		t.Errorf("err = %v, want ErrAuth", err)
	}
}

func TestAskCrawlNeedsAKey(t *testing.T) {
	if _, err := NewAskCrawl("  "); !errors.Is(err, ErrAuth) {
		t.Errorf("err = %v, want ErrAuth", err)
	}
}
