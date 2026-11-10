// Package bws fetches one secret from Bitwarden Secrets Manager by running
// the `bws` CLI.
//
// gh-agent expects its GitHub token to live in BWS. Each machine holds only a
// BWS access token for a machine account that can read gh-agent's project, in
// an env file under ~/.config/bws. The GitHub token itself is never written to
// the machine: gh-agent asks `bws` for it on every run and keeps it in memory.
package bws

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Account is the name of gh-agent's BWS machine account on this machine. Its
// access token is read from ~/.config/bws/<Account>.env, the per-account file
// layout bws-agent uses.
const Account = "gh-agent"

// AccessTokenVar is the variable the env file must set.
const AccessTokenVar = "BWS_ACCESS_TOKEN"

const fetchTimeout = 30 * time.Second

// Error is a failure the user can act on. Hint says how.
type Error struct{ Msg, Hint string }

func (e *Error) Error() string { return e.Msg }

// ConfigDir is the directory that holds BWS env files (~/.config/bws).
func ConfigDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "bws"), nil
}

// EnvFile is the env file that holds gh-agent's BWS access token.
func EnvFile() (string, error) {
	dir, err := ConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, Account+".env"), nil
}

// ParseEnv reads the BWS_* assignments from an env file. It accepts the lines
// a shell would source: `export NAME=value` or `NAME=value`, with the value
// optionally wrapped in single or double quotes. Values are taken literally;
// nothing is expanded. Other variables are ignored, so the file cannot change
// anything else about how `bws` runs.
func ParseEnv(data []byte) map[string]string {
	vars := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		name, value, ok := strings.Cut(line, "=")
		if !ok || !strings.HasPrefix(name, "BWS_") || strings.ContainsAny(name, " \t") {
			continue
		}
		value = strings.TrimSpace(value)
		if n := len(value); n >= 2 && (value[0] == '\'' || value[0] == '"') && value[n-1] == value[0] {
			value = value[1 : n-1]
		}
		vars[name] = value
	}
	return vars
}

// Fetch returns the value of the secret named key, using the access token in
// envFile. The access token reaches `bws` through its environment, never its
// arguments, and nothing `bws` prints on stdout is ever put in an error.
func Fetch(ctx context.Context, envFile, key string) (string, error) {
	fi, err := os.Stat(envFile)
	if err != nil {
		return "", fmt.Errorf("reading the BWS env file: %w", err)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return "", &Error{fmt.Sprintf("%s can be read by other users (mode %04o)", envFile, fi.Mode().Perm()), "run: chmod 600 " + envFile}
	}
	data, err := os.ReadFile(envFile)
	if err != nil {
		return "", fmt.Errorf("reading the BWS env file: %w", err)
	}
	vars := ParseEnv(data)
	token := vars[AccessTokenVar]
	if token == "" {
		return "", &Error{envFile + " does not set " + AccessTokenVar, "a human adds the line: export " + AccessTokenVar + "=<this machine's BWS access token>"}
	}
	bwsPath, err := exec.LookPath("bws")
	if err != nil {
		return "", &Error{"the bws CLI is not installed or not on PATH", "a human installs the Bitwarden Secrets Manager CLI (bws-agent's installer does this)"}
	}

	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bwsPath, "--output", "json", "--color", "no", "secret", "list")
	cmd.Env = childEnv(vars)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return "", &Error{"bws did not answer within " + fetchTimeout.String(), "check the network connection and try again"}
		}
		return "", &Error{"bws could not list secrets: " + summarize(stderr.String(), token), "check the access token in " + envFile + " and the network connection"}
	}

	var secrets []struct {
		Key   string `json:"key"`
		Value string `json:"value"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &secrets); err != nil {
		return "", errors.New("bws returned output that is not a JSON list of secrets")
	}
	var values, names []string
	for _, s := range secrets {
		names = append(names, s.Key)
		if s.Key == key {
			values = append(values, s.Value)
		}
	}
	switch {
	case len(values) == 0:
		visible := "it can see no secrets at all"
		if len(names) > 0 {
			sort.Strings(names)
			visible = "it can see: " + strings.Join(names, ", ")
		}
		return "", &Error{"this machine's BWS account has no secret named " + key + " (" + visible + ")", "a human names the secret " + key + " in the BWS project this machine account can read"}
	case len(values) > 1:
		return "", &Error{fmt.Sprintf("this machine's BWS account can see %d secrets named %s", len(values), key), "give the machine account access to only the one project that holds gh-agent's token"}
	case strings.TrimSpace(values[0]) == "":
		return "", &Error{"the BWS secret " + key + " is empty", "a human stores gh-agent's GitHub token in it"}
	}
	return strings.TrimSpace(values[0]), nil
}

// childEnv is this process's environment with every BWS_* variable replaced by
// the env file's, so an inherited token or server URL cannot redirect the
// lookup to a different account.
func childEnv(vars map[string]string) []string {
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "BWS_") {
			env = append(env, kv)
		}
	}
	for name, value := range vars {
		env = append(env, name+"="+value)
	}
	return env
}

// summarize makes bws's stderr fit on one line and removes the access token
// from it, in case bws ever echoes it back.
func summarize(stderr, token string) string {
	text := strings.Join(strings.Fields(strings.ReplaceAll(stderr, token, "[redacted]")), " ")
	if text == "" {
		return "no error message"
	}
	const limit = 300
	if len(text) > limit {
		text = text[:limit] + "…"
	}
	return text
}
