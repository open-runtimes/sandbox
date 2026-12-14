package main

import (
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

// envWarmFIFO names the pool's activation FIFO when the pool shim starts the
// agent in a warm pod, before any claim (the orchestrator's
// POOL_SHIM_PREWARM). The agent then lists the image while the pod waits, and
// reads its claim from the FIFO in the shim's place.
const envWarmFIFO = "POOL_SHIM_FIFO"

// activation is what a claim writes to the FIFO: the pool shim's payload.
type activation struct {
	Command     string            `json:"command"`
	Environment map[string]string `json:"environment,omitempty"`
	WorkDir     string            `json:"workDir,omitempty"`
}

// warm lists the image ahead of the claim, waits for the claim, and takes
// on its environment and working directory. It returns the persister that
// listed, nil if the listing failed and start must list again.
//
// A claim that runs a command other than this agent gets what the shim would
// have given it: the agent execs it and does not return.
func warm(log *slog.Logger, fifo string, p *persister) (*persister, error) {
	// Open before listing, and for writing too: the sidecar's open of the
	// write end then succeeds at once, and a claim that arrives during the
	// listing waits in the pipe instead of timing out its open. Holding a
	// write end also means a read waits for the claim instead of ending.
	f, err := os.OpenFile(fifo, os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	if err := p.prepare(); err != nil {
		log.Warn("persist: image not listed ahead of the claim", "error", err)
		p = nil
	}
	log.Info("warm and waiting for a claim", "listed", p != nil)
	var act activation
	if err := json.NewDecoder(f).Decode(&act); err != nil {
		return nil, err
	}
	if !runsSelf(act.Command) {
		if p != nil {
			p.track.close()
		}
		return nil, execActivation(&act)
	}
	if err := os.Unsetenv(envWarmFIFO); err != nil {
		return nil, err
	}
	for k, v := range act.Environment {
		if err := os.Setenv(k, v); err != nil {
			return nil, err
		}
	}
	if act.WorkDir != "" {
		if err := os.Chdir(act.WorkDir); err != nil {
			return nil, err
		}
	}
	return p, nil
}

// runsSelf reports whether a claim's command is this agent, as the
// orchestrator names it by default: its path, with no arguments.
func runsSelf(command string) bool {
	command = strings.TrimSpace(command)
	if command == "" || strings.ContainsAny(command, " \t\n") {
		return false
	}
	self, err := os.Executable()
	if err != nil {
		return false
	}
	if filepath.Clean(command) == filepath.Clean(self) {
		return true
	}
	a, errA := filepath.EvalSymlinks(command)
	b, errB := filepath.EvalSymlinks(self)
	return errA == nil && errB == nil && a == b
}

// execActivation runs another command as the pool shim would: through sh,
// with the claim's environment, replacing this process.
func execActivation(act *activation) error {
	shell, err := exec.LookPath("sh")
	if err != nil {
		shell = "/bin/sh"
	}
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool {
		return strings.HasPrefix(kv, envWarmFIFO+"=")
	})
	for k, v := range act.Environment {
		env = append(env, k+"="+v)
	}
	if act.WorkDir != "" {
		if err := os.Chdir(act.WorkDir); err != nil {
			return err
		}
	}
	err = syscall.Exec(shell, []string{"sh", "-c", act.Command}, env)
	return errors.Join(errors.New("exec the claim's command"), err)
}
