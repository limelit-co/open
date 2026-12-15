// Copyright 2026 Limelit. Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the repository root for the full terms.

package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// AskCrawl, a pay-per-answer service that collects the consumer surfaces.
//
// An answer is a job: submit it, wait for it to finish, then read it. The
// submission is held open for up to askCrawlWaitSeconds, which is enough for
// most of these surfaces to finish, so the common case is two requests. A
// slower one is polled at the interval the job itself asks for. Nothing is
// retried here: a failed request is returned as a typed error and the runner
// decides what happens next.
//
// THE BEHAVIOUR THAT MATTERS HERE is the answer status. AskCrawl records what
// it saw as one of answered, no_answer, refused or failed. no_answer is a
// surface that did not render (a results page with no AI Overview), so it is
// ErrNoAnswerSurface and stays out of every denominator. A failed collection
// is not billed, and is an error rather than an empty answer.
//
// Citations carry a cited flag: true for a source the answer used, false for
// one the engine only found while searching, null where the surface does not
// show the difference. The ones marked false were never attributed, so they
// are left out; the rest are passed through in the engine's order.
//
// Fixtures under testdata/ are AskCrawl's public samples, returned by its
// demo key, trimmed to the fields this adapter reads.

const (
	// AskCrawlAPI is the API host.
	AskCrawlAPI = "https://api.askcrawl.com"

	// AskCrawlKeyEnv holds the API key.
	AskCrawlKeyEnv = "ASKCRAWL_API_KEY"

	// askCrawlWaitSeconds is how long a submission may be held open for the
	// job to finish. Fifty is the most AskCrawl allows.
	askCrawlWaitSeconds = 50

	// askCrawlDeadline bounds one answer, polling included. The surfaces
	// mapped here usually finish within two minutes; a submitted job cannot
	// be cancelled, so the margin is generous.
	askCrawlDeadline = 10 * time.Minute

	// askCrawlDefaultPoll is the wait between status checks when the job
	// does not say how long to wait.
	askCrawlDefaultPoll = 5 * time.Second
)

// askCrawlEngine is the AskCrawl engine behind one Limelit engine, and
// whether that surface can be asked from a chosen country. AskCrawl rejects a
// country on a surface that cannot use one. Every surface here is asked as an
// anonymous visitor.
type askCrawlEngine struct {
	id          string
	takeCountry bool
}

var askCrawlEngines = map[string]askCrawlEngine{
	ChatGPTEngine:    {id: "chatgpt.web", takeCountry: true},
	GeminiEngine:     {id: "gemini.web", takeCountry: true},
	AIOverviewEngine: {id: "google.ai_overview", takeCountry: true},
	AIModeEngine:     {id: "google.ai_mode", takeCountry: true},
	// Copilot Search on bing.com. At the tier this adapter uses it has no
	// country option.
	BingCopilotEngine: {id: "bing.copilot_search"},
}

// AskCrawlEngines is what the registration reaches. A scraped surface has no
// model to pin.
var AskCrawlEngines = func() map[string]string {
	m := make(map[string]string, len(askCrawlEngines))
	for id := range askCrawlEngines {
		m[id] = ""
	}
	return m
}()

type askCrawlProvider struct {
	key    string
	base   string
	client *http.Client
	// sleep waits between status checks; tests replace it.
	sleep func(context.Context, time.Duration) error
}

// NewAskCrawl builds the provider from an AskCrawl API key.
func NewAskCrawl(apiKey string) (Provider, error) {
	key := strings.TrimSpace(apiKey)
	if key == "" {
		return nil, fmt.Errorf("%w: %s is not set", ErrAuth, AskCrawlKeyEnv)
	}
	return &askCrawlProvider{
		key:  key,
		base: AskCrawlAPI,
		// Covers a submission held open for askCrawlWaitSeconds.
		client: &http.Client{Timeout: 2 * time.Minute},
		sleep:  askCrawlSleep,
	}, nil
}

func (p *askCrawlProvider) Name() string               { return "askcrawl" }
func (p *askCrawlProvider) Access() Access             { return AccessScraped }
func (p *askCrawlProvider) Engines() map[string]string { return AskCrawlEngines }

type askCrawlJob struct {
	ID                string `json:"id"`
	Status            string `json:"status"`
	RetryAfterSeconds *int   `json:"retry_after_seconds"`
}

type askCrawlAnswer struct {
	Engine          string  `json:"engine"`
	Status          string  `json:"status"`
	FailureReason   *string `json:"failure_reason"`
	Text            *string `json:"text"`
	Markdown        *string `json:"markdown"`
	Model           *string `json:"model"`
	SearchTriggered *bool   `json:"search_triggered"`
	Citations       []struct {
		Position int    `json:"position"`
		URL      string `json:"url"`
		Title    string `json:"title"`
		Cited    *bool  `json:"cited"`
	} `json:"citations"`
	SearchQueries []string `json:"search_queries"`
}

type askCrawlError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Run asks one surface one prompt.
func (p *askCrawlProvider) Run(ctx context.Context, req Request) (Response, error) {
	engine, ok := askCrawlEngines[req.Engine]
	if !ok {
		return Response{}, fmt.Errorf("%w: askcrawl does not reach %q", ErrUnsupportedEngine, req.Engine)
	}
	ctx, cancel := context.WithTimeout(ctx, askCrawlDeadline)
	defer cancel()

	body := map[string]any{
		"prompts": []string{req.Prompt},
		"engines": []string{engine.id},
		"samples": 1,
		"wait":    askCrawlWaitSeconds,
	}
	if country := strings.ToUpper(strings.TrimSpace(req.LocationCountry)); country != "" && engine.takeCountry {
		body["country"] = country
	}

	job, err := p.submit(ctx, body)
	if err != nil {
		return Response{}, err
	}
	for !askCrawlJobEnded(job.Status) {
		wait := askCrawlDefaultPoll
		if job.RetryAfterSeconds != nil && *job.RetryAfterSeconds > 0 {
			wait = time.Duration(*job.RetryAfterSeconds) * time.Second
		}
		if err := p.sleep(ctx, wait); err != nil {
			return Response{}, fmt.Errorf("askcrawl: job %s still %s: %w", job.ID, job.Status, err)
		}
		next, err := p.job(ctx, job.ID)
		if err != nil {
			return Response{}, err
		}
		job = next
	}

	answer, err := p.answer(ctx, job.ID, engine.id)
	if err != nil {
		return Response{}, err
	}
	return askCrawlResponse(req.Engine, answer)
}

// askCrawlJobEnded is true once every answer in the job has an outcome. A
// failed job is read like a finished one: why it failed is on the answer.
func askCrawlJobEnded(status string) bool {
	switch strings.ToLower(status) {
	case "completed", "partial", "failed":
		return true
	}
	return false
}

func askCrawlResponse(engine string, a askCrawlAnswer) (Response, error) {
	reason := ""
	if a.FailureReason != nil && *a.FailureReason != "" {
		reason = ": " + *a.FailureReason
	}
	switch a.Status {
	case "answered":
	case "no_answer":
		return Response{}, fmt.Errorf("%w: %s showed no answer for this prompt%s", ErrNoAnswerSurface, engine, reason)
	default:
		return Response{}, fmt.Errorf("askcrawl: %s answer is %s%s", engine, a.Status, reason)
	}

	// text is the answer as read; markdown is the fallback for a surface
	// that reports only that.
	text := strings.TrimSpace(deref(a.Text))
	if text == "" {
		text = strings.TrimSpace(deref(a.Markdown))
	}
	if text == "" {
		return Response{}, fmt.Errorf("%w: %s answer carried no text", ErrNoAnswerSurface, engine)
	}

	var citations []Citation
	for _, c := range a.Citations {
		if c.URL == "" || (c.Cited != nil && !*c.Cited) {
			continue
		}
		citations = append(citations, Citation{URL: c.URL, Title: c.Title, Position: len(citations) + 1})
	}

	var fanOut []string
	seen := map[string]bool{}
	for _, q := range a.SearchQueries {
		q = strings.TrimSpace(q)
		if q == "" || seen[q] {
			continue
		}
		seen[q] = true
		fanOut = append(fanOut, q)
	}

	return Response{
		Text:      text,
		Model:     deref(a.Model),
		Citations: citations,
		FanOut:    fanOut,
		Calls:     1,
	}, nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// submit creates the job. It is sent once: a lost reply is an error for the
// runner, not a second submission.
func (p *askCrawlProvider) submit(ctx context.Context, body map[string]any) (askCrawlJob, error) {
	encoded, err := json.Marshal(body)
	if err != nil {
		return askCrawlJob{}, err
	}
	raw, status, err := p.do(ctx, http.MethodPost, "/v1/answers", bytes.NewReader(encoded))
	if err != nil {
		return askCrawlJob{}, err
	}
	if err := askCrawlStatusError(status, raw); err != nil {
		return askCrawlJob{}, err
	}
	job, err := askCrawlDecodeJob(raw)
	if err != nil {
		return askCrawlJob{}, err
	}
	if job.ID == "" {
		return askCrawlJob{}, errors.New("askcrawl: submission returned no job id")
	}
	return job, nil
}

// job reads the job's status.
func (p *askCrawlProvider) job(ctx context.Context, id string) (askCrawlJob, error) {
	raw, status, err := p.do(ctx, http.MethodGet, "/v1/jobs/"+url.PathEscape(id), nil)
	if err != nil {
		return askCrawlJob{}, err
	}
	if err := askCrawlStatusError(status, raw); err != nil {
		return askCrawlJob{}, err
	}
	return askCrawlDecodeJob(raw)
}

func askCrawlDecodeJob(raw []byte) (askCrawlJob, error) {
	var parsed struct {
		Data struct {
			Item askCrawlJob `json:"item"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return askCrawlJob{}, fmt.Errorf("askcrawl: decode job: %w", err)
	}
	return parsed.Data.Item, nil
}

// answer reads the job's answer from the surface that was asked. A job
// holds one answer per engine, prompt and sample; this one asked a single
// engine once, so the first answer from that engine is the one.
func (p *askCrawlProvider) answer(ctx context.Context, jobID, engineID string) (askCrawlAnswer, error) {
	path := "/v1/answers?" + url.Values{"job_id": {jobID}}.Encode()
	raw, status, err := p.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return askCrawlAnswer{}, err
	}
	if err := askCrawlStatusError(status, raw); err != nil {
		return askCrawlAnswer{}, err
	}
	var parsed struct {
		Data struct {
			Items []askCrawlAnswer `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return askCrawlAnswer{}, fmt.Errorf("askcrawl: decode answer: %w", err)
	}
	for _, a := range parsed.Data.Items {
		if a.Engine == engineID {
			return a, nil
		}
	}
	return askCrawlAnswer{}, fmt.Errorf("askcrawl: job %s returned no %s answer", jobID, engineID)
}

// do sends one request and returns the body and status as they came.
func (p *askCrawlProvider) do(ctx context.Context, method, path string, body io.Reader) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, method, p.base+path, body)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+p.key)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("askcrawl: %w", err)
	}
	raw, err := readLimited(resp)
	if err != nil {
		return nil, 0, fmt.Errorf("askcrawl: read response: %w", err)
	}
	return raw, resp.StatusCode, nil
}

// Test reads the account, which is free, so pressing Test spends nothing.
func (p *askCrawlProvider) Test(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	raw, status, err := p.do(ctx, http.MethodGet, "/v1/account", nil)
	if err != nil {
		return err
	}
	return askCrawlStatusError(status, raw)
}

// askCrawlStatusError maps a reply onto the typed errors. AskCrawl names the
// condition in the body's code, which separates an empty balance from a burst
// even though both can arrive as a 4xx.
func askCrawlStatusError(status int, body []byte) error {
	if status >= 200 && status < 300 {
		return nil
	}
	var e askCrawlError
	_ = json.Unmarshal(body, &e)
	msg := strings.TrimSpace(e.Code + " " + e.Message)
	switch e.Code {
	case "unauthorized", "forbidden", "account_suspended", "key_scope_denied":
		return fmt.Errorf("%w: askcrawl %s", ErrAuth, msg)
	case "insufficient_balance", "key_budget_exceeded", "cost_cap_exceeded", "trial_not_available":
		return fmt.Errorf("%w: askcrawl %s", ErrQuota, msg)
	}
	if msg == "" {
		return httpStatusError("askcrawl", status, string(body))
	}
	if status == http.StatusTooManyRequests || status >= 500 {
		return fmt.Errorf("%w: askcrawl %s", ErrRateLimited, msg)
	}
	return fmt.Errorf("askcrawl: http %d: %s", status, msg)
}

func askCrawlSleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
