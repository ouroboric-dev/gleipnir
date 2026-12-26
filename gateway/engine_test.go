package gateway

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A client that leaves something behind which holds its output open, and may never end, does not hold up who called it.
func TestAClientThatNeverEndsHoldsNobodyUp(t *testing.T) {
	for name, c := range map[string]struct {
		then    string // what the client does once it has left the other process behind
		timeout time.Duration
	}{
		"the caller gives up":                {"wait", 500 * time.Millisecond},
		"the client ends and its pipe stays": {"exit 0", time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			pid := filepath.Join(t.TempDir(), "pid")
			e, _ := fake(t, "sleep 40 &\necho $! >'"+pid+"'\n"+c.then)
			t.Cleanup(func() {
				b, err := os.ReadFile(filepath.Clean(pid))
				if err != nil {
					return
				}
				if n, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && n > 1 {
					_ = syscall.Kill(n, syscall.SIGKILL) // it has ended already when the test failed for time
				}
			})
			ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
			defer cancel()
			start := time.Now()
			_, err := e.run(ctx, "rm", "-f", "made-up")
			if took := time.Since(start); took > 25*time.Second {
				t.Errorf("the call returned after %s", took)
			}
			if err == nil {
				t.Error("no error, though the client's output never closed")
			}
			if c.then == "exit 0" && !errors.Is(err, exec.ErrWaitDelay) {
				t.Errorf("got %v; want the end of the wait for the output", err)
			}
		})
	}
}
