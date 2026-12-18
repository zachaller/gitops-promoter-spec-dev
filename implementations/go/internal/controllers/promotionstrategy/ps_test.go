package promotionstrategy

import "testing"

func TestProposedBranch(t *testing.T) {
	cases := [][3]string{
		{"environment/dev", "", "environment/dev-next"},
		{"environment/dev", "apps/demo", "environment/dev-next/apps/demo"},
		{"environment/dev", "apps/demo/", "environment/dev-next/apps/demo"},
		{"environment/dev", "apps//./demo/../x", "environment/dev-next/apps/x"},
	}
	for _, c := range cases {
		if got := ProposedBranch(c[0], c[1]); got != c[2] {
			t.Errorf("%v: got %q", c, got)
		}
	}
}
