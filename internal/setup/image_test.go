package setup

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/fake"
)

// putImage writes an image as `make node-image` does and returns its path and the template name.
func putImage(t *testing.T, content string) (path, name string) {
	t.Helper()
	header := append([]byte("QFI\xfb"), make([]byte, 28)...)
	binary.BigEndian.PutUint64(header[24:], 10<<30)
	data := string(header) + content
	sum := sha256.Sum256([]byte(data))
	path = filepath.Join(t.TempDir(), "ovks-node-1.37.4-debian-13.x86_64.qcow2")
	put(t, path, data)
	put(t, strings.TrimSuffix(path, ".qcow2")+".json",
		fmt.Sprintf(`{"sha256": %q, "built": "2026-12-28T00:00:00Z", "os": "debian-13", "kubernetes": "1.37.4", "packages": []}`, hex.EncodeToString(sum[:])))
	return path, "ovks-node-1.37.4-debian-13-" + hex.EncodeToString(sum[:4])
}

func newImageSetup(t *testing.T, server *fake.Engine, api http.HandlerFunc) *testSetup {
	t.Helper()
	service := httptest.NewServer(api)
	t.Cleanup(service.Close)
	host, port, _ := strings.Cut(strings.TrimPrefix(service.URL, "http://"), ":")
	s := newSetup(t, "OVIRT_K8S_SERVICE__ENGINE__URL="+server.URL, "OVIRT_K8S_SERVICE__ENGINE__USERNAME="+fake.Username,
		"OVIRT_K8S_SERVICE__ENGINE__PASSWORD="+fake.Password.Reveal(),
		"OVIRT_K8S_SERVICE__API__HOST="+host, "OVIRT_K8S_SERVICE__API__PORT="+port)
	s.pause = time.Millisecond
	// the image is no file of the made-up host
	s.root = ""
	return s
}

func TestNodeImage(t *testing.T) {
	server := fake.NewEngine(t)
	var asked []string
	answers := []int{http.StatusServiceUnavailable, http.StatusCreated, http.StatusConflict, http.StatusOK}
	s := newImageSetup(t, server, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			t.Error("no token")
		}
		asked = append(asked, r.Method+" "+r.URL.Path+" "+string(body))
		w.WriteHeader(answers[len(asked)-1])
		_, _ = io.WriteString(w, `{"detail": "made up"}`)
	})
	path, name := putImage(t, "the content")
	run := func() error {
		return s.Run(t.Context(), []string{"node-image", "--file", path, "--storage-domain", "data"})
	}
	if err := run(); err == nil || !strings.Contains(err.Error(), "run this again") {
		t.Fatalf("no catalog: %v", err)
	}
	disks, vms, templates := server.Left()
	if disks != 0 || vms != 0 || len(templates) != 1 || templates[name][0] != "nic1" ||
		!strings.HasSuffix(templates[name][1].(string), "the content") {
		t.Fatalf("%d disks, %d VMs, templates %v", disks, vms, templates)
	}
	server.Forget()
	for range 2 {
		if err := run(); err != nil {
			t.Fatal(err)
		}
	}
	if slices.Contains(server.Changes(), "addDisk") {
		t.Error("the image is uploaded again")
	}
	if len(asked) != 4 || !strings.HasPrefix(asked[1], `POST /v1/kubernetes-versions {"os":"debian-13","patch":"1.37.4"`) ||
		!strings.HasPrefix(asked[3], "PUT /v1/kubernetes-versions/1.37/images/debian-13 ") {
		t.Errorf("%q", asked)
	}
}

func TestNodeImageThatIsNotRight(t *testing.T) {
	server := fake.NewEngine(t)
	s := newImageSetup(t, server, http.NotFound)
	path, _ := putImage(t, "the content")
	put(t, path, "QFI\xfb"+strings.Repeat("x", 100))
	run := func(args ...string) error { return s.Run(t.Context(), append([]string{"node-image"}, args...)) }
	if err := run("--file", path, "--storage-domain", "data"); err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Errorf("another content: %v", err)
	}
	about := strings.TrimSuffix(path, ".qcow2") + ".json"
	right, err := os.ReadFile(about)
	if err != nil {
		t.Fatal(err)
	}
	put(t, about, strings.Replace(string(right), "1.37.4", "1.99.0", 1))
	if err := run("--file", path, "--storage-domain", "data"); err == nil || !strings.Contains(err.Error(), "does not support Kubernetes 1.99") {
		t.Errorf("a version nobody has tried: %v", err)
	}
	put(t, about, string(right))
	put(t, path, "short")
	if err := run("--file", path, "--storage-domain", "data"); err == nil || !strings.Contains(err.Error(), "not a qcow2") {
		t.Errorf("no image: %v", err)
	}
	if err := run("--file", path); err == nil {
		t.Error("no storage domain is needed")
	}
	s.root = "/host"
	if err := run("--file", "image.qcow2", "--storage-domain", "data"); err == nil || !strings.Contains(err.Error(), "whole path") {
		t.Errorf("in a container: %v", err)
	}
	if changes := slices.DeleteFunc(server.Changes(), func(o string) bool { return o == "signIn" }); len(changes) != 0 {
		t.Errorf("the engine was changed: %v", changes)
	}
}

// Whatever step fails, nothing is left behind, and the next run does it all.
func TestNodeImageFailures(t *testing.T) {
	for _, operation := range []string{
		"addDisk", "getDisk", "addImageTransfer", "getImageTransfer", "putImage", "finalizeImageTransfer", "addVm", "getVm", "addNic",
		"addDiskAttachment", "addTemplate",
	} {
		t.Run(operation, func(t *testing.T) {
			t.Parallel()
			server := fake.NewEngine(t)
			s := newImageSetup(t, server, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusCreated) })
			path, _ := putImage(t, "the content")
			server.Fail(operation, fake.Status(http.StatusConflict))
			run := func() error {
				return s.Run(t.Context(), []string{"node-image", "--file", path, "--storage-domain", "data"})
			}
			if err := run(); err == nil {
				t.Fatal("no error")
			}
			if disks, vms, templates := server.Left(); disks+vms+len(templates) != 0 {
				t.Errorf("%d disks, %d VMs, %d templates are left", disks, vms, len(templates))
			}
			if err := run(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
