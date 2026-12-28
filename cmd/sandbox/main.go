// sandbox: executes code for gateway's run_python tool (P56). See internal/sandbox.
package main

import (
	"log"
	"net/http"
	"os"
	"time"

	"github.com/ikala/agent-platform/internal/sandbox"
)

func main() {
	addr := os.Getenv("ADDR")
	if addr == "" {
		addr = ":8080"
	}
	// -I: isolated mode — no PYTHON* variables, no user site-packages, script dir not on sys.path
	r := sandbox.New([]string{"python3", "-I"}, 10*time.Second, "/tmp") // /tmp is the container's tmpfs, the only writable path
	r.Sweep = os.Getpid() == 1                                          // alone in the container's pid namespace; never true on a developer's machine
	srv := &http.Server{Addr: addr, Handler: r.Handler(), ReadHeaderTimeout: 5 * time.Second}
	log.Fatal(srv.ListenAndServe())
}
