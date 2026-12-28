package fake

import (
	"encoding/pem"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// CAFile writes a certificate to a file and returns its path: one for [API] public-ca-file.
func CAFile(t testing.TB) string {
	t.Helper()
	server := httptest.NewTLSServer(nil)
	defer server.Close()
	path := filepath.Join(t.TempDir(), "apache-ca.pem")
	data := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	if err := os.WriteFile(path, append([]byte("a comment\n"), data...), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}
