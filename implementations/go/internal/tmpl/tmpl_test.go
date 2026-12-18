package tmpl

import (
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestRender(t *testing.T) {
	type S struct {
		Sha  string
		Time metav1.Time
	}
	data := map[string]any{
		"S":   S{Sha: "abcdef123456", Time: metav1.NewTime(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))},
		"M":   map[string]string{"a": "x y/z"},
		"Env": "environment/staging",
	}
	cases := []struct {
		tpl, want string
		opts      []string
	}{
		{tpl: "{{ .S.Sha | trunc 7 }}", want: "abcdef1"},
		{tpl: "{{ trunc -3 .S.Sha }}", want: "456"},
		{tpl: "{{ .S.Time }}", want: "2026-01-02 03:04:05 +0000 UTC"},
		{tpl: "{{ urlQueryEscape .M.a }}", want: "x+y%2Fz"},
		{tpl: "{{ .M.missing }}", want: "<no value>"},
		{tpl: "{{ .M.missing }}", want: "", opts: []string{"missingkey=zero"}},
		{tpl: "{{ range $k, $v := .M }}{{ $k }}={{ $v }}{{ end }}", want: "a=x y/z"},
		{tpl: `{{ printf "%q" .Env }}`, want: `"environment/staging"`},
		{tpl: `{{ replace "|" "\\|" "a|b" }}`, want: `a\|b`},
		{tpl: `{{ trimSuffix "/" "x/" }}`, want: `x`},
	}
	for _, c := range cases {
		got, err := Render(c.tpl, data, c.opts...)
		if err != nil || got != c.want {
			t.Errorf("%s: got %q err %v, want %q", c.tpl, got, err, c.want)
		}
	}
	if _, err := Render("{{ .M.a }}", data, "bogus"); err == nil {
		t.Error("bogus option accepted")
	}
}
