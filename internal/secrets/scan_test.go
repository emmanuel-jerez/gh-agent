package secrets

import (
	"strings"
	"testing"
)

// Fake credentials are assembled at runtime so this file itself doesn't
// trip secret scanners.
var (
	fakeGitHub = "gh" + "p_" + "aB3dE5fG7hJ9kL1mN2pQ4rS6tU8vW0xY2zA4"
	fakeAWS    = "AK" + "IA" + "Q3ZT7XK2MBN4WP5R"
	fakeKey    = "-----BEGIN " + "OPENSSH PRIVATE KEY-----"
)

func TestScanTextFindsSecrets(t *testing.T) {
	text := "Logs:\nGH_TOKEN=" + fakeGitHub + "\nkey=" + fakeAWS + "\n" + fakeKey + "\n"
	fs := ScanText(text)
	if len(fs) != 3 {
		t.Fatalf("got %d findings, want 3: %+v", len(fs), fs)
	}
	if fs[0].Rule != "GitHub token" || strings.Contains(fs[0].Match, fakeGitHub) {
		t.Errorf("first finding wrong or unredacted: %+v", fs[0])
	}
}

func TestScanIgnoresPlaceholders(t *testing.T) {
	for _, line := range []string{
		"token: ghp_" + strings.Repeat("x", 36),
		"AKIA" + "IOSFODNN7EXAMPLE",
		"use sk-ant-... from your console",
		"BEGIN PUBLIC KEY",
	} {
		if fs := ScanLine(line); len(fs) != 0 {
			t.Errorf("ScanLine(%q) = %+v, want nothing", line, fs)
		}
	}
}

func TestRedactAll(t *testing.T) {
	out := RedactAll("--body=token " + fakeGitHub + " end")
	if strings.Contains(out, fakeGitHub) || !strings.HasSuffix(out, " end") {
		t.Errorf("RedactAll = %q", out)
	}
}
