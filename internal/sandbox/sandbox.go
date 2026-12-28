// Package sandbox runs untrusted code handed over by gateway's run_python tool (P56).
// It holds no credentials and decides nothing: authorization, the user's
// confirmation and the audit trail all stay in gateway. Isolation is the
// container's job (compose.yaml `sandbox`: no egress, read-only root, no
// capabilities, memory / pid caps); this package only bounds one run.
//
// ponytail: every run shares one container and the host kernel. Production: one gVisor Pod per run (DESIGN.md P56), same HTTP contract.
package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

const (
	MaxCode   = 20_000 // bytes of source; tools.yaml carries the same bound
	MaxOutput = 64 << 10
)

type Request struct {
	Code string `json:"code"`
}

type Response struct {
	Stdout     string `json:"stdout"`
	Stderr     string `json:"stderr"`
	ExitCode   int    `json:"exit_code"`
	TimedOut   bool   `json:"timed_out"`
	Truncated  bool   `json:"truncated"` // output went past MaxOutput and was cut
	DurationMS int64  `json:"duration_ms"`
}

type Runner struct {
	Cmd     []string      // interpreter + flags; the script path is appended
	Timeout time.Duration // wall clock per run
	Dir     string        // the only writable place; emptied after every run
	// Sweep kills every other process after a run, so one that left its group
	// (setsid, double fork) does not outlive it. Only for a runner that is PID 1
	// of its own container: kill(-1) spares the caller and init, nothing else.
	Sweep bool
	slots chan struct{}
}

// New runs one program at a time: Dir is wiped after each run so nothing a
// program wrote is there for the next one, which only works without overlap.
// ponytail: one slot; throughput comes from one Pod per run, not from more slots here.
func New(cmd []string, timeout time.Duration, dir string) *Runner {
	return &Runner{Cmd: cmd, Timeout: timeout, Dir: dir, slots: make(chan struct{}, 1)}
}

func (r *Runner) wipe() {
	entries, _ := os.ReadDir(r.Dir)
	for _, e := range entries {
		_ = os.RemoveAll(filepath.Join(r.Dir, e.Name()))
	}
}

var ErrBusy = errors.New("sandbox busy")

func (r *Runner) Run(ctx context.Context, code string) (Response, error) {
	select {
	case r.slots <- struct{}{}:
		defer func() { <-r.slots }()
	default:
		return Response{}, ErrBusy
	}
	dir, err := os.MkdirTemp(r.Dir, "run-")
	if err != nil {
		return Response{}, err
	}
	defer r.wipe()
	script := filepath.Join(dir, "main")
	if err := os.WriteFile(script, []byte(code), 0o600); err != nil {
		return Response{}, err
	}

	ctx, cancel := context.WithTimeout(ctx, r.Timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, r.Cmd[0], append(r.Cmd[1:], script)...)
	cmd.Dir = dir
	cmd.Env = []string{"HOME=" + dir, "TMPDIR=" + dir, "PATH=/usr/local/bin:/usr/bin:/bin", "LANG=C.UTF-8"} // nothing inherited
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) } // the whole group, not just the interpreter
	cmd.WaitDelay = time.Second                                                          // a grandchild holding the pipes cannot hang Wait
	out, errOut := &capped{left: MaxOutput}, &capped{left: MaxOutput}
	cmd.Stdout, cmd.Stderr = out, errOut

	start := time.Now()
	runErr := cmd.Run()
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) // background children of a run that exited normally
	}
	if r.Sweep {
		_ = syscall.Kill(-1, syscall.SIGKILL)
	}
	res := Response{Stdout: out.buf.String(), Stderr: errOut.buf.String(), Truncated: out.cut || errOut.cut, DurationMS: time.Since(start).Milliseconds()}
	var ee *exec.ExitError
	switch {
	case ctx.Err() == context.DeadlineExceeded:
		res.TimedOut, res.ExitCode = true, -1
	case errors.As(runErr, &ee):
		res.ExitCode = ee.ExitCode()
	case runErr != nil && !errors.Is(runErr, exec.ErrWaitDelay):
		return Response{}, runErr // interpreter missing etc.: our fault, not the code's
	}
	return res, nil
}

// capped keeps the first `left` bytes and swallows the rest, so a print loop
// costs no memory and the child never blocks on a full pipe.
// The buffer is a named field on purpose: embedded, its ReadFrom would be
// promoted and io.Copy would use it, skipping Write and the cap.
type capped struct {
	buf  bytes.Buffer
	left int
	cut  bool
}

func (c *capped) Write(p []byte) (int, error) {
	n := len(p)
	if len(p) > c.left {
		p, c.cut = p[:c.left], true
	}
	c.left -= len(p)
	c.buf.Write(p)
	return n, nil
}

// Handler serves POST /run. No auth of its own: only gateway shares its network.
func (r *Runner) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	mux.HandleFunc("POST /run", func(w http.ResponseWriter, req *http.Request) {
		var in Request
		if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, MaxCode+1024)).Decode(&in); err != nil || in.Code == "" || len(in.Code) > MaxCode {
			http.Error(w, "code required, at most 20000 bytes", http.StatusBadRequest)
			return
		}
		res, err := r.Run(req.Context(), in.Code)
		if errors.Is(err, ErrBusy) {
			http.Error(w, "busy", http.StatusTooManyRequests)
			return
		}
		if err != nil {
			http.Error(w, "run failed", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(res)
	})
	return mux
}
