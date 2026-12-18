package git

import (
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"
)

var trailerCorpus = []string{
	"",
	"Title",
	"Title\n",
	"Title\n\nBody text\n",
	"Title\n\nKey: value\n",
	"Key: value\n",
	"Key: value\n\nOther: x",
	"Title\n\nBody\n\nKey: value\nKey2: value2\nKey: again\n",
	"Title\n\nBody\n\nKey: value\nnot a trailer\n",
	"Title\n\nBody\n\nSigned-off-by: A <a@b>\nnot a trailer\nfoo bar\n",
	"Title\n\nBody\n\nSigned-off-by: A <a@b>\nnot a trailer\nfoo bar\nmore\nmore2\n",
	"Title\n\nKey: value\n  continued: here\n",
	"Title\n\nKey: value\n  continued\nNext: v\n",
	"Title\n\nKey:value\nKey2 :  spaced  \n",
	"Title\n\nKey: value\n\n\n",
	"Title\n\nKey: value\n# comment\n",
	"Title\n\n# comment\nKey: value\n",
	"Title\n\nKey: value\n---\npatch: x\n",
	"Title\n---\n\nKey: value\n",
	"Title\n\nhttp://example.com: no\n",
	"Title\n\nKey with space: v\n",
	"Title\n\nK-e-y: v\nK_e: v\n",
	"Title\n\n: v\n",
	"Title\n\nKey: v\r\nKey2: w\r\n",
	"Merge environment/development into environment/development-next (ours)\n",
	"Restore environment/production to abcdef1\n\nPull-request-id: 42\nSha-dry-proposed: abc\nPromoter-restored-from: abcdef1234\n",
	"Promote abc\n\nThis PR is promoting\n\nSha-dry-active: 1\nSha-dry-proposed: 2\nCommit-status-active-argocd-phase: success\nCommit-status-active-argocd-url: https://x/y?a=b:c\nPull-request-merge-time: 2026-01-02T03:04:05Z\n",
	"Title\n\n   \n\nKey: v\n",
	"Title\nline2\nKey: v\n",
	"\n\nKey: v\n",
	"Title\n\nConflicts:\n\tfile\n",
	"Title\n\nKey: v\nConflicts:\n\tfile\n",
	"Title\n\nKey: v\n# ------------------------ >8 ------------------------\nOther: x\n",
	"Title\n\n(cherry picked from commit abc)\nfoo\nbar\nbaz\n",
	"Title\n\nKey: v\n\tcont1\n\tcont2: x\n",
	"Title\n\n  Key: v\n",
	"Title\n\nKey: v\nKey: v\n",
	"Title\n\nPull-request-merge-time: 2026-01-02T03:04:05Z\n",
	"Title\n\nKEY: V\n",
	"Title\n\nKey-longer: v\n",
}

func gitCmd(t *testing.T, stdin string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = t.TempDir()
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CEILING_DIRECTORIES=/")
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return string(out)
}

func TestParseTrailersMatchesGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	for _, m := range trailerCorpus {
		want := gitCmd(t, m, "interpret-trailers", "--only-trailers")
		got := onlyTrailersOutput(m)
		if got != want {
			t.Errorf("only-trailers mismatch for %q:\n got %q\nwant %q", m, got, want)
		}
	}
}

func TestAddTrailerMatchesGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	for _, m := range trailerCorpus {
		for _, kv := range [][2]string{{"Key", "v"}, {"Pull-request-merge-time", "2026-01-02T03:04:05Z"}, {"Key", "value"}, {"key", "V"}, {"Key-longer", "v"}} {
			want := strings.TrimSpace(gitCmd(t, m, "interpret-trailers", "--trailer", kv[0]+": "+kv[1]))
			got := AddTrailer(m, kv[0], kv[1])
			if got != want {
				t.Errorf("add %v mismatch for %q:\n got %q\nwant %q", kv, m, got, want)
			}
		}
	}
}

func TestParseTrailersShape(t *testing.T) {
	got := ParseTrailers("T\n\nA: 1\nB: 2\nA: 3\n")
	want := []Trailer{{"A", "1"}, {"B", "2"}, {"A", "3"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v", got)
	}
	m := TrailerMap(got)
	if First(m, "A") != "1" || len(m["A"]) != 2 {
		t.Fatalf("map %v", m)
	}
	if s := EncodeHistoryNote(map[string][]string{"b": {"<x>"}, "a": {"1"}}); s != "{\"a\":[\"1\"],\"b\":[\"\\u003cx\\u003e\"]}\n" {
		t.Fatalf("encode %q", s)
	}
}
