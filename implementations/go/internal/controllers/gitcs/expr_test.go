package gitcs

import "testing"

func TestExpr(t *testing.T) {
	c := Commit{SHA: "abc", Subject: "feat: x", Author: "me", Trailers: map[string][]string{"Approved": {"yes"}}}
	for code, want := range map[string]bool{
		`Commit.Author != ""`:                       true,
		`Commit.Subject startsWith "feat:"`:         true,
		`!(Commit.Subject startsWith "Revert")`:     true,
		`"yes" in Commit.Trailers["Approved"]`:      true,
		`len(Commit.Trailers["Signed-off-by"]) > 0`: false,
	} {
		got, err := evalExpression(code, c)
		if err != nil || got != want {
			t.Fatalf("%s: %v %v", code, got, err)
		}
	}
	for _, code := range []string{`Commit.Invalid`, `Commit.Invalid..Field`, `Commit.Subject`, `Foo`} {
		_, err := evalExpression(code, c)
		if err == nil {
			t.Fatalf("expected error: %s", code)
		}
		t.Log(err)
	}
}
