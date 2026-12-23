// Command modulo-dbq is the database browser's one-shot helper (6.17). The agent
// runs it with RunOneShot on a project network. It reads one contracts.DbqRequest
// JSON object on stdin, runs it with a least-privilege database login and writes
// JSON lines (contracts.DbqLine) to stdout. It holds the credential for under a
// second and has no filesystem, env or other access. It writes nothing to stderr.
package main

import (
	"fmt"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"

	"github.com/ashis05/modulo/agent/internal/dbq"
)

var version = "dev"

func main() {
	if len(os.Args) > 1 && (os.Args[1] == "version" || os.Args[1] == "--version") {
		fmt.Printf("modulo-dbq %s\n", version)
		return
	}
	// The container has 96 MB.
	debug.SetMemoryLimit(64 << 20)
	debug.SetGCPercent(50)
	abort := make(chan struct{})
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	go func() { <-sig; close(abort) }()
	os.Exit(dbq.Main(os.Stdin, os.Stdout, abort))
}
