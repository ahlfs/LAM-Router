package routerapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A dashboard cannot hold one fetch open for a five-minute sign-in, so the POST
// only starts the job. These tests pin that contract: the call returns at once,
// the job reports running, then reports the outcome.
func TestWebLoginJobTracksBackgroundRun(t *testing.T) {
	h := &RouterAPIHandler{}
	release := make(chan struct{})

	id := h.startWebLoginJob(context.Background(), "grok-web", 5*time.Second, func(ctx context.Context) (webLoginResult, error) {
		<-release
		return webLoginResult{Connection: "conn-grok-web-weblogin", Preview: "abcdefgh...", Length: 120}, nil
	})
	if id == "" {
		t.Fatal("empty job id")
	}

	running, ok := getWebLoginJob(id)
	if !ok {
		t.Fatal("job not registered")
	}
	if running.State != "running" {
		t.Fatalf("state = %q, want running", running.State)
	}

	close(release)

	deadline := time.Now().Add(3 * time.Second)
	for {
		job, ok := getWebLoginJob(id)
		if !ok {
			t.Fatal("job disappeared before it settled")
		}
		if job.State != "running" {
			if job.State != "done" {
				t.Fatalf("state = %q, want done (%s)", job.State, job.Message)
			}
			if job.Connection != "conn-grok-web-weblogin" {
				t.Errorf("connection = %q", job.Connection)
			}
			if job.Length != 120 {
				t.Errorf("length = %d, want 120", job.Length)
			}
			if job.EndedAt.IsZero() {
				t.Error("finished job has no end time")
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("job never settled")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestWebLoginJobReportsFailure(t *testing.T) {
	h := &RouterAPIHandler{}
	id := h.startWebLoginJob(context.Background(), "muse-web", time.Second, func(ctx context.Context) (webLoginResult, error) {
		return webLoginResult{}, fmt.Errorf("upstream rejected the session")
	})

	deadline := time.Now().Add(3 * time.Second)
	for {
		job, ok := getWebLoginJob(id)
		if ok && job.State == "error" {
			if !strings.Contains(job.Message, "rejected") {
				t.Errorf("message = %q, want the failure reason", job.Message)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("job never failed; state = %q", job.State)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestWebLoginJobEndpoint(t *testing.T) {
	h := &RouterAPIHandler{}

	rec := httptest.NewRecorder()
	h.HandleProviderWebLoginJob(rec, httptest.NewRequest(http.MethodGet, "/v1/providers/web-login/job", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing id = %d, want 400", rec.Code)
	}

	rec = httptest.NewRecorder()
	h.HandleProviderWebLoginJob(rec, httptest.NewRequest(http.MethodGet, "/v1/providers/web-login/job?id=job-doesnotexist", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown id = %d, want 404", rec.Code)
	}

	id := h.startWebLoginJob(context.Background(), "deepseek-web", time.Second, func(ctx context.Context) (webLoginResult, error) {
		return webLoginResult{Connection: "conn-deepseek-web-weblogin"}, nil
	})
	rec = httptest.NewRecorder()
	h.HandleProviderWebLoginJob(rec, httptest.NewRequest(http.MethodGet, "/v1/providers/web-login/job?id="+id, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("known id = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
	var body webLoginJob
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("bad JSON: %v", err)
	}
	if body.Provider != "deepseek-web" {
		t.Errorf("provider = %q", body.Provider)
	}
}

// Cookie providers have no /models endpoint, so the generic bearer probe can
// never pass. Verification must reach the provider's own session check instead.
func TestVerifyRoutesCookieProvidersToSessionProbe(t *testing.T) {
	h := &RouterAPIHandler{}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/providers/verify",
		strings.NewReader(`{"provider":"grok-web","protocol":"openai","apiKey":""}`))
	h.HandleProviderVerify(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (%s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "Session cookie") {
		t.Errorf("message should name the cookie, not an API key: %s", rec.Body.String())
	}
}

func TestWebLoginJobEndpointReportsState(t *testing.T) {
	h := &RouterAPIHandler{}
	id := h.startWebLoginJob(context.Background(), "muse-web", time.Second, func(ctx context.Context) (webLoginResult, error) {
		return webLoginResult{}, fmt.Errorf("upstream rejected the session")
	})

	rec := httptest.NewRecorder()
	h.HandleProviderWebLoginJob(rec, httptest.NewRequest(http.MethodGet, "/v1/providers/web-login/job?id="+id, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "muse-web") {
		t.Errorf("body should name the provider: %s", rec.Body.String())
	}
}

// A second login request for a provider whose window is already open must reuse
// that job. Starting a second harvest clears the shared profile directory the
// first one is signing into, which loses a login that already succeeded.
func TestWebLoginReusesRunningJobForSameProvider(t *testing.T) {
	webLoginJobs.Lock()
	webLoginJobs.items = map[string]*webLoginJob{}
	webLoginJobs.Unlock()

	putWebLoginJob(&webLoginJob{ID: "job-already-open", Provider: "grok-web", State: "running", StartedAt: time.Now()})

	h := &RouterAPIHandler{}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/providers/web-login",
		strings.NewReader(`{"provider":"grok-web","async":true}`))
	h.HandleProviderWebLogin(rec, req)

	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202 (%s)", rec.Code, rec.Body.String())
	}
	var body struct {
		JobID  string `json:"jobId"`
		Reused bool   `json:"reused"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("bad JSON: %v (%s)", err, rec.Body.String())
	}
	if body.JobID != "job-already-open" {
		t.Errorf("jobId = %q, want the open job", body.JobID)
	}
	if !body.Reused {
		t.Error("reused flag should be set so the caller knows no new window opened")
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/v1/providers/web-login",
		strings.NewReader(`{"provider":"grok-web"}`))
	h.HandleProviderWebLogin(rec, req)
	if rec.Code != http.StatusConflict {
		t.Errorf("blocking POST = %d, want 409 (%s)", rec.Code, rec.Body.String())
	}
}

// A harvest that hangs past its deadline must not wedge the provider. Before
// this, the stuck job kept answering "a window is already open" and no browser
// was ever launched again: clicking the button did nothing at all.
func TestWebLoginExpiredJobStopsBlocking(t *testing.T) {
	webLoginJobs.Lock()
	webLoginJobs.items = map[string]*webLoginJob{}
	webLoginJobs.Unlock()

	putWebLoginJob(&webLoginJob{
		ID:        "job-stuck",
		Provider:  "gemini-web",
		State:     "running",
		StartedAt: time.Now().Add(-10 * time.Minute),
		Deadline:  time.Now().Add(-5 * time.Minute),
	})

	if id, running := findRunningWebLoginJob("gemini-web"); running {
		t.Fatalf("an expired job must not count as running (id=%s)", id)
	}
	job, ok := getWebLoginJob("job-stuck")
	if !ok {
		t.Fatal("expired job should still be readable so the UI can show why it ended")
	}
	if job.State != "error" {
		t.Fatalf("state = %q, want error", job.State)
	}
	if job.Message == "" {
		t.Error("an expired job must explain itself")
	}

	h := &RouterAPIHandler{}
	rec := httptest.NewRecorder()
	h.HandleProviderWebLogin(rec, httptest.NewRequest(http.MethodPost, "/v1/providers/web-login",
		strings.NewReader(`{"provider":"gemini-web","async":true}`)))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202 so a fresh window can open (%s)", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "job-stuck") {
		t.Error("the expired job must not be reused")
	}
}

// A panic inside the browser layer would kill the goroutine and leave the job
// "running" forever, which is the same wedge by another route.
func TestWebLoginPanicSettlesJob(t *testing.T) {
	webLoginJobs.Lock()
	webLoginJobs.items = map[string]*webLoginJob{}
	webLoginJobs.Unlock()

	h := &RouterAPIHandler{}
	id := h.startWebLoginJob(context.Background(), "grok-web", 2*time.Second, func(ctx context.Context) (webLoginResult, error) {
		panic("browser exploded")
	})

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		job, ok := getWebLoginJob(id)
		if ok && job.State != "running" {
			if job.State != "error" {
				t.Fatalf("state = %q, want error", job.State)
			}
			if !strings.Contains(job.Message, "browser exploded") {
				t.Errorf("message should carry the panic: %q", job.Message)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("a panicking job stayed running")
}
