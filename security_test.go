package main

// Attacks that once worked.

import (
	"strings"
	"testing"
	"time"
)

// 100,000 characters, not a post's 20,000: far apart from linear time.
func TestMalformedLinksAreFast(t *testing.T) {
	for _, s := range []string{"http://[", "http:///"} {
		start := time.Now()
		formatText(strings.Repeat(s, 100000/len(s)), nil)
		if d := time.Since(start); d > 2*time.Second {
			t.Errorf("%q repeated took %v", s, d)
		}
	}
	if out := string(formatText("http:/// then http://ok.example/a", nil)); !strings.Contains(out, `href="http://ok.example/a"`) {
		t.Errorf("link after a malformed one: %s", out)
	}
}
