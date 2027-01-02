package addons

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"text/template"
)

// DriverImage is the ovirt-csi-driver the clusters get unless the configuration names another one.
const DriverImage = "ghcr.io/ride7thus/ovirt-csi-driver:0.2.0@sha256:a52511f39eb2fc5341f8e5eb78e801e238323966093854e34de4ac914a058cf6"

// Volumes is what the persistent volumes of a cluster need.
type Volumes struct {
	// URL is the address of the volumes of the cluster in this service
	URL string
	// CA has the certificate authorities of URL
	CA string
	// IP is where the host of URL is, which no DNS server knows
	IP, Host string
	// Driver is the image of ovirt-csi-driver
	Driver string
}

//go:embed volumes.yaml
var volumes string

var volumesTemplate = template.Must(template.New("volumes").Funcs(template.FuncMap{
	// JSON is YAML too
	"json": func(value string) (string, error) {
		text, err := json.Marshal(value)
		return string(text), err
	},
}).Parse(volumes))

// CAHash changes with CA.
func (v Volumes) CAHash() string {
	sum := sha256.Sum256([]byte(v.CA))
	return hex.EncodeToString(sum[:8])
}

// Manifest has the driver and its rights. The StorageClass is not in it: that belongs to the users.
func (v Volumes) Manifest() ([]byte, error) {
	var text bytes.Buffer
	err := volumesTemplate.Execute(&text, v)
	return text.Bytes(), err
}
