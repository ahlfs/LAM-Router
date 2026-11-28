package webdriver

import (
	"testing"
	"time"
)

// TestKeepForeverLeaseArmsNoRetireTimer proves a lease created with a negative
// idle never schedules a retire. Google ties its session to the browser process
// that signed in, so retiring the window after a quiet spell costs the operator
// a full login even though the profile looks populated on disk.
func TestKeepForeverLeaseArmsNoRetireTimer(t *testing.T) {
	defer CloseShared()

	opts := Options{ProfileDir: t.TempDir()}
	sb := sharedBrowserFor(opts, -1)
	if !sb.noRetire {
		t.Fatal("a negative idle must mark the lease keep-forever")
	}
	sb.touch()

	sb.timerMu.Lock()
	armed := sb.timer
	sb.timerMu.Unlock()
	if armed != nil {
		t.Fatal("a keep-forever lease armed a retire timer")
	}
}

// TestKeepForeverUpgradesExistingLease covers the normal order of events: the
// harvest adopts the signed-in window first, then a request arrives asking for
// the same profile. The request must cancel the window that adoption armed.
func TestKeepForeverUpgradesExistingLease(t *testing.T) {
	defer CloseShared()

	opts := Options{ProfileDir: t.TempDir()}
	first := sharedBrowserFor(opts, 0)
	first.touch()

	first.timerMu.Lock()
	before := first.timer != nil
	first.timerMu.Unlock()
	if !before {
		t.Fatal("a default lease should arm a retire timer")
	}

	second := sharedBrowserFor(opts, -1)
	if second != first {
		t.Fatal("the pool handed back a different lease entry")
	}
	if !second.noRetire {
		t.Fatal("the keep-forever acquire did not upgrade the lease")
	}

	second.timerMu.Lock()
	armed := second.timer
	second.timerMu.Unlock()
	if armed != nil {
		t.Fatal("the upgrade left the retire timer running")
	}
}

// TestDefaultIdleStillRetires guards the other direction: providers that keep
// no session in the browser must still free their memory when idle.
func TestDefaultIdleStillRetires(t *testing.T) {
	defer CloseShared()

	opts := Options{ProfileDir: t.TempDir()}
	sb := sharedBrowserFor(opts, 0)
	if sb.noRetire {
		t.Fatal("a zero idle must not be treated as keep-forever")
	}
	if sb.idle != DefaultSharedIdle {
		t.Fatalf("zero idle gave %s, want %s", sb.idle, DefaultSharedIdle)
	}
	sb.touch()

	sb.timerMu.Lock()
	armed := sb.timer != nil
	sb.timerMu.Unlock()
	if !armed {
		t.Fatal("a default lease did not arm a retire timer")
	}
	// Keep the test free of a live timer firing after it returns.
	sb.timerMu.Lock()
	if sb.timer != nil {
		sb.timer.Stop()
		sb.timer = nil
	}
	sb.timerMu.Unlock()
	_ = time.Now()
}
