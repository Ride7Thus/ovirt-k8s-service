package kube

import (
	"strings"
	"testing"
)

func TestCorefile(t *testing.T) {
	t.Parallel()
	const before = ".:53 {\n    errors\n    forward . /etc/resolv.conf {\n       max_concurrent 1000\n    }\n}\n"
	with := corefile(before, []string{"ovks.internal"})
	if !strings.HasPrefix(with, before+zonesBegin) || !strings.Contains(with, "\novks.internal:53 {\n") || !strings.Contains(with, "template IN AAAA") {
		t.Errorf("it is\n%s", with)
	}
	if corefile(with, []string{"ovks.internal"}) != with {
		t.Error("the same is changed")
	}
	if got := corefile(with, nil); got != before {
		t.Errorf("without a domain it is\n%s", got)
	}
	if got := corefile(before, nil); got != before {
		t.Errorf("nothing to do, and it is\n%s", got)
	}
	two := corefile(with, []string{"ovks.internal", "lab.example.com"})
	if strings.Count(two, zonesBegin) != 1 || strings.Count(two, "template") != 2 {
		t.Errorf("two domains:\n%s", two)
	}
	// what an administrator adds stays, before and after ours
	edited := strings.Replace(with, before, before+"corp.example.com {\n    forward . 10.1.1.1\n}\n", 1) + "last.example.com {\n}\n"
	if got := corefile(edited, []string{"lab.example.com"}); !strings.Contains(got, "10.1.1.1") || !strings.Contains(got, "last.example.com {\n}") || strings.Contains(got, "ovks.internal:53") {
		t.Errorf("after an edit it is\n%s", got)
	}
	for _, zone := range []string{"ovks.internal {", "ovks.internal:53 {", "a.example.com ovks.internal. {", "dns://ovks.internal:53 {", "ovks.internal, a.example.com {"} {
		theirs := before + zone + "\n    forward . 10.1.1.1\n}\n"
		if got := corefile(theirs, []string{"ovks.internal"}); got != theirs {
			t.Errorf("%s: a second zone:\n%s", zone, got)
		}
	}
	for _, other := range []string{"my-ovks.internal {", "ovks.internal.example.com {", "# ovks.internal {"} {
		if got := corefile(before+other+"\n}\n", []string{"ovks.internal"}); !strings.Contains(got, zonesBegin) {
			t.Errorf("%s keeps the zone out", other)
		}
	}
}
