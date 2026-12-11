package fakegithub

import "testing"

func TestAutolink(t *testing.T) {
	for in, want := range map[string]string{
		"See https://github.com/o/r/issues/12 too": `See <a class="issue-link" href="https://github.com/o/r/issues/12">o/r#12</a> too`,
		"Ships o/r.io#3.":                          `Ships <a class="issue-link" href="https://github.com/o/r.io/issues/3">o/r.io#3</a>.`,
		"No ref #4 here":                           "No ref #4 here",
	} {
		if got := autolink(in); got != want {
			t.Errorf("autolink(%q) = %q, want %q", in, got, want)
		}
	}
}
