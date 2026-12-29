package connector

import (
	"testing"
	"time"
)

// A refused password is tried again at once only the first time, then seldom: EduPage may lock an account.
func TestRefusedWait(t *testing.T) {
	for n, want := range map[int]time.Duration{1: 0, 2: time.Hour, 3: 6 * time.Hour, 40: 6 * time.Hour} {
		if got := refusedWait(n); got != want {
			t.Errorf("refusal %d waits %s, want %s", n, got, want)
		}
	}
}
