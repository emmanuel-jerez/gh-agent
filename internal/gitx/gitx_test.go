package gitx

import (
	"testing"
)

func TestParseRemote(t *testing.T) {
	cases := map[string]string{
		"https://github.com/alice/demo.git":        "alice/demo",
		"https://github.com/alice/demo":            "alice/demo",
		"https://github.com/alice/demo/":           "alice/demo",
		"https://x-access-token@github.com/a/b.js": "a/b.js",
		"git@github.com:alice/demo.git":            "alice/demo",
		"ssh://git@github.com/alice/demo.git":      "alice/demo",
		"file:///tmp/remotes/alice/demo.git":       "alice/demo",
		"https://gitlab.com/alice/demo.git":        "",
		"https://github.com.evil.com/alice/demo":   "",
		"https://github.com/alice/demo/extra":      "",
	}
	for url, want := range cases {
		o, n, ok := ParseRemote(url, "file:///tmp/remotes/")
		got := ""
		if ok {
			got = o + "/" + n
		}
		if got != want {
			t.Errorf("ParseRemote(%q) = %q, want %q", url, got, want)
		}
	}
}
