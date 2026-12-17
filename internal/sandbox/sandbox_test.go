package sandbox

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

// sh stands in for python: the bounds under test are the runner's, not the interpreter's.
func TestRunBounds(t *testing.T) {
	t.Setenv("SECRET", "leak")
	r := New([]string{"sh"}, 500*time.Millisecond, t.TempDir())
	ctx := context.Background()

	res, err := r.Run(ctx, `echo "out:$SECRET"; echo err >&2; exit 3`)
	if err != nil || res.ExitCode != 3 || res.Stdout != "out:\n" || res.Stderr != "err\n" || res.TimedOut {
		t.Fatalf("plain run: %+v %v", res, err)
	}
	// a background child keeps the pipe open past the deadline; the group kill ends it
	res, err = r.Run(ctx, `sleep 30 & sleep 30`)
	if err != nil || !res.TimedOut || res.DurationMS > 3000 {
		t.Fatalf("timeout: %+v %v", res, err)
	}
	res, err = r.Run(ctx, `yes aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa | head -c 200000`)
	if err != nil || !res.Truncated || len(res.Stdout) != MaxOutput {
		t.Fatalf("cap: %d %v %v", len(res.Stdout), res.Truncated, err)
	}
	res, _ = r.Run(ctx, `pwd; echo x > ../stray`)
	if !strings.HasPrefix(res.Stdout, r.Dir) {
		t.Fatalf("cwd: %q", res.Stdout)
	}
	if left, _ := os.ReadDir(r.Dir); len(left) != 0 { // the run dir and the file written beside it
		t.Fatalf("%d entries left behind", len(left))
	}
	r.slots <- struct{}{}
	if _, err := r.Run(ctx, `true`); err != ErrBusy {
		t.Fatalf("busy: %v", err)
	}
}
