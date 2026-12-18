package pullrequest

import (
	"context"
	"reflect"
	"testing"
	"time"
)

func TestDigest(t *testing.T) {
	// sha256 of "a\x00b"
	if got := digest("a", "b"); len(got) != 64 {
		t.Fatal(got)
	}
	if digest("a", "b") == digest("a\x00", "b") {
		t.Fatal("collision")
	}
}

func TestRefreshLabels(t *testing.T) {
	if got := refreshLabels(nil, nil, []string{"x"}); got != nil {
		t.Fatal(got)
	}
	got := refreshLabels([]string{"b", "a"}, []string{"c"}, []string{"third", "c", "b", "z"})
	if !reflect.DeepEqual(got, []string{"b", "c"}) {
		t.Fatal(got)
	}
	if got := refreshLabels([]string{"a"}, nil, []string{"x"}); got != nil {
		t.Fatal(got)
	}
}

func TestLabelSetsEqual(t *testing.T) {
	if !labelSetsEqual(nil, []string{}) || !labelSetsEqual([]string{"a", "b"}, []string{"b", "a"}) || labelSetsEqual([]string{"a"}, nil) {
		t.Fatal()
	}
}

func TestMergeMessage(t *testing.T) {
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	cases := map[string]string{
		"Subject\n\nBody text\n":        "Subject\n\nBody text\n\nPull-request-merge-time: 2026-12-18T10:00:00Z",
		"Subject\n\nKey: v\nOther: w\n": "Subject\n\nKey: v\nOther: w\nPull-request-merge-time: 2026-12-18T10:00:00Z",
		"":                              "Pull-request-merge-time: 2026-12-18T10:00:00Z",
	}
	for in, want := range cases {
		got, err := mergeMessage(context.Background(), in, now)
		if err != nil || got != want {
			t.Errorf("%q: got %q (%v) want %q", in, got, err, want)
		}
	}
}
