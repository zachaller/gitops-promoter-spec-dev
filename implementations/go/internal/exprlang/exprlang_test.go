package exprlang

import (
	"testing"
)

func TestUntyped(t *testing.T) {
	env := map[string]any{
		"Response": map[string]any{"StatusCode": 200, "Body": map[string]any{"approved": true, "n": 42.0}},
		"Phase":    "success",
		"List":     []any{map[string]any{"Branch": "a", "X": 1}, map[string]any{"Branch": "b", "X": 2}},
	}
	cases := map[string]any{
		`Response != nil ? (Response.StatusCode == 200 && Response.Body.approved == true) : Phase == "success"`: true,
		`Unknown == nil`:                 true,
		`Response.Body.n == 42`:          true,
		`7 / 2`:                          3.5,
		`len("héllo")`:                   5,
		`find(List, .Branch == "b").X`:   2,
		`flatten([['a'], ['b', ['c']]])`: []any{"a", "b", "c"},
		`let x = 1; let y = 2; x + y`:    3,
		`int("42") + 1`:                  43,
		`[1,2,3,4][:2]`:                  []any{1, 2},
		`now().Unix() > 0`:               true,
	}
	for code, want := range cases {
		p, err := CompileUntyped("test", code)
		if err != nil {
			t.Errorf("%s: compile: %v", code, err)
			continue
		}
		got, err := Run(p, env)
		if err != nil {
			t.Errorf("%s: run: %v", code, err)
			continue
		}
		if fmtv(got) != fmtv(want) {
			t.Errorf("%s: got %#v want %#v", code, got, want)
		}
	}
}

func fmtv(v any) string { return TypeName(v) + ":" + sprint(v) }
