package webdriver

// A shared browser keeps one Chromium alive between requests instead of
// launching a fresh process per turn. Two problems follow from the per-request
// launch: every chat pops a window on the operator's desktop, and the site sees
// its session arrive from a new browser process each time, which is exactly the
// shape of a stolen cookie. A lease fixes both: the window opens once and the
// session keeps the browser that created it.
//
// The lease is serialised on purpose. One browser holds one page, so two
// concurrent requests against the same lease would type into the same composer.

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// DefaultSharedIdle is how long a leased browser survives without a request.
// Long enough to cover a conversation, short enough that an idle router does not
// sit on a few hundred megabytes.
const DefaultSharedIdle = 10 * time.Minute

type sharedBrowser struct {
	opts Options
	idle time.Duration

	// noRetire keeps the browser alive until the process or the machine ends.
	// A site that ties its session to the browser instance — Google does — has
	// no recovery once that window closes: the on-disk profile is not enough to
	// sign a new process in, so every retire costs the operator a fresh login.
	noRetire bool

	mu   sync.Mutex // guards sess
	sess *Session
	use  sync.Mutex // held while a request drives the page

	timerMu sync.Mutex
	timer   *time.Timer
	last    time.Time
}

var (
	sharedMu   sync.Mutex
	sharedPool = map[string]*sharedBrowser{}
)

func sharedKey(opts Options) string {
	return fmt.Sprintf("%s|%t|%s", opts.ProfileDir, opts.Visible, opts.UserAgent)
}

// sharedBrowserFor returns the lease entry for opts. An idle below zero means
// the caller cannot survive a retire, so the browser is kept for good; zero
// means the default window.
func sharedBrowserFor(opts Options, idle time.Duration) *sharedBrowser {
	keepForever := idle < 0
	if idle <= 0 {
		idle = DefaultSharedIdle
	}
	key := sharedKey(opts)
	sharedMu.Lock()
	defer sharedMu.Unlock()
	sb, ok := sharedPool[key]
	if !ok {
		sb = &sharedBrowser{opts: opts, idle: idle, noRetire: keepForever}
		sharedPool[key] = sb
		return sb
	}
	if keepForever && !sb.noRetire {
		sb.noRetire = true
		sb.timerMu.Lock()
		if sb.timer != nil {
			sb.timer.Stop()
			sb.timer = nil
		}
		sb.timerMu.Unlock()
	}
	return sb
}

// AcquireShared returns the leased browser for opts and a release function the
// caller must call when it is done with the page. The browser is launched on
// first use and reused afterwards; release never closes it.
func AcquireShared(ctx context.Context, opts Options, idle time.Duration) (*Session, func(), error) {
	sb := sharedBrowserFor(opts, idle)

	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	sb.use.Lock()
	if err := sb.ready(ctx); err != nil {
		sb.use.Unlock()
		return nil, nil, err
	}
	sb.touch()
	return sb.sess, func() {
		sb.touch()
		sb.use.Unlock()
	}, nil
}

// ready launches the browser if it is missing or no longer answers. A dead
// lease is common: the operator may have closed the window by hand.
func (sb *sharedBrowser) ready(ctx context.Context) error {
	sb.mu.Lock()
	defer sb.mu.Unlock()

	if sb.sess != nil {
		if _, err := sb.sess.EvalRaw(ctx, "1", 5*time.Second); err == nil {
			return nil
		}
		sb.sess.Close()
		sb.sess = nil
	}
	sess, err := Launch(ctx, sb.opts)
	if err != nil {
		return err
	}
	sb.sess = sess
	return nil
}

func (sb *sharedBrowser) touch() {
	sb.timerMu.Lock()
	defer sb.timerMu.Unlock()
	sb.last = time.Now()
	if sb.timer != nil {
		sb.timer.Stop()
		sb.timer = nil
	}
	if sb.noRetire {
		return
	}
	sb.timer = time.AfterFunc(sb.idle, sb.retire)
}

// retire closes the browser once it has been idle for a full window. A request
// that arrives in the meantime pushes the deadline out, so a slow turn is never
// cut off mid-flight.
func (sb *sharedBrowser) retire() {
	sb.timerMu.Lock()
	if sb.noRetire || time.Since(sb.last) < sb.idle {
		sb.timerMu.Unlock()
		return
	}
	sb.timerMu.Unlock()

	sb.mu.Lock()
	sess := sb.sess
	sb.sess = nil
	sb.mu.Unlock()

	if sess != nil {
		sess.Close()
	}
}

// CloseShared drops every leased browser. The harvester calls it before it
// opens the profile itself: two Chromium processes cannot own one profile at
// the same time, and the harvest must be the one that holds it.
func CloseShared() {
	sharedMu.Lock()
	pool := sharedPool
	sharedPool = map[string]*sharedBrowser{}
	sharedMu.Unlock()

	for _, sb := range pool {
		sb.timerMu.Lock()
		if sb.timer != nil {
			sb.timer.Stop()
			sb.timer = nil
		}
		sb.timerMu.Unlock()

		sb.mu.Lock()
		sess := sb.sess
		sb.sess = nil
		sb.mu.Unlock()
		if sess != nil {
			sess.Close()
		}
	}
}

// AdoptShared takes ownership of a browser that the caller launched itself and
// makes it the leased browser for opts. Requests then drive the very process
// that signed in, which is the only reliable way to keep a session that the
// site ties to one browser instance: closing the window and replaying the jar
// into a new process is what Google refuses.
//
// The caller must not cancel browserCtx or call cleanup afterwards; the lease
// owns them and closes them on retire or CloseShared.
func AdoptShared(opts Options, browserCtx context.Context, cleanup func()) *Session {
	// Detach from the caller's context: the harvest runs inside a job whose
	// context is cancelled the moment the credential is returned, and a
	// cancelled browserCtx makes every later chromedp call fail. The browser
	// process outlives that job, so its control channel must as well —
	// otherwise the lease sees a dead session and relaunches into a profile
	// that is still locked ("Opening in existing browser session").
	browserCtx = context.WithoutCancel(browserCtx)
	sess := &Session{browserCtx: browserCtx, cancel: cleanup}
	// The adopted browser draws into the nested desktop when one is running,
	// so parking it hides that window rather than moving its own.
	sess.nested = nestedRunning()
	// -1: the process that signed in is the credential. Retiring it would end
	// the session, so this lease outlives any idle window.
	sb := sharedBrowserFor(opts, -1)

	sb.mu.Lock()
	if sb.sess != nil {
		// A live lease already owns this profile; the extra browser cannot be
		// used and would keep the profile locked.
		sb.mu.Unlock()
		sess.Close()
		return sb.sess
	}
	sb.sess = sess
	sb.mu.Unlock()

	// The sign-in is done, so the window has no viewer left. Parking it keeps
	// the session's process alive without leaving a stray window on the
	// desktop for the life of the machine.
	parkOffscreen(sess, opts)

	sb.touch()
	return sess
}
