package routerapi

// Background job registry for interactive web logins.
//
// The harvest blocks for as long as the operator needs to sign in — minutes,
// not seconds. A dashboard cannot hold one fetch open that long without the
// browser or a proxy cutting it, and a dropped connection would abandon a login
// that already succeeded in the window. So the POST only starts the work and
// hands back an id; the page polls the id until it settles.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"lamrouter/internal/handlerutil"
)

type webLoginJob struct {
	ID         string    `json:"id"`
	Provider   string    `json:"provider"`
	State      string    `json:"state"` // running | done | error
	Message    string    `json:"message,omitempty"`
	Connection string    `json:"connection,omitempty"`
	Preview    string    `json:"credentialPreview,omitempty"`
	Length     int       `json:"credentialLength,omitempty"`
	StartedAt  time.Time `json:"startedAt"`
	Deadline   time.Time `json:"deadline,omitempty"`
	EndedAt    time.Time `json:"endedAt,omitempty"`
}

const (
	webLoginJobTTL = 15 * time.Minute
	webLoginJobMax = 64
)

var webLoginJobs = struct {
	sync.Mutex
	items map[string]*webLoginJob
}{items: map[string]*webLoginJob{}}

func newWebLoginJobID() string {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return "job-" + time.Now().Format("150405.000000")
	}
	return "job-" + hex.EncodeToString(buf)
}

// putWebLoginJob stores a job and prunes settled or oversized ones so a
// long-running router does not accumulate entries.
func putWebLoginJob(job *webLoginJob) {
	webLoginJobs.Lock()
	defer webLoginJobs.Unlock()

	webLoginJobs.items[job.ID] = job

	if len(webLoginJobs.items) <= webLoginJobMax {
		return
	}
	now := time.Now()
	for id, item := range webLoginJobs.items {
		if item.State != "running" && now.Sub(item.StartedAt) > webLoginJobTTL {
			delete(webLoginJobs.items, id)
		}
	}
	for id, item := range webLoginJobs.items {
		if len(webLoginJobs.items) <= webLoginJobMax {
			break
		}
		if item.State != "running" {
			delete(webLoginJobs.items, id)
		}
	}
}

func updateWebLoginJob(id string, apply func(*webLoginJob)) {
	webLoginJobs.Lock()
	defer webLoginJobs.Unlock()
	if job, ok := webLoginJobs.items[id]; ok {
		apply(job)
	}
}

// settleIfExpired marks a job that outlived its own deadline as failed.
//
// A harvest can hang on the far side of a browser call that never returns: the
// window never opens, the goroutine never settles, and every later click is
// answered with "a window is already open". Enforcing the deadline here means
// the UI always gets an answer and a retry is always possible, however the
// browser behaves. The caller must hold the lock.
func settleIfExpired(job *webLoginJob) {
	if job.State != "running" || job.Deadline.IsZero() || time.Now().Before(job.Deadline) {
		return
	}
	job.State = "error"
	job.EndedAt = time.Now()
	job.Message = "the sign-in window did not finish before its deadline, so the attempt was closed. " +
		"Start the browser login again; if the window never appeared, the browser failed to open on this machine."
}

func getWebLoginJob(id string) (webLoginJob, bool) {
	webLoginJobs.Lock()
	defer webLoginJobs.Unlock()
	job, ok := webLoginJobs.items[id]
	if !ok {
		return webLoginJob{}, false
	}
	settleIfExpired(job)
	return *job, true
}

// findRunningWebLoginJob returns the id of a job already running for provider.
//
// Two harvests on one shared profile race: the newcomer clears the profile
// directory that the first one is signing into, and the sign-in that already
// succeeded is lost. Callers reuse the running job instead of starting another.
// A job past its deadline is not running any more, so it is settled and
// skipped rather than wedging the provider forever.
func findRunningWebLoginJob(provider string) (string, bool) {
	webLoginJobs.Lock()
	defer webLoginJobs.Unlock()
	for _, job := range webLoginJobs.items {
		if job.State != "running" || job.Provider != provider {
			continue
		}
		settleIfExpired(job)
		if job.State == "running" {
			return job.ID, true
		}
	}
	return "", false
}

// runWebLogin is the credential step behind a login job. It is a variable so a
// test can replace it: a handler test that reached the real harvest would reset
// the operator's live browser profile and throw away a sign-in that already
// succeeded, which looks exactly like the site revoking the session.
var runWebLogin = func(h *RouterAPIHandler, ctx context.Context, provider string, timeout time.Duration) (webLoginResult, error) {
	return h.executeWebLogin(ctx, provider, timeout)
}

// startWebLogin launches the harvest in the background and returns the job id.
// The job keeps its own deadline, so closing the tab does not cancel a sign-in
// that is already in flight in the browser window.
func (h *RouterAPIHandler) startWebLogin(parent context.Context, provider string, timeout time.Duration) string {
	return h.startWebLoginJob(parent, provider, timeout, func(ctx context.Context) (webLoginResult, error) {
		return runWebLogin(h, ctx, provider, timeout)
	})
}

// startWebLoginJob is the framework under startWebLogin: it owns the job record
// and the detached context, and delegates the credential work to run. Splitting
// it here lets the job plumbing be tested without opening a browser.
func (h *RouterAPIHandler) startWebLoginJob(parent context.Context, provider string, timeout time.Duration, run func(ctx context.Context) (webLoginResult, error)) string {
	job := &webLoginJob{
		ID:        newWebLoginJobID(),
		Provider:  provider,
		State:     "running",
		StartedAt: time.Now(),
		Deadline:  time.Now().Add(timeout),
	}
	putWebLoginJob(job)

	// Detach from the request: the browser window outlives the HTTP call.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), timeout+30*time.Second)

	go func() {
		defer cancel()
		// A panic in the browser layer would otherwise kill the goroutine and
		// leave the job "running" forever, which blocks every later attempt
		// with "a window is already open".
		defer func() {
			if r := recover(); r != nil {
				updateWebLoginJob(job.ID, func(j *webLoginJob) {
					j.State = "error"
					j.Message = fmt.Sprintf("the browser login crashed: %v", r)
					j.EndedAt = time.Now()
				})
			}
		}()
		result, err := run(ctx)
		if err != nil {
			updateWebLoginJob(job.ID, func(j *webLoginJob) {
				j.State = "error"
				j.Message = err.Error()
				j.EndedAt = time.Now()
			})
			return
		}
		updateWebLoginJob(job.ID, func(j *webLoginJob) {
			j.State = "done"
			j.Connection = result.Connection
			j.Preview = result.Preview
			j.Length = result.Length
			j.Message = result.Message
			j.EndedAt = time.Now()
		})
	}()

	return job.ID
}

// HandleProviderWebLoginJob reports the progress of a background login.
func (h *RouterAPIHandler) HandleProviderWebLoginJob(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		handlerutil.WriteJSONError(w, http.StatusBadRequest, "Missing job id")
		return
	}
	job, ok := getWebLoginJob(id)
	if !ok {
		handlerutil.WriteJSONError(w, http.StatusNotFound, "Unknown job id; it may have expired")
		return
	}
	handlerutil.WriteJSON(w, http.StatusOK, job)
}
