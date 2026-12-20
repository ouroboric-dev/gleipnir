package session

import (
	"testing"
	"time"
)

func TestParseInactivityBounds(t *testing.T) {
	for v, want := range map[string]time.Duration{"30s": 30 * time.Second, "5m": 5 * time.Minute, "1h": time.Hour} {
		d, err := ParseInactivity(v)
		if err != nil || d != want {
			t.Errorf("ParseInactivity(%q) = %v, %v; want %v", v, d, err, want)
		}
	}
	for _, v := range []string{"", "x", "0", "29s", "61m", "1h1s", "-5m"} {
		_, err := ParseInactivity(v)
		want := `inactivity "` + v + `" must be a duration from 30s to 1h0m0s, such as 5m`
		if err == nil || err.Error() != want {
			t.Errorf("ParseInactivity(%q) error = %v; want %q", v, err, want)
		}
	}
}
