package core

import (
	"strings"
	"testing"
	"time"
)

func TestSafeName(t *testing.T) {
	cases := map[string]string{
		"a":                                    "a-e40c292c",
		"my-tcs-environment/development-timed": "my-tcs-environment-development-timed-5e50204a",
		"--Hello World!!":                      "hello-world-d01d498",
	}
	for in, want := range cases {
		if got := SafeName(in); got != want {
			t.Errorf("SafeName(%q) = %q, want %q", in, got, want)
		}
	}
	long := strings.Repeat("abcdefghij", 30) + "/x"
	got := SafeName(long)
	if len(got) != 253 || !strings.HasSuffix(got, "-e355a22c") || got[:244] != long[:244] {
		t.Errorf("long SafeName = %q (%d)", got, len(got))
	}
}

func TestSafeLabel(t *testing.T) {
	cases := map[string]string{
		"environment/development": "environment-development",
		"--Hello World!!":         "Hello-World",
		"":                        "",
		"prefix/" + strings.Repeat("abcdefghij", 7) + "/env": "bcdefghij" + strings.Repeat("abcdefghij", 5) + "-env",
	}
	for in, want := range cases {
		if got := SafeLabel(in); got != want {
			t.Errorf("SafeLabel(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDuration(t *testing.T) {
	for in, want := range map[string]string{"1h": "1h0m0s", "24h": "24h0m0s", "90m": "1h30m0s", "125s": "2m5s", "1.5s": "1.5s", "0": "0s", "1.5ms": "1.5ms", "250us": "250µs", "59m59.25s": "59m59.25s"} {
		d, err := ParseDuration(in)
		if err != nil {
			t.Fatal(err)
		}
		if got := FormatDuration(d); got != want {
			t.Errorf("%s -> %s want %s", in, got, want)
		}
	}
	_ = time.Second
}
