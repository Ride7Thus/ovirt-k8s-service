package kube

import "testing"

func TestMisplaced(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		here, all, nodes, workers int
		want                      bool
	}{
		"no worker":                     {2, 2, 1, 0, false},
		"no pods":                       {0, 0, 0, 2, false},
		"the first worker":              {2, 2, 1, 1, true},
		"one on the only worker":        {1, 2, 2, 1, false},
		"both on the only worker":       {0, 2, 1, 1, false},
		"one still there, more workers": {1, 2, 2, 2, true},
		"both on one of the workers":    {0, 2, 1, 2, true},
		"as they should be":             {0, 2, 2, 3, false},
		"a single replica":              {0, 1, 1, 2, false},
	} {
		if got := misplaced(c.here, c.all, c.nodes, c.workers); got != c.want {
			t.Errorf("%s: %t", name, got)
		}
	}
}
