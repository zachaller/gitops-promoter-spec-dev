package webrequest

import (
	"testing"

	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/api/v1alpha1"
)

func TestExprs(t *testing.T) {
	ps := &v1alpha1.PromotionStrategy{}
	ps.Name = "ps"
	ps.Status.Environments = []v1alpha1.EnvironmentStatus{{Branch: "env/dev"}}
	ps.Status.Environments[0].Proposed.Hydrated.Sha = "abc"
	d := &Data{Branch: "env/dev", Phase: "success", PromotionStrategy: ps, NamespaceMetadata: NamespaceMetadata{Labels: map[string]string{}}}
	env := d.env()
	env["Response"] = nil
	cases := map[string]any{
		`Response != nil ? (Response.StatusCode == 200 && Response.Body.approved == true) : Phase == "success"`:                                                                                    true,
		`Response == nil ? { phase: Phase } : (Response.StatusCode >= 500 ? { phase: "failure" } : { phase: Response.StatusCode == 200 ? "success" : "pending" })`:                                 nil,
		`find(PromotionStrategy.Status.Environments, {.Branch == Branch}).Proposed.Hydrated.Sha != (TriggerOutput["trackedSha"] ?? "")`:                                                            true,
		`Response != nil ? (Response.StatusCode == 200 && float(now().Unix()) < Response.Body.validUntilUnix) : (ResponseOutput != nil && float(now().Unix()) < ResponseOutput["validUntilUnix"])`: false,
		`NamespaceMetadata.Labels["x"] == ""`: true,
		`Variables == nil`:                    true,
	}
	for c, want := range cases {
		out, err := run("t", c, env)
		if err != nil {
			t.Fatalf("%s: %v", c, err)
		}
		if want != nil && out != want {
			t.Fatalf("%s: got %v", c, out)
		}
		t.Logf("%s => %v", c, out)
	}
	env["Response"] = map[string]any{"StatusCode": 200, "Body": map[string]any{"approved": true, "validUntilUnix": 9e12}, "Headers": map[string][]string{}}
	for c := range cases {
		out, err := run("t", c, env)
		t.Logf("%s => %v %v", c, out, err)
	}
	s, _ := urlValuesEncode(map[string]any{"q": "hello world", "limit": "25"})
	if s != "limit=25&q=hello+world" {
		t.Fatal(s)
	}
	p, err := readEnvironmentsResult(map[string]any{"defaultPhase": "x"})
	t.Log(p, err)
	r, err := readPromotionStrategyResult(map[string]any{"defaultPhase": "success", "environments": []any{map[string]any{"branch": "a"}, map[string]any{"branch": "b", "phase": "failure"}}})
	t.Log(r, err)
	_, err = readPromotionStrategyResult(map[string]any{"environments": []any{map[string]any{"branch": "a"}, map[string]any{"branch": "a"}}})
	t.Log(err)
	_, err = readPromotionStrategyResult(map[string]any{"environments": []any{map[string]any{"phase": "a"}}})
	t.Log(err)
	out, err := render(`{{ range .PromotionStrategy.Status.Environments }}{{ if eq .Branch $.Branch }}{{ .Proposed.Hydrated.Sha }}{{ end }}{{ end }} {{ index .TriggerVariables "runId" }}`, d)
	t.Log(out, err)
}
