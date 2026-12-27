package seal_test

import (
	"bytes"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/seal"
)

func key(fill string) string {
	return base64.StdEncoding.EncodeToString([]byte(strings.Repeat(fill, 32)))
}

func load(t *testing.T, content string, mode os.FileMode) (*seal.Keys, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "secret.key")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return seal.Load(path)
}

func mustLoad(t *testing.T, content string) *seal.Keys {
	t.Helper()
	keys, err := load(t, content, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	return keys
}

func TestSealAndOpen(t *testing.T) {
	keys := mustLoad(t, "# the key\n\n1 "+key("a")+"\n")
	value := []byte("a private key")
	sealed := keys.Seal(value, "cluster_secret", "id", "ca.key")
	if bytes.Contains(sealed, value) {
		t.Error("the value is in the clear")
	}
	if again := keys.Seal(value, "cluster_secret", "id", "ca.key"); bytes.Equal(again, sealed) {
		t.Error("the same value looks the same twice")
	}
	opened, err := keys.Open(sealed, "cluster_secret", "id", "ca.key")
	if err != nil || !bytes.Equal(opened, value) {
		t.Errorf("%q, %v", opened, err)
	}
	for _, place := range [][]string{
		{"cluster_secret", "other", "ca.key"}, {"cluster_secret", "id", "sa.key"}, {"cluster_secret", "idca.key"},
		{"cluster_secreti", "d", "ca.key"}, {},
	} {
		if _, err := keys.Open(sealed, place...); err == nil {
			t.Errorf("opens at %v", place)
		}
	}
	for i := range sealed {
		damaged := bytes.Clone(sealed)
		damaged[i] ^= 1
		if _, err := keys.Open(damaged, "cluster_secret", "id", "ca.key"); err == nil {
			t.Errorf("opens with byte %d changed", i)
		}
		if _, err := keys.Open(sealed[:i], "cluster_secret", "id", "ca.key"); err == nil {
			t.Errorf("opens when cut at %d", i)
		}
	}
}

func TestRotation(t *testing.T) {
	before := mustLoad(t, "1 "+key("a"))
	both := mustLoad(t, "2 "+key("b")+"\n1 "+key("a"))
	after := mustLoad(t, "2 "+key("b"))
	old := before.Seal([]byte("v"), "p")
	if _, err := both.Open(old, "p"); err != nil {
		t.Error(err)
	}
	if _, err := after.Open(old, "p"); err == nil || !strings.Contains(err.Error(), "needs the key 1") {
		t.Errorf("without the old key: %v", err)
	}
	renewed := both.Seal([]byte("v"), "p")
	if _, err := after.Open(renewed, "p"); err != nil {
		t.Errorf("the highest number does not encrypt: %v", err)
	}
}

func TestKeyFileErrors(t *testing.T) {
	if _, err := seal.Load(filepath.Join(t.TempDir(), "none.key")); err == nil ||
		!strings.Contains(err.Error(), "there is no secret key file") || !strings.Contains(err.Error(), "none.key") {
		t.Errorf("missing: %v", err)
	}
	if _, err := load(t, "1 "+key("a"), 0o640); err == nil || !strings.Contains(err.Error(), "chmod 0600") {
		t.Errorf("mode: %v", err)
	}
	for content, want := range map[string]string{
		"":                                    "no key",
		"# only a comment\n":                  "no key",
		"hunter2":                             "line 1",
		"0 " + key("a"):                       "line 1",
		"1 hunter2":                           "line 1",
		"1 " + key("a") + "\n1 " + key("b"):   "another key 1",
		"1 " + key("a") + "\n2 " + "aHVudGVy": "line 2",
	} {
		_, err := load(t, content, 0o600)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v", content, err)
		}
		if err != nil && (strings.Contains(err.Error(), "hunter2") || strings.Contains(err.Error(), key("a"))) {
			t.Errorf("the error shows the key: %v", err)
		}
	}
}
