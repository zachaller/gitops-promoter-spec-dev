package git

import "testing"

func TestGiteaMergeMessageTrailers(t *testing.T) {
	m := TrailerMap(ParseTrailers("Merge pull request 'Promote 2' (#1) from env/a-next into env/a\n\nPromote 2\n\nSha-dry-proposed: abc\nPull-request-merge-time: 2026-01-02T03:04:05Z\n"))
	if First(m, "Sha-dry-proposed") != "abc" || First(m, "Pull-request-merge-time") == "" {
		t.Fatalf("%v", m)
	}
}
