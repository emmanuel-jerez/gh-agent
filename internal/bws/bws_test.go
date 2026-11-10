package bws

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	fakeAccessToken = "0.fake-access-token.CANARY"
	fakeSecretValue = "github_pat_FAKE_VALUE_CANARY"
)

// fakeBWS puts a stand-in `bws` first on PATH. It records its arguments and
// the access token it was given, then prints stdout and exits with code.
func fakeBWS(t *testing.T, stdout, stderr string, code int) (record string) {
	t.Helper()
	dir := t.TempDir()
	record = filepath.Join(dir, "record")
	script := "#!/bin/sh\n" +
		"printf 'args=%s\\ntoken=%s\\nserver=%s\\n' \"$*\" \"$BWS_ACCESS_TOKEN\" \"${BWS_SERVER_URL:-}\" > '" + record + "'\n" +
		"cat '" + filepath.Join(dir, "stdout") + "'\n" +
		"cat '" + filepath.Join(dir, "stderr") + "' >&2\n" +
		"exit " + string(rune('0'+code)) + "\n"
	for name, content := range map[string]string{"stdout": stdout, "stderr": stderr} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "bws"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return record
}

func writeEnvFile(t *testing.T, content string, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "gh-agent.env")
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func secretsJSON(pairs ...string) string {
	var items []string
	for i := 0; i+1 < len(pairs); i += 2 {
		items = append(items, `{"id":"x","key":"`+pairs[i]+`","value":"`+pairs[i+1]+`","note":""}`)
	}
	return "[" + strings.Join(items, ",") + "]"
}

func TestParseEnv(t *testing.T) {
	vars := ParseEnv([]byte(strings.Join([]string{
		"# comment",
		"",
		"export BWS_ACCESS_TOKEN='single quoted'",
		`BWS_SERVER_URL="https://vault.example.test"`,
		"  export BWS_PROFILE=plain  ",
		"PATH=/tmp/evil",
		"export NODE_OPTIONS=--require=/tmp/evil.js",
		"not an assignment",
	}, "\n")))
	want := map[string]string{
		"BWS_ACCESS_TOKEN": "single quoted",
		"BWS_SERVER_URL":   "https://vault.example.test",
		"BWS_PROFILE":      "plain",
	}
	if len(vars) != len(want) {
		t.Fatalf("got %v, want %v", vars, want)
	}
	for name, value := range want {
		if vars[name] != value {
			t.Errorf("%s = %q, want %q", name, vars[name], value)
		}
	}
}

func TestFetchReturnsTheSecretAndPassesTheTokenByEnvironment(t *testing.T) {
	record := fakeBWS(t, secretsJSON("OTHER", "other-value", "GH_AGENT_TOKEN", " "+fakeSecretValue+" "), "", 0)
	envFile := writeEnvFile(t, "export BWS_ACCESS_TOKEN='"+fakeAccessToken+"'\nexport BWS_SERVER_URL=https://vault.example.test\n", 0o600)
	// An inherited token or server must not redirect the lookup.
	t.Setenv("BWS_ACCESS_TOKEN", "inherited-token")
	t.Setenv("BWS_SERVER_URL", "https://inherited.example.test")

	got, err := Fetch(context.Background(), envFile, "GH_AGENT_TOKEN")
	if err != nil {
		t.Fatal(err)
	}
	if got != fakeSecretValue {
		t.Errorf("got %q, want %q", got, fakeSecretValue)
	}
	recorded, _ := os.ReadFile(record)
	for _, line := range []string{
		"args=--output json --color no secret list\n",
		"token=" + fakeAccessToken + "\n",
		"server=https://vault.example.test\n",
	} {
		if !strings.Contains(string(recorded), line) {
			t.Errorf("bws was not called with %q; recorded:\n%s", line, recorded)
		}
	}
}

func TestFetchFailuresExplainWithoutLeaking(t *testing.T) {
	good := "export BWS_ACCESS_TOKEN='" + fakeAccessToken + "'\n"
	for _, tc := range []struct {
		name           string
		envFile        string
		mode           os.FileMode
		stdout, stderr string
		code           int
		wantMsg        string
	}{
		{"missing secret lists the names it can see", good, 0o600, secretsJSON("Github Token", fakeSecretValue, "ALPHA", fakeSecretValue), "", 0, "no secret named GH_AGENT_TOKEN (it can see: ALPHA, Github Token)"},
		{"no secrets at all", good, 0o600, "[]", "", 0, "it can see no secrets at all"},
		{"two secrets with the name", good, 0o600, secretsJSON("GH_AGENT_TOKEN", fakeSecretValue, "GH_AGENT_TOKEN", fakeSecretValue), "", 0, "can see 2 secrets named GH_AGENT_TOKEN"},
		{"empty secret", good, 0o600, secretsJSON("GH_AGENT_TOKEN", " "), "", 0, "is empty"},
		{"bws fails", good, 0o600, fakeSecretValue, "Error:\n   0: Invalid token " + fakeAccessToken + "\n", 1, "bws could not list secrets: Error: 0: Invalid token [redacted]"},
		{"env file readable by others", good, 0o644, "[]", "", 0, "can be read by other users (mode 0644)"},
		{"env file without a token", "export BWS_ACCESS_TOKEN=\n", 0o600, "[]", "", 0, "does not set BWS_ACCESS_TOKEN"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeBWS(t, tc.stdout, tc.stderr, tc.code)
			_, err := Fetch(context.Background(), writeEnvFile(t, tc.envFile, tc.mode), "GH_AGENT_TOKEN")
			var be *Error
			if !errors.As(err, &be) {
				t.Fatalf("got %v, want a *bws.Error", err)
			}
			if !strings.Contains(be.Msg, tc.wantMsg) {
				t.Errorf("message %q does not contain %q", be.Msg, tc.wantMsg)
			}
			for _, secret := range []string{fakeAccessToken, fakeSecretValue} {
				if strings.Contains(be.Msg+be.Hint, secret) {
					t.Errorf("the error leaks %q: %s / %s", secret, be.Msg, be.Hint)
				}
			}
		})
	}
}

func TestFetchRejectsOutputThatIsNotAList(t *testing.T) {
	fakeBWS(t, "export GH_AGENT_TOKEN='"+fakeSecretValue+"'\n", "", 0)
	_, err := Fetch(context.Background(), writeEnvFile(t, "BWS_ACCESS_TOKEN="+fakeAccessToken+"\n", 0o600), "GH_AGENT_TOKEN")
	if err == nil || strings.Contains(err.Error(), fakeSecretValue) {
		t.Fatalf("want an error that does not leak the output, got %v", err)
	}
}

func TestFetchWithoutBWSInstalled(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	_, err := Fetch(context.Background(), writeEnvFile(t, "BWS_ACCESS_TOKEN="+fakeAccessToken+"\n", 0o600), "GH_AGENT_TOKEN")
	var be *Error
	if !errors.As(err, &be) || !strings.Contains(be.Msg, "bws CLI is not installed") {
		t.Fatalf("got %v, want a missing-bws error", err)
	}
}
