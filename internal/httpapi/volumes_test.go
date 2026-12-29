package httpapi

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/engine"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/fake"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/logging"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/pki"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store/storetest"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/volumes"
)

// driverToken is what the kubelet gives to the CSI driver.
func driverToken(t *testing.T, bundle *pki.Bundle, audience string) string {
	t.Helper()
	var key *rsa.PrivateKey
	for _, f := range bundle.ControlPlaneFiles() {
		if strings.HasSuffix(f.Path, "sa.key") {
			block, _ := pem.Decode([]byte(f.Content.Reveal()))
			var err error
			if key, err = x509.ParsePKCS1PrivateKey(block.Bytes); err != nil {
				t.Fatal(err)
			}
		}
	}
	claims, err := json.Marshal(map[string]any{"sub": volumeAccount, "aud": []string{audience}, "exp": time.Now().Unix() + 600})
	if err != nil {
		t.Fatal(err)
	}
	text := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256"}`)) + "." + base64.RawURLEncoding.EncodeToString(claims)
	sum := sha256.Sum256([]byte(text))
	signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return text + "." + base64.RawURLEncoding.EncodeToString(signature)
}

func TestVolumes(t *testing.T) {
	db, server := storetest.New(t), fake.NewEngine(t)
	web, err := clients.NewHTTP("", clients.Timeout)
	if err != nil {
		t.Fatal(err)
	}
	server.AddStorageDomain("nfs", "nfs", 1<<34, "")
	handler, err := New(Options{
		Logger: logging.Discard(), Clusters: db.Store,
		Volumes:        volumes.New(db.Store, engine.New(server.URL, fake.Username, fake.Password, web), []string{"nfs"}),
		Authenticators: map[string]Authenticator{"volumeToken": VolumeToken(db.Store), "userToken": asUser()["userToken"]},
	})
	if err != nil {
		t.Fatal(err)
	}
	s := &service{Handler: handler, db: db, engine: server}
	add := func(name string) (*store.Cluster, string) {
		cluster := db.AddCluster(t, name)
		cluster.VnicProfileID = uuid.MustParse(server.AddVnicProfile(name, name))
		db.Save(t, cluster)
		bundle, err := pki.Ensure(t.Context(), db.Store, cluster.ID)
		if err != nil {
			t.Fatal(err)
		}
		return cluster, driverToken(t, bundle, volumeAudience)
	}
	cluster, token := add("prod")
	other, foreign := add("other")
	base := "/csi/v1/clusters/" + cluster.ID.String()

	as := func(token string) *service {
		signed := *s
		signed.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if token != "" {
				r.Header.Set("Authorization", "Bearer "+token)
			}
			handler.ServeHTTP(w, r)
		})
		return &signed
	}
	bundle, err := pki.Load(t.Context(), db.Store, cluster.ID)
	if err != nil {
		t.Fatal(err)
	}
	for name, bad := range map[string]string{
		"none": "", "made up": "a.b.c", "of another cluster": foreign, "for the API of the cluster": driverToken(t, bundle, "https://kubernetes"),
	} {
		contains(t, as(bad).send(t, http.StatusUnauthorized, http.MethodGet, base, ""), "Not signed in")
		if text := as(bad).send(t, http.StatusUnauthorized, http.MethodPost, base+"/volumes", `{"name":"a","size_bytes":1}`); bad != "" && strings.Contains(text, bad) {
			t.Errorf("%s: the answer has the token", name)
		}
	}
	as(token).send(t, http.StatusUnauthorized, http.MethodGet, "/csi/v1/clusters/"+other.ID.String(), "")
	as(token).send(t, http.StatusUnauthorized, http.MethodGet, "/csi/v1/clusters/"+uuid.NewString(), "")

	driver := as(token)
	contains(t, driver.send(t, http.StatusOK, http.MethodGet, base, ""), `"storage_domains":["nfs"]`)
	contains(t, driver.send(t, http.StatusUnprocessableEntity, http.MethodPost, base+"/volumes", `{"name":"","size_bytes":-1}`), `"name"`, `"size_bytes"`)
	contains(t, driver.send(t, http.StatusUnprocessableEntity, http.MethodPost, base+"/volumes",
		`{"name":"a","size_bytes":1,"parameters":{"storageDomainName":"x"}}`), `"parameters.storageDomainName"`)
	driver.send(t, http.StatusInsufficientStorage, http.MethodPost, base+"/volumes", `{"name":"a","size_bytes":1099511627776,"parameters":{"thinProvisioning":"false"}}`)

	var v openapi.Volume
	for v.Status != openapi.VolumeStatusReady {
		if err := json.Unmarshal([]byte(driver.send(t, http.StatusOK, http.MethodPost, base+"/volumes", `{"name":"a","size_bytes":1}`)), &v); err != nil {
			t.Fatal(err)
		}
	}
	path := base + "/volumes/" + v.ID.String()
	contains(t, driver.send(t, http.StatusOK, http.MethodGet, path, ""), `"size_bytes":1048576`, `"error":null`)
	contains(t, driver.send(t, http.StatusOK, http.MethodPatch, path, `{"size_bytes":2097152}`), `"status":"Expanding"`)
	driver.send(t, http.StatusOK, http.MethodGet, path, "")
	contains(t, driver.send(t, http.StatusOK, http.MethodGet, path, ""), `"size_bytes":2097152`, `"status":"Ready"`)
	driver.send(t, http.StatusNotFound, http.MethodGet, base+"/volumes/none", "")

	vm := uuid.New()
	contains(t, driver.send(t, http.StatusNotFound, http.MethodPut, path+"/attachments/"+vm.String(), ""), "no such node")
	server.Launch(vm.String(), "node")
	db.Insert(t, &store.Node{
		VMID: vm, ClusterID: cluster.ID, Name: "node", Role: openapi.NodeRoleControlPlane, BootstrapState: openapi.NodeBootstrapStateReady,
	})
	contains(t, driver.send(t, http.StatusOK, http.MethodPut, path+"/attachments/"+vm.String(), ""),
		fmt.Sprintf(`"disk_id":%q`, v.ID), `"disk_interface":"virtio_scsi"`, `"status":"Attached"`)
	contains(t, driver.send(t, http.StatusConflict, http.MethodDelete, path, ""), "attached")
	contains(t, driver.send(t, http.StatusConflict, http.MethodDelete, "/v1/clusters/"+cluster.ID.String(), ""), "1 persistent volumes", "delete_volumes")
	driver.send(t, http.StatusNoContent, http.MethodDelete, path+"/attachments/"+vm.String(), "")
	driver.send(t, http.StatusAccepted, http.MethodDelete, path, "")
	driver.send(t, http.StatusAccepted, http.MethodDelete, path, "")
	driver.send(t, http.StatusNoContent, http.MethodDelete, path, "")

	server.Fail("getDisk", fake.Status(http.StatusServiceUnavailable))
	driver.send(t, http.StatusBadGateway, http.MethodPost, base+"/volumes", `{"name":"b","size_bytes":1}`)

	contains(t, driver.send(t, http.StatusAccepted, http.MethodDelete, "/v1/clusters/"+cluster.ID.String()+"?delete_volumes=true", ""), `"DELETING"`)
}

// Without the engine the driver tries again later.
func TestVolumesWithoutTheEngine(t *testing.T) {
	handler := newTest(t, io.Discard, open(), info(true, nil))
	base := "/csi/v1/clusters/" + id
	for _, c := range []struct{ method, path, body string }{
		{http.MethodGet, base, ""},
		{http.MethodPost, base + "/volumes", `{"name":"a","size_bytes":1}`},
		{http.MethodGet, base + "/volumes/a", ""},
		{http.MethodPatch, base + "/volumes/a", `{"size_bytes":1}`},
		{http.MethodDelete, base + "/volumes/a", ""},
		{http.MethodPut, base + "/volumes/a/attachments/b", ""},
		{http.MethodDelete, base + "/volumes/a/attachments/b", ""},
	} {
		answer := call(t, handler, c.method, c.path, c.body)
		if answer.Code != http.StatusBadGateway {
			t.Errorf("%s %s: %d", c.method, c.path, answer.Code)
		}
	}
}
