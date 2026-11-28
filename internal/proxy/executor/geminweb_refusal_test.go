package executor

import (
	"strings"
	"testing"
)

// The two wordings observed on gemini.google.com for a filter refusal. Both must
// be recognised, or a refusal reaches the client as a normal answer.
func TestGeminiRefusalRecognisesBothSiteWordings(t *testing.T) {
	cases := []string{
		"I can help with all sorts of things, but that request may go against my guidelines.",
		"I can help with many kinds of requests, but it appears this one would go against my guidelines. Is there something else I can try for you?",
		"I'm sorry, but I can't help with that request.",
		"  I CAN HELP, BUT THAT MAY GO AGAINST MY GUIDELINES.  ",
	}
	for _, c := range cases {
		if !geminiRefused(c) {
			t.Fatalf("refusal not recognised: %q", c)
		}
	}
}

// A normal answer must never be mistaken for a refusal; that would turn a valid
// reply into an error.
func TestGeminiRefusalLeavesRealAnswersAlone(t *testing.T) {
	cases := []string{
		"Bohemian Rhapsody menceritakan pengakuan seorang pemuda.",
		"",
		"Kebijakan privasi Google dijelaskan di halaman dukungan.",
		"Here are three follow-up questions you could ask.",
		"Merah, kuning, dan biru.",
	}
	for _, c := range cases {
		if geminiRefused(c) {
			t.Fatalf("valid answer flagged as refusal: %q", c)
		}
	}
}

// The gate must not swallow a short reply, and it must not hold one back either:
// holding a fixed head destroyed streaming, so a normal answer has to stream from
// its first delta.
func TestGeminiReplyGateStreamsANormalAnswer(t *testing.T) {
	g := &geminiReplyGate{}
	var written strings.Builder
	written.WriteString(g.Push("Merah, "))
	written.WriteString(g.Push("kuning, dan biru."))
	tail, refused := g.Finish()
	if refused {
		t.Fatal("valid answer marked as a refusal")
	}
	if written.Len() == 0 {
		t.Fatal("a normal answer was held back instead of streamed")
	}
	if got := written.String() + tail; got != "Merah, kuning, dan biru." {
		t.Fatalf("released text mismatch: %q", got)
	}
}

// A refusal must never be emitted as content, even when it arrives in pieces.
func TestGeminiReplyGateSwallowsRefusal(t *testing.T) {
	g := &geminiReplyGate{}
	var written strings.Builder
	for _, delta := range []string{"I can help with all sorts ", "of things, but that request ", "may go against my guidelines."} {
		written.WriteString(g.Push(delta))
	}
	tail, refused := g.Finish()
	if !refused {
		t.Fatal("refusal was not detected")
	}
	if written.Len() != 0 || tail != "" {
		t.Fatalf("refusal leaked to the client: %q %q", written.String(), tail)
	}
	if !strings.Contains(g.Held(), "guidelines") {
		t.Fatalf("held text must keep the refusal so the error can quote it: %q", g.Held())
	}
	// Deltas after the verdict stay suppressed so the refusal cannot leak late.
	if out := g.Push(" more refusal text"); out != "" {
		t.Fatalf("text after a refusal verdict leaked: %q", out)
	}
}

// Once a long answer passes the probe window, later deltas stream straight
// through without being held again.
func TestGeminiReplyGateStreamsAfterProbeWindow(t *testing.T) {
	g := &geminiReplyGate{}
	long := strings.Repeat("isi jawaban panjang. ", 20)
	out := g.Push(long)
	if out != long {
		t.Fatalf("long answer must be released at once, got %d bytes", len(out))
	}
	if got := g.Push("tambahan"); got != "tambahan" {
		t.Fatalf("later deltas must pass through, got %q", got)
	}
	tail, refused := g.Finish()
	if refused || tail != "" {
		t.Fatalf("decided gate must not re-hold text: tail=%q refused=%v", tail, refused)
	}
}

// The error payload must name the site's own filter, so an operator does not go
// hunting for a session bug that is not there.
func TestGeminiRefusalPayloadNamesTheSiteFilter(t *testing.T) {
	payload := geminiRefusalPayload("I can help, but that may go against my guidelines.")
	for _, want := range []string{"safety filter", "not a router", "content_filter", "guidelines"} {
		if !strings.Contains(payload, want) {
			t.Fatalf("payload missing %q: %s", want, payload)
		}
	}
}
