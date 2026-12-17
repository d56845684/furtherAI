package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
)

// RunPython implements tools.yaml `run_python` (P56): the code goes to the
// sandbox service and its output comes back. The tool is risk: critical, so by
// the time this runs the caller holds an individual grant and has confirmed
// this exact code on screen (approvals.go). The sandbox gets the code and
// nothing else — no token, no subject, no data.
// ponytail: the handler's transaction stays open (idle) for the run, ≤ 15 s;
// a handler kind without a tx if runs get longer.
func RunPython(sandboxURL string) Handler {
	client := &http.Client{Timeout: 15 * time.Second} // sandbox cuts a run at 10 s
	return func(ctx context.Context, _ pgx.Tx, in Invocation) (Result, error) {
		code, _ := in.Args["code"].(string)
		body, _ := json.Marshal(map[string]string{"code": code})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, sandboxURL+"/run", bytes.NewReader(body))
		if err != nil {
			return Result{}, err
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			return Result{}, fmt.Errorf("sandbox: %w", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusTooManyRequests {
			return Result{}, &Failure{"sandbox.busy", "the sandbox is busy, try again shortly", http.StatusTooManyRequests, nil}
		}
		if resp.StatusCode != http.StatusOK {
			return Result{}, fmt.Errorf("sandbox: status %d", resp.StatusCode)
		}
		var out map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			return Result{}, fmt.Errorf("sandbox: %w", err)
		}
		sum := sha256.Sum256([]byte(code))
		// the audit event names what ran by hash; the code itself is on the approval row
		return Result{Data: out, Details: map[string]any{
			"code_sha256": hex.EncodeToString(sum[:]), "code_bytes": len(code),
			"exit_code": out["exit_code"], "timed_out": out["timed_out"], "duration_ms": out["duration_ms"],
		}}, nil
	}
}
