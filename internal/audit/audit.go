// Package audit appends one JSON line per gh-agent invocation to a local log so a
// human can review what agents did.
package audit

import (
	"encoding/json"
	"os"
	"os/user"
	"path/filepath"
	"time"

	"gh-agent/internal/secrets"
)

// Entry is one logged invocation.
type Entry struct {
	Time    string   `json:"time"`
	Command string   `json:"command"`
	Args    []string `json:"args,omitempty"`
	Repo    string   `json:"repo,omitempty"`
	Outcome string   `json:"outcome"` // ok, denied, error
	Detail  string   `json:"detail,omitempty"`
	Cwd     string   `json:"cwd,omitempty"`
	PPID    int      `json:"ppid"`
}

// Path is ~/.local/state/gh-agent/audit.log (or $XDG_STATE_HOME/gh-agent/audit.log).
// When the policy is system-managed, environment variables are ignored and
// the home directory comes from the account database, so a caller can't
// quietly point the log somewhere else.
func Path(system bool) string {
	if !system {
		if x := os.Getenv("XDG_STATE_HOME"); x != "" {
			return filepath.Join(x, "gh-agent", "audit.log")
		}
	}
	home := ""
	if u, err := user.Current(); err == nil {
		home = u.HomeDir
	}
	if home == "" && !system {
		home, _ = os.UserHomeDir()
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".local", "state", "gh-agent", "audit.log")
}

// Log appends e. Likely secrets in arguments are redacted. Failures are
// ignored: auditing must never block the agent.
func Log(system bool, e Entry) {
	p := Path(system)
	if p == "" {
		return
	}
	if e.Time == "" {
		e.Time = time.Now().UTC().Format(time.RFC3339)
	}
	e.PPID = os.Getppid()
	e.Cwd, _ = os.Getwd()
	for i, a := range e.Args {
		a = secrets.RedactAll(a)
		if len(a) > 300 {
			a = a[:300] + "…"
		}
		e.Args[i] = a
	}
	e.Detail = secrets.RedactAll(e.Detail)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return
	}
	f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	line, _ := json.Marshal(e)
	f.Write(append(line, '\n'))
}
