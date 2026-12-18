package changetransferpolicy

import (
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/api/v1alpha1"
)

func TestStripPromoterTrailers(t *testing.T) {
	in := "line one\n\nPull-request-id: 7\nSha-dry-active: abc\nkeep: me\nCommit-status-active-x-phase: success\n"
	if got := StripPromoterTrailers(in); got != "line one\n\nkeep: me" {
		t.Fatalf("got %q", got)
	}
}

func TestMetadataPath(t *testing.T) {
	for in, want := range map[string]string{"": "hydrator.metadata", "apps/demo": "apps/demo/hydrator.metadata", "apps/demo/": "apps/demo/hydrator.metadata"} {
		if got := MetadataPath(in); got != want {
			t.Errorf("%q: got %q", in, got)
		}
	}
}

func TestTooManyPRs(t *testing.T) {
	mk := func(ns ...string) []v1alpha1.PullRequest {
		var out []v1alpha1.PullRequest
		for _, n := range ns {
			out = append(out, v1alpha1.PullRequest{ObjectMeta: metav1.ObjectMeta{Name: n}})
		}
		return out
	}
	if got := tooManyPRs(mk("a", "b")).Error(); got != "found more than one open PullRequest: a, b" {
		t.Error(got)
	}
	if got := tooManyPRs(mk("a", "b", "c", "d", "e")).Error(); got != "found more than one open PullRequest: a, b, c and 2 more" {
		t.Error(got)
	}
}

func TestValidateLabels(t *testing.T) {
	cases := map[string][]string{
		"":                                   {"a", "b"},
		"label at index 1 must not be empty": {"a", ""},
		"duplicate label \"a\"":              {"a", "a"},
		"label \"a\\nb\" contains invalid characters (newlines and NUL are not allowed)": {"a\nb"},
		"at most 10 labels allowed, got 11":                                              {"1", "2", "3", "4", "5", "6", "7", "8", "9", "10", "11"},
	}
	for want, in := range cases {
		err := validateLabels(in)
		got := ""
		if err != nil {
			got = err.Error()
		}
		if got != want {
			t.Errorf("%v: got %q want %q", in, got, want)
		}
	}
}

func TestEvaluateLabels(t *testing.T) {
	c := &v1alpha1.ChangeTransferPolicy{}
	c.Spec.ProposedCommitStatuses = []v1alpha1.CommitStatusSelector{{Key: "k1"}, {Key: "k2"}}
	c.Spec.PullRequest = &v1alpha1.PullRequestConfiguration{Labels: &v1alpha1.PullRequestLabelsConfiguration{}}
	run := func(expr string) (string, error) {
		c.Spec.PullRequest.Labels.Expression = expr
		l, err := evaluateLabels(c, nil)
		return strings.Join(l, ","), err
	}
	if got, err := run("flatten([['promoter'], map(Spec.ProposedCommitStatuses, {.Key})])"); err != nil || got != "promoter,k1,k2" {
		t.Errorf("got %q %v", got, err)
	}
	if got, err := run("len(Status.Proposed.CommitStatuses) > 0 && all(Status.Proposed.CommitStatuses, {.Phase == 'success'}) ? ['lgtm', 'approved'] : []"); err != nil || got != "" {
		t.Errorf("got %q %v", got, err)
	}
	if _, err := run("Status.Invalid..Field"); err == nil || !strings.HasPrefix(err.Error(), "failed to compile expression: ") {
		t.Errorf("got %v", err)
	}
	if _, err := run("Status.Proposed.CommitStatuses[0].Phase"); err == nil || !strings.HasPrefix(err.Error(), "failed to evaluate expression: ") {
		t.Errorf("got %v", err)
	}
	if _, err := run("'x'"); err == nil || err.Error() != "expression must return []string, got string" {
		t.Errorf("got %v", err)
	}
	if _, err := run("['a', 1]"); err == nil || err.Error() != "expression must return []string, got int at index 1" {
		t.Errorf("got %v", err)
	}
	if _, err := run("PromotionStrategy.Name"); err == nil {
		t.Errorf("want error on nil PS")
	}
}

func TestTrailerBlock(t *testing.T) {
	c := &v1alpha1.ChangeTransferPolicy{}
	c.Spec.ActiveBranch, c.Spec.ProposedBranch = "environment/dev", "environment/dev-next"
	c.Status.Proposed.CommitStatuses = []v1alpha1.ChangeRequestPolicyCommitStatusPhase{{Key: "dependents-successful", Phase: "success"}}
	c.Status.Active.Dry.Sha, c.Status.Proposed.Dry.Sha = "1111", "2222"
	c.Status.Active.Hydrated.Sha, c.Status.Proposed.Hydrated.Sha = "3333", "4444"
	ex := &v1alpha1.PullRequest{}
	ex.Status.ID = "7"
	ex.Status.Url = "http://scm.example/pr/7"
	ex.Status.PRCreationTime = metav1.NewTime(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	e := &evaluation{c: c}
	want := "Commit-status-proposed-dependents-successful-phase: success\n" +
		"Commit-status-proposed-dependents-successful-url: \n" +
		"Pull-request-creation-time: 2026-01-02T03:04:05Z\n" +
		"Pull-request-id: 7\n" +
		"Pull-request-source-branch: environment/dev-next\n" +
		"Pull-request-target-branch: environment/dev\n" +
		"Pull-request-url: http://scm.example/pr/7\n" +
		"Sha-dry-active: 1111\nSha-dry-proposed: 2222\nSha-hydrated-active: 3333\nSha-hydrated-proposed: 4444\n"
	if got := e.trailerBlock(ex); got != want {
		t.Errorf("got\n%s", got)
	}
	ex.Status.PRCreationTime = metav1.Time{}
	if got := e.trailerBlock(ex); !strings.Contains(got, "Pull-request-creation-time: 0001-01-01T00:00:00Z\n") {
		t.Errorf("got\n%s", got)
	}
}
