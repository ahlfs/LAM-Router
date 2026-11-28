package webdriver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// A visible window must accept synthetic input, or every browser transport that
// needs to click breaks the moment the window is shown. The click is delivered
// through the DevTools protocol, so it has to land even when the window never
// received OS focus.
func TestVisibleWindowAcceptsClicks(t *testing.T) {
	if !displayAvailable() {
		t.Skip("no display: a visible window cannot start here")
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html><html><body>
<button id="hit" style="width:200px;height:60px" onclick="document.title='clicked'">hit</button>
<input id="box" style="width:200px;height:40px">
</body></html>`))
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	sess, err := Launch(ctx, Options{ProfileDir: t.TempDir(), Visible: true})
	if err != nil {
		t.Fatalf("launch: %v", err)
	}
	defer sess.Close()

	if err := sess.Navigate(ctx, srv.URL, 30*time.Second); err != nil {
		t.Fatalf("navigate: %v", err)
	}
	if err := sess.Click(ctx, "#hit", 15*time.Second); err != nil {
		t.Fatalf("click: %v", err)
	}
	var title string
	if err := sess.EvalInto(ctx, `document.title`, &title); err != nil {
		t.Fatalf("read title: %v", err)
	}
	if title != "clicked" {
		t.Fatalf("the click did not reach the button: title=%q", title)
	}

	if err := sess.FocusElement(ctx, "#box", 15*time.Second); err != nil {
		t.Fatalf("focus: %v", err)
	}
	var focused bool
	if err := sess.EvalInto(ctx, `document.activeElement && document.activeElement.id === 'box'`, &focused); err != nil {
		t.Fatalf("read focus: %v", err)
	}
	if !focused {
		t.Fatal("FocusElement did not move the caret into the field")
	}
	if err := sess.InsertText("hello"); err != nil {
		t.Fatalf("insert text: %v", err)
	}
	var value string
	if err := sess.EvalInto(ctx, `document.getElementById('box').value`, &value); err != nil {
		t.Fatalf("read value: %v", err)
	}
	if value != "hello" {
		t.Fatalf("typed text did not reach the field: %q", value)
	}
}
