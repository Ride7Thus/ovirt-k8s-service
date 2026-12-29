package bootstrap

import (
	"os"
	"regexp"
	"testing"
)

func TestVersions(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("../../node-image/versions")
	if err != nil {
		t.Fatal(err)
	}
	built := regexp.MustCompile(`(?m)^kubernetes=(1\.\d+)\.\d+$`).FindSubmatch(data)
	if built == nil {
		t.Fatal("node-image/versions has no version of Kubernetes")
	}
	if err := CheckVersion(string(built[1])); err != nil {
		t.Errorf("the image that is built by default: %v", err)
	}
	for _, other := range []string{"1.3", "1.99", ""} {
		if CheckVersion(other) == nil {
			t.Errorf("%q is supported", other)
		}
	}
}
