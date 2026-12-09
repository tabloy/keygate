package model

import "testing"

func TestKeylessTrial(t *testing.T) {
	for _, c := range []struct {
		source string
		want   bool
	}{{SignupSourceKeyless, true}, {SignupSourceSelf, false}, {"", false}} {
		if got := (&License{SignupSource: c.source}).KeylessTrial(); got != c.want {
			t.Errorf("%q: got %v, want %v", c.source, got, c.want)
		}
	}
}
