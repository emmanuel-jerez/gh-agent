// Package secrets looks for high-confidence credentials in text gh-agent is about
// to send to GitHub (PR titles, bodies, comments) or write to its audit log. Only well-known token formats are matched,
// to keep false positives rare; it is a seatbelt, not a full secret scanner.
package secrets

import (
	"regexp"
	"strconv"
	"strings"
)

type rule struct {
	name   string
	hints  []string // cheap substring checks before running the regexp
	re     *regexp.Regexp
	prefix int // characters of fixed prefix, skipped by the placeholder check
}

var rules = []rule{
	{"GitHub token", []string{"ghp_", "gho_", "ghu_", "ghs_", "ghr_"}, regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{36,}\b`), 4},
	{"GitHub fine-grained token", []string{"github_pat_"}, regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{60,}\b`), 11},
	{"AWS access key ID", []string{"AKIA", "ASIA"}, regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`), 4},
	{"private key", []string{"PRIVATE KEY"}, regexp.MustCompile(`-----BEGIN (?:RSA |EC |DSA |OPENSSH |PGP |ENCRYPTED )?PRIVATE KEY(?: BLOCK)?-----`), 0},
	{"Anthropic API key", []string{"sk-ant-"}, regexp.MustCompile(`\bsk-ant-[A-Za-z0-9_-]{32,}`), 7},
	{"OpenAI API key", []string{"sk-proj-", "sk-svcacct-", "sk-admin-"}, regexp.MustCompile(`\bsk-(?:proj|svcacct|admin)-[A-Za-z0-9_-]{32,}`), 8},
	{"Slack token", []string{"xoxb-", "xoxa-", "xoxp-", "xoxr-", "xoxs-"}, regexp.MustCompile(`\bxox[baprs]-[A-Za-z0-9-]{20,}`), 5},
	{"Stripe live key", []string{"k_live_"}, regexp.MustCompile(`\b[rs]k_live_[A-Za-z0-9]{20,}`), 8},
	{"Google API key", []string{"AIza"}, regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{35}\b`), 4},
	{"npm token", []string{"npm_"}, regexp.MustCompile(`\bnpm_[A-Za-z0-9]{36}\b`), 4},
}

// Finding is one likely secret.
type Finding struct {
	Rule  string `json:"rule"`
	Match string `json:"match"` // redacted
}

// ScanLine checks one piece of text.
func ScanLine(s string) []Finding {
	var out []Finding
	for _, r := range rules {
		if !hinted(s, r.hints) {
			continue
		}
		for _, m := range r.re.FindAllString(s, -1) {
			if placeholder(m[min(r.prefix, len(m)):]) {
				continue
			}
			out = append(out, Finding{Rule: r.name, Match: redact(m)})
		}
	}
	return out
}

// ScanText checks multi-line text, such as a pull request body.
func ScanText(s string) []Finding {
	var out []Finding
	for _, line := range strings.Split(s, "\n") {
		out = append(out, ScanLine(line)...)
	}
	return out
}

// RedactAll replaces every likely secret in s with a redacted form.
func RedactAll(s string) string {
	for _, r := range rules {
		if !hinted(s, r.hints) {
			continue
		}
		s = r.re.ReplaceAllStringFunc(s, func(m string) string {
			if placeholder(m[min(r.prefix, len(m)):]) {
				return m
			}
			return redact(m)
		})
	}
	return s
}

func hinted(s string, hints []string) bool {
	for _, h := range hints {
		if strings.Contains(s, h) {
			return true
		}
	}
	return false
}

// placeholder skips obvious examples such as ghp_xxxxxxxx... or AWS's
// documented AKIAIOSFODNN7EXAMPLE.
func placeholder(body string) bool {
	if strings.Contains(strings.ToUpper(body), "EXAMPLE") {
		return true
	}
	distinct := map[rune]bool{}
	for _, c := range body {
		distinct[c] = true
	}
	return len(body) > 0 && len(distinct) < 6
}

func redact(m string) string {
	if len(m) <= 10 {
		return "[redacted]"
	}
	return m[:8] + "…(" + strconv.Itoa(len(m)) + " chars)"
}
