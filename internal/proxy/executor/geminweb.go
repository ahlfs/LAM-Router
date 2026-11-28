package executor

// Gemini Web (gemini.google.com) browser-cookie transport.
//
// There is no request to make: the Gemini web client has no public chat
// endpoint a third party can post to. Serving it means driving a real browser —
// seed the account cookies, open /app, type the prompt into the composer,
// press Enter, and read the reply out of the DOM.
//
// Three consequences shape this file:
//   - The reply is captured from `model-response` elements, not from a wire
//     format, so completion is decided by text stability rather than by a
//     terminator event.
//   - "Streaming" is pseudo-streaming: the same DOM poll emits incremental text
//     as the bubble grows.
//   - A page that loads without a composer is a session problem, not a network
//     problem, so those cases are named instead of surfacing as a bare
//     selector timeout.
//
// Ported from 9router open-sse/executors/gemini-web.js (v0.5.123). Only the
// default UI mode is served: upstream's per-model mode switching uses selectors
// its own comments mark as unvalidated, and a wrong click would answer under a
// model label that never ran. Ids whose mode cannot be confirmed are rejected
// with a clear 400 instead.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"lamrouter/internal/proxy"
	"lamrouter/internal/webdriver"
)

const (
	geminiWebURLDefault = "https://gemini.google.com/app"
	// geminiWebAutoModel is the mode /app opens to; it needs no UI switch.
	geminiWebAutoModel = "auto"
	// geminiWebImageModel is served by GenerateGeminiWebImage, not by chat.
	geminiWebImageModel = "gemini-image"

	// The mode picker on the live page. The option ids are build-hashed
	// (only some carry a suffix), so the options are matched by their own
	// label text and never by a fixed data-test-id.
	geminiWebModeButtonSel = `[data-test-id="bard-mode-menu-button"]`
	geminiWebModeOptionSel = `[data-test-id^="bard-mode-option"]`

	geminiWebCookieDomain = ".google.com"

	// The composer is the readiness probe: a page without it cannot answer.
	geminiWebComposerSelector  = ".ql-editor, [contenteditable='true']"
	geminiWebAssistantSelector = "model-response, message-content"
)

// geminiWebMode is one entry of the model picker, with the label text that has
// to appear on the option and then be confirmed as the active mode. The list
// mirrors what gemini.google.com/app actually renders: a single Auto entry plus
// the Gemini 4 families, not per-version model names.
type geminiWebMode struct {
	ID     string
	Marker string // lowercase text the option carries, e.g. "hydrogen"
	Label  string // name shown in the catalog
}

var geminiWebModes = []geminiWebMode{
	{ID: geminiWebAutoModel, Marker: "auto", Label: "Auto (adapts to the request)"},
	{ID: "gemini-4-hydrogen", Marker: "hydrogen", Label: "Gemini 4 Hydrogen (everyday help)"},
	{ID: "gemini-4-neon", Marker: "neon", Label: "Gemini 4 Neon (deeper analysis)"},
	{ID: "gemini-4-carbon", Marker: "carbon", Label: "Gemini 4 Carbon (code & complex work)"},
}

// geminiWebLegacyAlias maps ids an earlier build advertised onto the mode that
// now covers them: "gemini-3.1-pro" was served by leaving the picker alone, which
// is exactly Auto.
var geminiWebLegacyAlias = map[string]string{
	"gemini-3.1-pro": geminiWebAutoModel,
}

// geminiWebResolveMode turns a requested id into the mode to select. The second
// return value is false for an id this transport does not serve.
func geminiWebResolveMode(id string) (geminiWebMode, bool) {
	name := strings.ToLower(strings.TrimSpace(id))
	if alias, ok := geminiWebLegacyAlias[name]; ok {
		name = alias
	}
	for _, m := range geminiWebModes {
		if m.ID == name {
			return m, true
		}
	}
	return geminiWebMode{}, false
}

func geminiWebURL() string {
	if v := strings.TrimSpace(os.Getenv("LAMROUTER_GEMINI_WEB_URL")); v != "" {
		return v
	}
	return geminiWebURLDefault
}

var (
	// Page text that means the account cannot open a chat, not that the
	// selectors moved.
	geminiAppErrorText = regexp.MustCompile(`(?i)something went wrong|try again later|unusual traffic|verify you are human`)
	geminiQuotaText    = regexp.MustCompile(`(?i)used all of your requests|quota will reset|quota exceeded|reached your limit`)
	geminiSignInText   = regexp.MustCompile(`(?i)sign in|log in|create an account|use another account|chat with gemini`)
	// Google's account gates. They look like a page that merely needs a click,
	// but nothing the router can do clears them, so they get their own message
	// instead of the generic "sign in again".
	geminiVerifyText   = regexp.MustCompile(`(?i)verify your account|verify it.s you|confirm it.s you|we need to verify`)
	geminiRefusedText  = regexp.MustCompile(`(?i)couldn.t sign you in|this browser or app may not be secure|account has been disabled`)
	geminiIneligibleTx = regexp.MustCompile(`(?i)not available for your account|gemini apps activity|not available in your country`)
)

// ---- credential ----

// geminiWebCookie normalizes whatever the operator pasted into a Cookie header.
// A bare value is treated as __Secure-1PSID, which is the only cookie that
// identifies the session.
func geminiWebCookie(raw string) string {
	trimmed := strings.TrimSpace(raw)
	trimmed = strings.TrimPrefix(trimmed, "Cookie:")
	trimmed = strings.TrimSpace(trimmed)
	if trimmed == "" {
		return ""
	}
	if !strings.Contains(trimmed, "=") {
		return "__Secure-1PSID=" + trimmed
	}
	return trimmed
}

// geminiWebHasSession reports whether the header carries a non-empty
// __Secure-1PSID, which is what makes a Google session "signed in".
func geminiWebHasSession(header string) bool {
	for _, part := range strings.Split(header, ";") {
		eq := strings.Index(part, "=")
		if eq <= 0 {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(part[:eq]), "__Secure-1PSID") {
			return strings.TrimSpace(part[eq+1:]) != ""
		}
	}
	return false
}

// ---- prompt flattening ----

func geminiContentText(content any) string {
	switch v := content.(type) {
	case string:
		return v
	case []any:
		parts := make([]string, 0, len(v))
		for _, item := range v {
			part, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if fmt.Sprint(part["type"]) == "text" {
				if text, ok := part["text"].(string); ok {
					parts = append(parts, text)
				}
			}
		}
		return strings.Join(parts, " ")
	default:
		return ""
	}
}

// geminiBuildPrompt flattens the message list into the single string typed into
// the composer. The page starts a fresh conversation per request, so history is
// rendered into the prompt instead of being threaded through a conversation id.
//
// A lone user turn is sent verbatim. Anything richer becomes a labelled
// transcript so the model can tell the turns apart.
func geminiBuildPrompt(messages []any) string {
	type turn struct {
		Role string
		Text string
	}
	turns := make([]turn, 0, len(messages))
	for _, raw := range messages {
		msg, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		role := fmt.Sprint(msg["role"])
		if role == "developer" {
			role = "system"
		}
		text := geminiContentText(msg["content"])
		if strings.TrimSpace(text) == "" {
			continue
		}
		turns = append(turns, turn{Role: role, Text: text})
	}
	if len(turns) == 0 {
		return ""
	}

	lastUser := -1
	for i := len(turns) - 1; i >= 0; i-- {
		if turns[i].Role == "user" {
			lastUser = i
			break
		}
	}
	if lastUser < 0 {
		return ""
	}

	systemParts := make([]string, 0, 2)
	priorTurns := make([]string, 0, len(turns))
	for i, t := range turns {
		switch {
		case i == lastUser:
			// Rendered as the current ask below.
		case t.Role == "system":
			systemParts = append(systemParts, t.Text)
		case t.Role == "user":
			priorTurns = append(priorTurns, "User: "+t.Text)
		case t.Role == "assistant":
			priorTurns = append(priorTurns, "Assistant: "+t.Text)
		}
	}
	system := strings.Join(systemParts, "\n\n")
	current := turns[lastUser].Text

	if len(priorTurns) == 0 && system == "" {
		return current
	}
	if len(priorTurns) == 0 {
		return "System:\n" + system + "\n\n" + current
	}

	parts := make([]string, 0, 3)
	if system != "" {
		parts = append(parts, "System:\n"+system)
	}
	parts = append(parts, "Previous conversation:\n"+strings.Join(priorTurns, "\n\n"))
	parts = append(parts, "Current user message:\n"+current)
	return strings.Join(parts, "\n\n")
}

// ---- page scripts ----

var geminiReplyScript = fmt.Sprintf(`(() => {
  const msgs = [...document.querySelectorAll(%s)];
  const last = msgs.length ? (msgs[msgs.length - 1].innerText || '').trim() : '';
  return {
    count: msgs.length,
    lastText: last,
    userCount: document.querySelectorAll('user-query').length,
    generating: !!document.querySelector('[data-test-id="thinking-overlay-content"], button[aria-label*="Stop" i]'),
  };
})()`, webdriverSelectorLiteral(geminiWebAssistantSelector))

// geminiComposerReadScript reports the composer's current text, so a submit can
// be confirmed instead of assumed.
var geminiComposerReadScript = fmt.Sprintf(`(() => {
  const el = document.querySelector(%s);
  return el ? (el.innerText || '') : null;
})()`, webdriverSelectorLiteral(geminiWebComposerSelector))

// geminiComposerClearScript empties the composer.
//
// The editor keeps its text across a navigation that lost the Enter key: a
// prompt typed into a page that was still booting stays in the box, and the
// next request then appends to it. Two prompts in one bubble is what made a
// request answer the previous prompt, so the box is emptied before every send.
var geminiComposerClearScript = fmt.Sprintf(`(() => {
  const el = document.querySelector(%s);
  if (!el) return 'no-composer';
  el.focus();
  const sel = window.getSelection();
  if (!sel) return 'no-selection';
  const range = document.createRange();
  range.selectNodeContents(el);
  sel.removeAllRanges();
  sel.addRange(range);
  const ok = document.execCommand('delete', false, null);
  return ok ? 'cleared' : 'refused';
})()`, webdriverSelectorLiteral(geminiWebComposerSelector))

var geminiImageScript = fmt.Sprintf(`(() => {
  const msgs = [...document.querySelectorAll(%s)];
  const last = msgs.length ? msgs[msgs.length - 1] : null;
  const imgs = last
    ? [...last.querySelectorAll('img')].map((i) => ({
        src: i.currentSrc || i.src || '',
        w: i.naturalWidth || 0,
        h: i.naturalHeight || 0,
      }))
    : [];
  return {
    count: msgs.length,
    generating: !!document.querySelector('[data-test-id="thinking-overlay-content"], button[aria-label*="Stop" i]'),
    images: imgs.filter((i) => i.src && !i.src.includes('gstatic') && i.w > 0),
  };
})()`, webdriverSelectorLiteral(geminiWebAssistantSelector))

// webdriverSelectorLiteral renders a selector as a JS string literal.
func webdriverSelectorLiteral(selector string) string {
	encoded, _ := json.Marshal(selector)
	return string(encoded)
}

// geminiReplyState is one sample of the assistant bubble.
type geminiReplyState struct {
	Count      int    `json:"count"`
	LastText   string `json:"lastText"`
	UserCount  int    `json:"userCount"`
	Generating bool   `json:"generating"`
}

// geminiAppBlocker explains why a loaded page cannot answer, or returns "".
func geminiAppBlocker(sess *webdriver.Session, ctx context.Context) string {
	if n, err := sess.SelectorCount(ctx, geminiWebComposerSelector); err == nil && n > 0 {
		return ""
	}
	text, _ := sess.BodyText(ctx, 2000)
	switch {
	case geminiQuotaText.MatchString(text):
		return "gemini-web: this account has used all of its Gemini requests — wait for the quota reset, or add another account"
	case geminiVerifyText.MatchString(text):
		return "gemini-web: Google asks this account to verify itself before Gemini opens. Finish the verification at accounts.google.com, then log in again"
	case geminiRefusedText.MatchString(text):
		return "gemini-web: Google refused the sign-in for this account (\"couldn't sign you in\" / unsupported browser). Check the account at accounts.google.com, then try again"
	case geminiIneligibleTx.MatchString(text):
		return "gemini-web: Gemini is not enabled for this account. Turn on Gemini Apps Activity for it, then log in again"
	case geminiAppErrorText.MatchString(text):
		return "gemini-web: Gemini refused to open a chat (\"Something went wrong\"). Sign in again, or check that Gemini Apps Activity is enabled for the account"
	}
	loc, _ := sess.Location()
	if geminiSignInText.MatchString(text) || !strings.Contains(loc, "/app") {
		if strings.Contains(loc, "accounts.google.com") {
			return "gemini-web: Google rejected the harvested session and sent the browser back to sign-in. Sign in again inside the Chromium window that the login button opens — a session from your daily browser (Brave, Chrome, Firefox) cannot be read by the router"
		}
		return "gemini-web: the page did not open a chat session (landed on " + loc + ") — sign in again through browser login (the account may also need Gemini Apps Activity enabled)"
	}
	return ""
}

// The signed-out verdict is made from the bootstrap state above: the app's own
// account values are the only positive evidence, because an anonymous Gemini
// session also paints a composer.

// errGeminiSignedOut marks the one failure a cookie seed can repair: the profile
// has no live session, but the stored jar might still carry one. Every other
// failure (navigation, blocker page) is reported as-is.
var errGeminiSignedOut = errors.New("gemini-web: Google served the signed-out Gemini page")

// geminiSignOutGrace is how long a page may still show the guest shell before
// "signed out" is accepted as the answer.
const geminiSignOutGrace = 6 * time.Second

// geminiReadyBudget bounds how long a page may take to apply the stored
// session. A cold start on a slow link outlasts a fixed sample.
const geminiReadyBudget = 40 * time.Second

// geminiQuietBudget bounds how long the app may keep fetching resources after
// the account is known. A turn sent while the shell is still settling is the
// request that used to reach a page whose account context was not loaded yet.
const geminiQuietBudget = 6 * time.Second

// geminiPageState is one sample of the app's own bootstrap data.
//
// The composer is not proof of anything: gemini.google.com answers a guest too.
// The account is proven by the bootstrap values Google writes once the stored
// session was applied — S06Grb holds the signed-in address and SNlM0e the
// request token — so the gate reads those instead of inferring from a missing
// sign-in link, which is also missing during the first paint of a guest page.
type geminiPageState struct {
	Ready     string `json:"ready"`
	Composer  int    `json:"composer"`
	HasEmail  bool   `json:"hasEmail"`
	HasToken  bool   `json:"hasToken"`
	SignIn    int    `json:"signinLink"`
	Banner    bool   `json:"banner"`
	Resources int    `json:"resCount"`
}

// Account reports whether the loaded page belongs to a signed-in address.
func (s geminiPageState) Account() bool { return s.HasEmail && s.HasToken }

var geminiPageStateScript = `(() => {
  const w = window.WIZ_global_data || {};
  return {
    ready: document.readyState,
    composer: document.querySelectorAll(".ql-editor, [contenteditable='true']").length,
    hasEmail: typeof w.S06Grb === 'string' && w.S06Grb.length > 0,
    hasToken: typeof w.SNlM0e === 'string' && w.SNlM0e.length > 0,
    signinLink: document.querySelectorAll('a[href*="ServiceLogin"]').length,
    banner: (document.body.innerText || '').includes('Sign in to save activity'),
    resCount: performance.getEntriesByType('resource').length
  };
})()`

// geminiReadPage samples the bootstrap state. A failed sample is reported as an
// empty page, so the caller keeps waiting instead of trusting a half-built DOM.
func geminiReadPage(sess *webdriver.Session, ctx context.Context) geminiPageState {
	var st geminiPageState
	if err := sess.EvalInto(ctx, geminiPageStateScript, &st); err != nil {
		return geminiPageState{}
	}
	return st
}

// geminiPageQuiet waits until the app stops fetching resources, so a turn is
// never typed into a shell that is still being built. It returns false when the
// account disappeared while waiting, which means the session was dropped.
func geminiPageQuiet(sess *webdriver.Session, ctx context.Context, st geminiPageState) bool {
	last := st.Resources
	stable := 0
	deadline := time.Now().Add(geminiQuietBudget)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return false
		}
		sess.Sleep(ctx, 300*time.Millisecond)
		next := geminiReadPage(sess, ctx)
		if !next.Account() {
			return false
		}
		if next.Composer == 0 {
			return false
		}
		if next.Resources == last {
			stable++
			if stable >= 2 {
				return true
			}
			continue
		}
		stable = 0
		last = next.Resources
	}
	// A page that never goes quiet is not a reason to fail the request: the
	// account is proven, and the submit itself verifies that a turn was made.
	return true
}

// geminiOpenComposer navigates to the app and returns once the composer is
// usable and belongs to a signed-in account, or with the reason it is not.
func geminiOpenComposer(sess *webdriver.Session, ctx context.Context) error {
	if err := sess.Navigate(ctx, geminiWebURL(), 30*time.Second); err != nil {
		return err
	}
	// Readiness is positive evidence, never a timer. The account values appear
	// only after the stored session is applied, so a page that has them has its
	// account loaded; a page that never gets them is a guest, and the grace
	// window only delays that verdict.
	var guestSince time.Time
	deadline := time.Now().Add(geminiReadyBudget)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		st := geminiReadPage(sess, ctx)
		if st.Composer > 0 {
			if st.Account() {
				if geminiPageQuiet(sess, ctx, st) {
					return nil
				}
				continue
			}
			if guestSince.IsZero() {
				guestSince = time.Now()
			}
			if time.Since(guestSince) >= geminiSignOutGrace {
				// A fully loaded page with no guest marker and no account
				// values belongs to an account whose bootstrap keys were
				// renamed; refuse to guess until the page is past the grace
				// window, so a guest banner still has time to paint.
				if st.Ready == "complete" && st.SignIn == 0 && !st.Banner {
					return nil
				}
				// Two different problems share this page: a profile that
				// never held a session, and a session the site ended. Name
				// both, and name the window that can fix it, instead of
				// sending the operator to a security page that may be
				// irrelevant.
				return fmt.Errorf("%w — no account is signed in on this browser. Sign in inside the router's own Chromium window (browser login), not in your daily browser: the session lives in that window, and a cookie copied from elsewhere is not accepted. If the login window did report success and this appears minutes later, the site ended the session on its side, usually behind a security check at accounts.google.com", errGeminiSignedOut)
			}
			if blocker := geminiAppBlocker(sess, ctx); blocker != "" {
				return fmt.Errorf("%s", blocker)
			}
			sess.Sleep(ctx, 400*time.Millisecond)
			continue
		}
		if blocker := geminiAppBlocker(sess, ctx); blocker != "" {
			return fmt.Errorf("%s", blocker)
		}
		if !guestSince.IsZero() {
			guestSince = time.Time{}
		}
		sess.Sleep(ctx, 400*time.Millisecond)
	}
	loc, _ := sess.Location()
	return fmt.Errorf("gemini-web: the app did not finish loading within %s (final URL: %s)", geminiReadyBudget, loc)
}

// seedGeminiCookies is a seam: the regression test swaps it to prove that a
// profile with a live session is never overwritten by the stored jar.
var seedGeminiCookies = func(sess *webdriver.Session, cookies []webdriver.Cookie) error {
	return sess.SeedCookies(cookies)
}

// geminiOpenWithCookie opens the app on the persistent profile first. The
// profile is the browser that signed in, so it still holds the device-bound
// cookies (OSID, __Host-GAPS) Google checks; seeding the stored header on top of
// it overwrites those with a jar from another domain scope and the session dies.
// The stored jar is therefore a fallback for a profile that has no session at
// all — a fresh machine, or a manually pasted cookie.
func geminiOpenWithCookie(sess *webdriver.Session, ctx context.Context, cookie string) error {
	err := geminiOpenComposer(sess, ctx)
	if err == nil {
		return nil
	}
	if !errors.Is(err, errGeminiSignedOut) || strings.TrimSpace(cookie) == "" {
		return err
	}
	cookies := webdriver.ParseCookieHeader(cookie, geminiWebCookieDomain)
	for i := range cookies {
		// Only the session cookies matter, and they must be httpOnly+secure.
		cookies[i].Secure = true
		cookies[i].HTTPOnly = true
	}
	if serr := seedGeminiCookies(sess, cookies); serr != nil {
		return serr
	}
	return geminiOpenComposer(sess, ctx)
}

// geminiSendPrompt types the prompt and submits it, then proves a turn was
// created.
//
// Pressing Enter on a page that is still booting drops the key, and switching
// the model reloads the conversation under the composer. In both cases the text
// can vanish with no turn behind it: the request then waits for a reply that was
// never asked for, and a leftover prompt merges into the next one. The proof is
// the site's own user turn, so the send is retried until one appears.
func geminiSendPrompt(sess *webdriver.Session, ctx context.Context, prompt string, base geminiReplyState) error {
	var lastComposer string
	for attempt := 0; attempt < 2; attempt++ {
		// Focus directly instead of clicking. The composer is a contenteditable
		// with no intrinsic size until it holds text, so a synthesized click has
		// no box to land on and the caret stays on the body.
		if err := sess.FocusElement(ctx, geminiWebComposerSelector, 10*time.Second); err != nil {
			return fmt.Errorf("gemini-web: could not focus the composer: %w", err)
		}
		if err := geminiClearComposer(sess, ctx); err != nil {
			return err
		}
		// One atomic insertion: a per-key sequence would submit the composer at
		// the first newline inside the prompt.
		if err := sess.InsertText(prompt); err != nil {
			return fmt.Errorf("gemini-web: could not type the prompt: %w", err)
		}
		sess.Sleep(ctx, 250*time.Millisecond)
		if err := sess.PressEnter(); err != nil {
			return fmt.Errorf("gemini-web: could not submit the prompt: %w", err)
		}
		if geminiAwaitTurn(sess, ctx, base, 12*time.Second) {
			return nil
		}
		lastComposer, _ = geminiComposerText(sess, ctx)
	}
	return fmt.Errorf("gemini-web: the prompt created no turn after two attempts (the composer now holds %d characters) — the page dropped the submit or reloaded under it, so retrying the request is safe", len(lastComposer))
}

// geminiAwaitTurn reports whether the site recorded a new user turn. A turn is
// the only proof that the prompt was accepted: an empty composer also happens
// when the page reloads and throws the text away.
func geminiAwaitTurn(sess *webdriver.Session, ctx context.Context, base geminiReplyState, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return false
		}
		if geminiReadReplyState(sess, ctx).UserCount > base.UserCount {
			return true
		}
		sess.Sleep(ctx, 250*time.Millisecond)
	}
	return false
}

// geminiClearComposer empties the editor and verifies it is empty, so a stale
// prompt can never ride along with the new one.
func geminiClearComposer(sess *webdriver.Session, ctx context.Context) error {
	if _, err := sess.EvalRaw(ctx, geminiComposerClearScript, 10*time.Second); err != nil {
		return fmt.Errorf("gemini-web: could not clear the composer: %w", err)
	}
	sess.Sleep(ctx, 150*time.Millisecond)
	current, err := geminiComposerText(sess, ctx)
	if err != nil {
		return err
	}
	if strings.TrimSpace(current) != "" {
		return fmt.Errorf("gemini-web: the composer still holds text (%d characters) after clearing it — refuse to add the prompt on top of a stale one", len(current))
	}
	return nil
}

// geminiComposerText reads what the editor currently shows. A null element means
// the page is mid-navigation, which reads as empty.
func geminiComposerText(sess *webdriver.Session, ctx context.Context) (string, error) {
	raw, err := sess.EvalRaw(ctx, geminiComposerReadScript, 10*time.Second)
	if err != nil {
		return "", nil
	}
	var text *string
	if err := json.Unmarshal(raw, &text); err != nil || text == nil {
		return "", nil
	}
	return *text, nil
}

// geminiReadReplyState samples the assistant bubble.
func geminiReadReplyState(sess *webdriver.Session, ctx context.Context) geminiReplyState {
	var st geminiReplyState
	if err := sess.EvalInto(ctx, geminiReplyScript, &st); err != nil {
		// The page is mid-navigation; treat as "nothing yet".
		return geminiReplyState{}
	}
	return st
}

// geminiWaitReply polls until the reply stops growing and reports each new
// chunk through onDelta.
func geminiWaitReply(sess *webdriver.Session, ctx context.Context, base geminiReplyState, onDelta func(string)) (string, error) {
	const (
		pollInterval = 400 * time.Millisecond
		stableDone   = 5
		stableForce  = 20
		// A cold page after a router restart boots the composer before the model
		// answers; 30s cut that first turn off even though the reply did arrive.
		firstToken   = 60 * time.Second
		totalTimeout = 150 * time.Second
	)

	started := time.Now()
	emitted := ""
	last := ""
	stable := 0
	gotFirst := false

	for {
		if err := ctx.Err(); err != nil {
			return emitted, fmt.Errorf("gemini-web: request cancelled")
		}
		elapsed := time.Since(started)
		if elapsed > totalTimeout {
			return emitted, fmt.Errorf("gemini-web: the reply did not finish within %s", totalTimeout)
		}
		if !gotFirst && elapsed > firstToken {
			return emitted, fmt.Errorf("gemini-web: no reply text appeared within %s — the account may be out of quota, or the page is not signed in", firstToken)
		}
		sess.Sleep(ctx, pollInterval)

		st := geminiReadReplyState(sess, ctx)
		text := st.LastText
		// The reply has to belong to the turn this request created. A late
		// answer to an earlier prompt also raises the bubble count, and reading
		// it would return the previous answer as this one.
		if st.UserCount <= base.UserCount {
			continue
		}
		isNew := st.Count > base.Count || (text != "" && text != base.LastText)
		if !isNew || text == "" {
			continue
		}
		gotFirst = true
		if text != last {
			last = text
			stable = 0
		} else {
			stable++
		}
		// Deltas are only emitted once the thinking overlay is gone: interim
		// bubbles ("Searching the web") are replaced wholesale by the answer,
		// and a client must never receive one as content.
		if !st.Generating && text != emitted {
			delta := text
			if strings.HasPrefix(text, emitted) {
				delta = text[len(emitted):]
			}
			if delta != "" {
				emitted = text
				if onDelta != nil {
					onDelta(delta)
				}
			}
		}
		if stable >= stableForce {
			if emitted == "" {
				emitted = text
			}
			return emitted, nil
		}
		if !st.Generating && stable >= stableDone && text == emitted {
			return emitted, nil
		}
	}
}

// geminiRefusalMarkers are the phrases the Gemini web UI uses when its own
// safety filter declines a prompt. They are the model's answer, not a transport
// error, but passing one through as content hides the reason: a client renders
// it as a normal reply and never retries.
//
// Kept narrow on purpose. A wider net (for example "I cannot help") would catch
// legitimate answers that quote or discuss a refusal.
var geminiRefusalMarkers = []string{
	"against my guidelines",
	"go against my guidelines",
	"i can't help with that request",
}

// geminiRefusalOpeners are the ways a canned refusal begins. The gate holds
// text only while it can still become one of these, which is what lets an
// ordinary answer stream from its first token: "Merah," diverges on its first
// character and is released at once.
//
// Keep these as beginnings, not whole sentences. A reply that opens like a
// refusal is still cheap to hold: the marker check decides it within the probe
// window, or the window releases it.
var geminiRefusalOpeners = []string{
	"i can help with",
	"i can't help with",
	"i cannot help with",
	"i'm sorry, but i can't help",
	"i'm sorry, but i cannot help",
}

// geminiRefusalProbeChars is the longest head the gate will ever hold. A reply
// that is still ambiguous after this many characters is not a canned refusal,
// and holding more would delay a legitimate answer for no benefit.
const geminiRefusalProbeChars = 220

// geminiRefusalScanRunes bounds the verdict to the head of a reply.
const geminiRefusalScanRunes = 600

func geminiRefused(text string) bool {
	// Only the head is inspected: a canned refusal is a single short sentence,
	// while a long legitimate answer could quote the phrase further down.
	if r := []rune(text); len(r) > geminiRefusalScanRunes {
		text = string(r[:geminiRefusalScanRunes])
	}
	low := strings.ToLower(text)
	for _, marker := range geminiRefusalMarkers {
		if strings.Contains(low, marker) {
			return true
		}
	}
	return false
}

func geminiRefusalPayload(text string) string {
	enc, _ := json.Marshal(map[string]any{"error": map[string]any{
		"message": fmt.Sprintf("gemini-web: Gemini's own safety filter declined this prompt — this is the model's refusal, not a router, session, or sign-in problem. The site answered: %q. Retry with a different model (for example gemini-web/gemini-4-hydrogen) or rephrase the request.", strings.TrimSpace(text)),
		"type":    "content_filter",
	}})
	return string(enc)
}

func geminiRefusalError(text string) error {
	return &proxy.UpstreamError{StatusCode: http.StatusBadRequest, Body: []byte(geminiRefusalPayload(text))}
}

// geminiReplyGate holds back the head of a streamed reply until a refusal can
// be ruled in or out, so a refusal is never emitted as answer content.
type geminiReplyGate struct {
	held     strings.Builder
	decided  bool
	refused  bool
	released strings.Builder
}

// Push takes one delta and returns the text that may be written to the client.
//
// The head is released as soon as it can no longer become a canned refusal, so
// a normal answer keeps streaming token by token instead of arriving as one
// block after a fixed delay.
func (g *geminiReplyGate) Push(delta string) string {
	if g.decided {
		if g.refused {
			return ""
		}
		return delta
	}
	g.held.WriteString(delta)
	text := g.held.String()
	if geminiRefused(text) {
		g.decided = true
		g.refused = true
		return ""
	}
	if !geminiCouldBeRefusal(text) || g.held.Len() >= geminiRefusalProbeChars {
		g.decided = true
		g.released.WriteString(text)
		return text
	}
	return ""
}

// geminiCouldBeRefusal reports whether text can still turn into one of the
// canned refusals. While it can, the text stays held; once it cannot, holding
// it back would only delay a real answer.
func geminiCouldBeRefusal(text string) bool {
	low := strings.ToLower(strings.TrimLeft(text, " 	\r\n"))
	if low == "" {
		return true
	}
	for _, opener := range geminiRefusalOpeners {
		if strings.HasPrefix(opener, low) || strings.HasPrefix(low, opener) {
			return true
		}
	}
	return false
}

// Finish resolves the verdict for a reply shorter than the probe window and
// returns any text still held back.
func (g *geminiReplyGate) Finish() (string, bool) {
	if g.decided {
		return "", g.refused
	}
	g.decided = true
	text := g.held.String()
	if geminiRefused(text) {
		g.refused = true
		return "", true
	}
	g.released.WriteString(text)
	return text, false
}

// Held returns everything the gate received, which is the refusal text when the
// verdict was a refusal.
func (g *geminiReplyGate) Held() string { return g.held.String() }

// geminiChunk renders one OpenAI streaming chunk.
func geminiChunk(id, model string, created int64, delta map[string]any, finish any) string {
	chunk := map[string]any{
		"id":      id,
		"object":  "chat.completion.chunk",
		"created": created,
		"model":   model,
		"choices": []map[string]any{{
			"index":         0,
			"delta":         delta,
			"finish_reason": finish,
			"logprobs":      nil,
		}},
	}
	encoded, err := json.Marshal(chunk)
	if err != nil {
		return ""
	}
	return "data: " + string(encoded) + "\n\n"
}

func geminiBadRequest(msg string) error {
	encoded, _ := json.Marshal(map[string]any{"error": map[string]any{
		"message": msg, "type": "invalid_request_error", "code": "unsupported_control_for_provider",
	}})
	return &proxy.UpstreamError{StatusCode: http.StatusBadRequest, Body: encoded}
}

// ForwardGeminiWeb serves /v1/chat/completions for gemini-web.
func ForwardGeminiWeb(w http.ResponseWriter, req *Request) error {
	ctx := req.Ctx
	if ctx == nil {
		ctx = context.Background()
	}

	var body struct {
		Model           string `json:"model"`
		Messages        []any  `json:"messages"`
		Tools           []any  `json:"tools"`
		Functions       []any  `json:"functions"`
		ReasoningEffort string `json:"reasoning_effort"`
		ToolChoice      any    `json:"tool_choice"`
	}
	if err := json.Unmarshal(req.Body, &body); err != nil {
		return geminiBadRequest("gemini-web: invalid JSON body")
	}

	// The page has no field for a tool contract and no thinking-budget control,
	// so those requests are refused instead of being answered around.
	if len(body.Tools) > 0 {
		return geminiBadRequest("gemini-web: OpenAI function tools are not supported — this transport types a prompt into the Gemini web UI, which has no tool contract")
	}
	if len(body.Functions) > 0 {
		return geminiBadRequest("gemini-web: legacy function tools are not supported by this transport")
	}
	if effort := strings.ToLower(strings.TrimSpace(body.ReasoningEffort)); effort != "" && effort != "none" && effort != "minimal" {
		return geminiBadRequest("gemini-web: reasoning_effort is not supported — the Gemini web UI has no thinking-budget control to set. Remove it, or route to a reasoning-capable model")
	}
	if forcingToolChoice(body.ToolChoice) {
		return geminiBadRequest("gemini-web: tool_choice cannot force a tool call — this transport has no native tool support")
	}

	// The persistent browser profile is the credential for this transport: the
	// sign-in happens in the router's own Chromium window, and Google rejects a
	// jar that is replayed into a profile from another process. A connection
	// therefore needs no stored cookie at all, and demanding one blocked a
	// profile that was already signed in.
	cookie := geminiWebCookie(req.APIKey)
	if cookie != "" && !geminiWebHasSession(cookie) {
		reqErr, _ := json.Marshal(map[string]any{"error": map[string]any{
			"message": "gemini-web: the stored credential has no __Secure-1PSID, so it cannot sign anything in. Clear the key and use browser login, which signs in inside the router's own Chromium window.",
			"type":    "invalid_request_error",
		}})
		return &proxy.UpstreamError{StatusCode: http.StatusBadRequest, Body: reqErr}
	}

	model := strings.TrimSpace(body.Model)
	if model == "" {
		model = strings.TrimSpace(req.ModelName)
	}
	if model == "" {
		model = geminiWebAutoModel
	}
	// gemini-image is advertised in the same catalog as the chat modes, so it
	// reaches this handler too. It is served by GenerateGeminiWebImage; answer
	// with the path that works instead of rejecting it against the mode list.
	if strings.ToLower(strings.TrimSpace(model)) == geminiWebImageModel {
		return geminiBadRequest("gemini-web: \"gemini-image\" draws images and is not a chat model. Send it to /v1/images/generations instead.")
	}
	mode, ok := geminiWebResolveMode(model)
	if !ok {
		return geminiBadRequest(fmt.Sprintf(
			"gemini-web: \"%s\" is not one of the modes this transport serves (%s). The list mirrors the model picker at gemini.google.com/app",
			model, strings.Join(GeminiWebModelIDs(), ", ")))
	}

	prompt := geminiBuildPrompt(body.Messages)
	if strings.TrimSpace(prompt) == "" {
		return geminiBadRequest("gemini-web: no user message to send")
	}

	// -1 keeps the leased window alive: Gemini's session dies with the browser
	// that signed in, so an idle retire would force a fresh login.
	sess, release, err := webdriver.AcquireShared(ctx, geminiLaunchOpts(), -1)
	if err != nil {
		enc, _ := json.Marshal(map[string]any{"error": map[string]any{"message": err.Error(), "type": "configuration_error"}})
		return &proxy.UpstreamError{StatusCode: http.StatusServiceUnavailable, Body: enc}
	}
	defer release()

	if err := geminiOpenWithCookie(sess, ctx, cookie); err != nil {
		return geminiUpstreamFailure(err)
	}
	if err := geminiSelectMode(sess, ctx, mode); err != nil {
		return geminiBadRequest(err.Error())
	}
	base := geminiReadReplyState(sess, ctx)
	if err := geminiSendPrompt(sess, ctx, prompt, base); err != nil {
		return geminiUpstreamFailure(err)
	}

	created := time.Now().Unix()
	chunkID := "chatcmpl-gwe-" + dsRandomHex(6)

	if !req.IsStream {
		text, werr := geminiWaitReply(sess, ctx, base, nil)
		if werr != nil {
			return geminiUpstreamFailure(werr)
		}
		if geminiRefused(text) {
			return geminiRefusalError(text)
		}
		if strings.TrimSpace(text) == "" {
			return &proxy.UpstreamError{StatusCode: http.StatusBadGateway, Body: []byte(`{"error":{"message":"gemini-web: the page produced no reply text","type":"upstream_error"}}`)}
		}
		out := map[string]any{
			"id":      chunkID,
			"object":  "chat.completion",
			"created": created,
			"model":   model,
			"choices": []map[string]any{{
				"index":         0,
				"message":       map[string]any{"role": "assistant", "content": text},
				"finish_reason": "stop",
				"logprobs":      nil,
			}},
			"usage": map[string]any{
				"prompt_tokens":     len(prompt) / 4,
				"completion_tokens": len(text) / 4,
				"total_tokens":      (len(prompt) + len(text)) / 4,
			},
		}
		encoded, _ := json.Marshal(out)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(encoded)
		return nil
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	_, _ = io.WriteString(w, geminiChunk(chunkID, model, created, map[string]any{"role": "assistant"}, nil))
	if flusher != nil {
		flusher.Flush()
	}

	gate := &geminiReplyGate{}
	writeDelta := func(delta string) {
		_, _ = io.WriteString(w, geminiChunk(chunkID, model, created, map[string]any{"content": delta}, nil))
		if flusher != nil {
			flusher.Flush()
		}
	}

	_, werr := geminiWaitReply(sess, ctx, base, func(delta string) {
		if out := gate.Push(delta); out != "" {
			writeDelta(out)
		}
	})
	if tail, refused := gate.Finish(); refused {
		_, _ = io.WriteString(w, "data: "+geminiRefusalPayload(gate.Held())+"\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		return nil
	} else if tail != "" {
		writeDelta(tail)
	}
	if werr != nil {
		encodedErr, _ := json.Marshal(map[string]any{"error": map[string]any{"message": werr.Error(), "type": "upstream_error"}})
		_, _ = io.WriteString(w, "data: "+string(encodedErr)+"\n\n")
	}
	_, _ = io.WriteString(w, geminiChunk(chunkID, model, created, map[string]any{}, "stop"))
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
	if flusher != nil {
		flusher.Flush()
	}
	return nil
}

// geminiUpstreamFailure classifies a browser-flow error: a page/session problem
// is a 400 so the fallback layer does not retry it as a transient 5xx, while an
// unreachable host stays a 502.
func geminiUpstreamFailure(err error) error {
	msg := err.Error()
	status := http.StatusBadGateway
	low := strings.ToLower(msg)
	switch {
	case strings.Contains(low, "browser: launch"):
		status = http.StatusServiceUnavailable
	case strings.Contains(low, "signed-out gemini page"),
		strings.Contains(low, "not signed in"),
		strings.Contains(low, "did not open a chat session"),
		strings.Contains(low, "composer did not appear"),
		strings.Contains(low, "out of"),
		strings.Contains(low, "refused to open"),
		strings.Contains(low, "could not focus"),
		strings.Contains(low, "could not type"),
		strings.Contains(low, "could not submit"),
		strings.Contains(low, "no reply text appeared"):
		status = http.StatusBadRequest
	}
	encoded, _ := json.Marshal(map[string]any{"error": map[string]any{"message": msg, "type": "upstream_error"}})
	return &proxy.UpstreamError{StatusCode: status, Body: encoded}
}

// geminiBlocked is the "verify your account" wall Google serves when it will not
// let the account use Gemini, kept in one place because the wording is what the
// operator needs to act on.
func geminiBlocked(reason string) string {
	return "gemini-web: Google refused this account — " + reason
}

// ProfileIsCredential reports providers whose sign-in lives in the router's own
// browser profile rather than in a stored credential. For these, an empty
// apiKey is not a reason to skip the connection: the profile is what signs the
// request in, and demanding a stored copy is what produced dead sessions.
func ProfileIsCredential(provider string) bool {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "gemini-web":
		return true
	}
	return false
}

// GeminiWebModelIDs returns the ids this transport serves: one id per entry of
// the live model picker, plus the image id.
func GeminiWebModelIDs() []string {
	ids := make([]string, 0, len(geminiWebModes)+1)
	for _, m := range geminiWebModes {
		ids = append(ids, m.ID)
	}
	return append(ids, geminiWebImageModel)
}

// geminiSelectableModes lists the ids every account can switch to, for an error
// that has to name a working alternative.
func geminiSelectableModes() string {
	ids := make([]string, 0, len(geminiWebModes))
	for _, m := range geminiWebModes {
		ids = append(ids, m.ID)
	}
	return strings.Join(ids, ", ")
}

// geminiOptionLabels lists the picker entries the page currently renders, two
// lines of each, so a missing mode reports what the account actually offers
// instead of a guess about why.
func geminiOptionLabels(ctx context.Context, sess *webdriver.Session) string {
	expr := `(() => [...document.querySelectorAll('[data-test-id^="bard-mode-option"]')]
  .map(o => (o.innerText || '').split('\n').map(s => s.trim()).filter(Boolean).slice(0, 2).join(' / '))
  .filter(Boolean))()`
	var labels []string
	if err := sess.EvalInto(ctx, expr, &labels); err != nil || len(labels) == 0 {
		return "none rendered"
	}
	return strings.Join(labels, " | ")
}

// geminiSelectMode switches the page to m and then reads the picker back. A
// click that landed is not proof: only an option that reports itself checked, or
// a picker button that shows the mode, counts as confirmed. Anything else fails
// with the reason, so a reply is never labeled with a mode that did not run.
func geminiSelectMode(sess *webdriver.Session, ctx context.Context, m geminiWebMode) error {
	if m.ID == geminiWebAutoModel {
		return nil
	}

	if err := sess.Click(ctx, geminiWebModeButtonSel, 10*time.Second); err != nil {
		return fmt.Errorf("gemini-web: could not open the model picker: %w", err)
	}
	if err := sess.WaitSelector(ctx, geminiWebModeOptionSel, 10*time.Second); err != nil {
		return fmt.Errorf("gemini-web: the model picker showed no options: %w", err)
	}

	clickExpr := fmt.Sprintf(`(() => {
  const want = %q;
  const opts = [...document.querySelectorAll('[data-test-id^="bard-mode-option"]')];
  const hit = opts.find(o => (o.innerText || '').toLowerCase().includes(want));
  if (!hit) return false;
  hit.click();
  return true;
})()`, m.Marker)
	var clicked bool
	if err := sess.EvalInto(ctx, clickExpr, &clicked); err != nil {
		return fmt.Errorf("gemini-web: could not read the model picker: %w", err)
	}
	if !clicked {
		return fmt.Errorf("gemini-web: the model picker has no %q option. The picker currently offers: %s. Google renders a different list per account and plan, so this mode is not available on the signed-in account",
			m.ID, geminiOptionLabels(ctx, sess))
	}

	// Read-back loop. The option keeps its data-test-id after the menu closes,
	// so the checked state is the primary signal and the button label is the
	// fallback for a build that re-renders the list.
	readExpr := fmt.Sprintf(`(() => {
  const want = %q;
  const opts = [...document.querySelectorAll('[data-test-id^="bard-mode-option"]')];
  const hit = opts.find(o => (o.innerText || '').toLowerCase().includes(want));
  if (hit && hit.getAttribute('aria-checked') === 'true') return true;
  if (hit && (hit.className || '').toString().includes('selected')) return true;
  const btn = document.querySelector('[data-test-id="bard-mode-menu-button"]');
  if (!btn) return false;
  return (btn.innerText || '').toLowerCase().includes(want);
})()`, m.Marker)

	deadline := time.Now().Add(8 * time.Second)
	for {
		var confirmed bool
		if err := sess.EvalInto(ctx, readExpr, &confirmed); err == nil && confirmed {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("gemini-web: %q is listed in the picker but Google refused to select it — the mode is plan-gated for the signed-in account, not a broken session. Use a mode this plan serves: %s", m.ID, geminiSelectableModes())
		}
		sess.Sleep(ctx, 400*time.Millisecond)
	}
}

// geminiLaunchOpts binds the browser to the profile the harvester signed in
// with. Google ties a session to the profile that created it: a jar copied into
// a throwaway profile is refused, while the same jar keeps working where it was
// issued.
//
// Visible is set on purpose. The harvest window is visible, so a headless chat
// window is a different browser: it sends "HeadlessChrome" and no client-hint
// brands, which Google answers by dropping the session. Gemini therefore opens
// the same kind of window that signed in.
func geminiLaunchOpts() webdriver.Options {
	dir, err := webdriver.PersistentProfileDir()
	if err != nil {
		return webdriver.Options{Visible: true, Persist: true, Offscreen: true, Nested: true}
	}
	// Persist: the signed-in Chromium is the session. Google refuses the same
	// jar replayed from another process, so requests attach to the window that
	// logged in instead of starting their own.
	//
	// Offscreen keeps that window out of the operator's way. It must stay a
	// real window rather than a hidden one: the page and Google both treat a
	// hidden window differently, and the session dies.
	//
	// Nested puts the window on a screen of its own, which is one window of
	// the real desktop. Hiding that one window is what actually takes the
	// browser off the screen: a window manager refuses to park a window off a
	// desktop that has several monitors.
	return webdriver.Options{ProfileDir: dir, Visible: true, Persist: true, Offscreen: true, Nested: true}
}

// ProbeGeminiWeb checks that the cookie opens a chat session without spending a
// generation: it launches the browser, opens /app, and looks for the composer.
func ProbeGeminiWeb(ctx context.Context, cookie string) error {
	header := geminiWebCookie(cookie)
	if !geminiWebHasSession(header) {
		return fmt.Errorf("gemini-web: the cookie does not carry __Secure-1PSID")
	}
	// -1 keeps the leased window alive: Gemini's session dies with the browser
	// that signed in, so an idle retire would force a fresh login.
	sess, release, err := webdriver.AcquireShared(ctx, geminiLaunchOpts(), -1)
	if err != nil {
		return err
	}
	defer release()

	if err := geminiOpenWithCookie(sess, ctx, header); err != nil {
		return err
	}
	return nil
}

// ---- image generation ----

// geminiImagePrompt wraps the ask so the web UI generates an image instead of
// describing one.
func geminiImagePrompt(prompt, size string) string {
	if strings.TrimSpace(size) != "" {
		return fmt.Sprintf("Generate an image (aspect ratio %s): %s", size, prompt)
	}
	return "Generate an image: " + prompt
}

type geminiImageCandidate struct {
	Src string `json:"src"`
	W   int    `json:"w"`
	H   int    `json:"h"`
}

type geminiImageState struct {
	Count      int                    `json:"count"`
	Generating bool                   `json:"generating"`
	Images     []geminiImageCandidate `json:"images"`
}

// GeminiWebMediaResult is one generated image.
type GeminiWebMediaResult struct {
	Bytes []byte
	Mime  string
}

// GenerateGeminiWebImage asks the Gemini web UI for an image and reads the
// rendered result back out of the page.
func GenerateGeminiWebImage(ctx context.Context, cookie, prompt, size string) (*GeminiWebMediaResult, error) {
	header := geminiWebCookie(cookie)
	// The persistent profile is the credential, exactly as in the chat path, so
	// an empty stored credential must still be able to draw. Only a credential
	// that exists but cannot sign in is refused.
	if header != "" && !geminiWebHasSession(header) {
		return nil, fmt.Errorf("gemini-web: the stored credential has no __Secure-1PSID, so it cannot sign anything in. Clear the key and use browser login.")
	}
	if strings.TrimSpace(prompt) == "" {
		return nil, fmt.Errorf("gemini-web: prompt is required for image generation")
	}

	// -1 keeps the leased window alive: Gemini's session dies with the browser
	// that signed in, so an idle retire would force a fresh login.
	sess, release, err := webdriver.AcquireShared(ctx, geminiLaunchOpts(), -1)
	if err != nil {
		return nil, err
	}
	defer release()

	if err := geminiOpenWithCookie(sess, ctx, header); err != nil {
		return nil, err
	}
	base := geminiReadReplyState(sess, ctx)
	if err := geminiSendPrompt(sess, ctx, geminiImagePrompt(prompt, size), base); err != nil {
		return nil, err
	}

	const (
		pollInterval = time.Second
		totalTimeout = 150 * time.Second
		firstSign    = 30 * time.Second
		minEdge      = 100
	)
	started := time.Now()
	sawActivity := false
	for {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("gemini-web: request cancelled")
		}
		elapsed := time.Since(started)
		if elapsed > totalTimeout {
			return nil, fmt.Errorf("gemini-web: image generation did not finish within %s", totalTimeout)
		}
		sess.Sleep(ctx, pollInterval)

		var st geminiImageState
		if err := sess.EvalInto(ctx, geminiImageScript, &st); err != nil {
			continue
		}
		if st.Count > 0 || st.Generating {
			sawActivity = true
		}
		if !sawActivity && elapsed > firstSign {
			return nil, fmt.Errorf("gemini-web: no sign of activity from the page — the account may be out of quota, or not signed in")
		}
		ready := make([]geminiImageCandidate, 0, len(st.Images))
		for _, img := range st.Images {
			if img.W >= minEdge && img.H >= minEdge {
				ready = append(ready, img)
			}
		}
		if len(ready) > 0 && !st.Generating {
			target := ready[len(ready)-1]
			b64, mime, ferr := sess.PageCanvasBase64(ctx, target.Src)
			if ferr != nil {
				b64, mime, ferr = sess.PageFetchBase64(ctx, target.Src)
			}
			if ferr != nil {
				return nil, fmt.Errorf("gemini-web: could not read the generated image: %w", ferr)
			}
			bytes, derr := webdriver.DecodeBase64(b64)
			if derr != nil {
				return nil, fmt.Errorf("gemini-web: could not decode the generated image: %w", derr)
			}
			if mime == "" {
				mime = "image/png"
			}
			return &GeminiWebMediaResult{Bytes: bytes, Mime: mime}, nil
		}
	}
}

// forcingToolChoice reports a tool_choice that demands a call.
func forcingToolChoice(choice any) bool {
	switch v := choice.(type) {
	case string:
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "required", "any":
			return true
		}
	case map[string]any:
		switch strings.ToLower(fmt.Sprint(v["type"])) {
		case "function", "tool", "any":
			return true
		}
	}
	return false
}
