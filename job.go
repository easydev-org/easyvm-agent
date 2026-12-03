package main

// Job is one `exec` the agent is running or has finished. Output is held until read once (job wait /
// exec_status), then dropped so an agent cannot grow with the host's command history.

import (
	"os/exec"
	"sync"
)

type Job struct {
	cmd *exec.Cmd

	mu     sync.Mutex
	done   chan struct{}
	code   int
	stdout []byte
	stderr []byte
}
