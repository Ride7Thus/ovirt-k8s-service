package pki

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"errors"
	"time"

	"go.yaml.in/yaml/v4"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
)

const (
	// AdminGroup is the group of the administrators of a cluster. A ClusterRoleBinding gives it
	// its rights, so they can be taken away. The certificates of system:masters keep theirs
	// until they expire, whatever happens.
	AdminGroup = "ovks:admins"
	// userPrefix keeps the names of the users apart from the ones Kubernetes gives, "system:..."
	userPrefix = "ovks:"
)

// Client is a client certificate for the API of a cluster.
type Client struct {
	Certificate string
	Key         secret.Text
	ExpiresAt   time.Time
}

// ClientCertificate issues a certificate for a user of the API and its groups. It cannot be
// revoked: keep the time short.
func (b *Bundle) ClientCertificate(user string, groups []string, ttl time.Duration) (Client, error) {
	return b.cluster.client(user, groups, ttl)
}

// EtcdClient is a client of the etcd of the cluster, which has all rights there, and trusts nobody else.
func (b *Bundle) EtcdClient(ttl time.Duration) (*tls.Config, error) {
	client, err := b.etcd.client("ovirt-k8s-service", nil, ttl)
	if err != nil {
		return nil, err
	}
	certificate, err := tls.X509KeyPair([]byte(client.Certificate), []byte(client.Key.Reveal()))
	if err != nil {
		return nil, err
	}
	authorities := x509.NewCertPool()
	authorities.AddCert(b.etcd.certificate)
	return &tls.Config{Certificates: []tls.Certificate{certificate}, RootCAs: authorities, MinVersion: tls.VersionTLS12}, nil
}

func (a authority) client(user string, groups []string, ttl time.Duration) (Client, error) {
	if user == "" || ttl <= 0 {
		return Client{}, errors.New("a client certificate needs a user and a lifetime")
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return Client{}, err
	}
	serial, err := newSerial()
	if err != nil {
		return Client{}, err
	}
	now := time.Now().UTC().Truncate(time.Second)
	expires := now.Add(ttl)
	if last := a.certificate.NotAfter; expires.After(last) {
		expires = last
	}
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: user, Organization: groups},
		NotBefore:             now.Add(-clockSkew),
		NotAfter:              expires,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
	}, a.certificate, key.Public(), a.key)
	if err != nil {
		return Client{}, err
	}
	private, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return Client{}, err
	}
	return Client{
		Certificate: encodePEM("CERTIFICATE", der),
		Key:         secret.New(encodePEM("EC PRIVATE KEY", private)),
		ExpiresAt:   expires,
	}, nil
}

// The part of the kubeconfig format that is used.
type (
	kubeconfig struct {
		APIVersion     string         `yaml:"apiVersion"`
		Kind           string         `yaml:"kind"`
		Clusters       []namedCluster `yaml:"clusters"`
		Users          []namedUser    `yaml:"users"`
		Contexts       []namedContext `yaml:"contexts"`
		CurrentContext string         `yaml:"current-context"`
	}
	namedCluster struct {
		Name    string `yaml:"name"`
		Cluster struct {
			Server    string `yaml:"server"`
			Name      string `yaml:"tls-server-name,omitempty"`
			Authority string `yaml:"certificate-authority-data"`
		} `yaml:"cluster"`
	}
	namedUser struct {
		Name string `yaml:"name"`
		User struct {
			Certificate string `yaml:"client-certificate-data"`
			Key         string `yaml:"client-key-data"`
		} `yaml:"user"`
	}
	namedContext struct {
		Name    string `yaml:"name"`
		Context struct {
			Cluster string `yaml:"cluster"`
			User    string `yaml:"user"`
		} `yaml:"context"`
	}
)

// AdminKubeconfig issues a kubeconfig for an administrator. cluster is the name of the cluster in
// it, server the address of the API. The user is the one of oVirt, "admin@internal": the audit
// log of Kubernetes shows it with "ovks:" before it.
func (b *Bundle) AdminKubeconfig(cluster, server, user string, ttl time.Duration) (secret.Text, time.Time, error) {
	if user == "" {
		return secret.Text{}, time.Time{}, errors.New("a kubeconfig needs a user")
	}
	client, err := b.ClientCertificate(userPrefix+user, []string{AdminGroup}, ttl)
	if err != nil {
		return secret.Text{}, time.Time{}, err
	}
	text, err := b.kubeconfig(cluster, server, "", user, client)
	return text, client.ExpiresAt, err
}

// AutoscalerUser is the cluster-autoscaler of this service in the API of a cluster. The users of
// oVirt have an @ in their names.
const AutoscalerUser = userPrefix + "cluster-autoscaler"

// AutoscalerKubeconfig issues the kubeconfig of the cluster-autoscaler. Its rights are in the cluster
// (package addons). name is the one in the certificate of the API when server is not where it is, or "".
func (b *Bundle) AutoscalerKubeconfig(cluster, server, name string, ttl time.Duration) (secret.Text, error) {
	client, err := b.ClientCertificate(AutoscalerUser, nil, ttl)
	if err != nil {
		return secret.Text{}, err
	}
	return b.kubeconfig(cluster, server, name, AutoscalerUser, client)
}

func (b *Bundle) kubeconfig(cluster, server, name, user string, client Client) (secret.Text, error) {
	// unlike the user, the name of the entry has the cluster in it: kubectl merges the files of
	// several clusters by these names
	entry := user + "/" + cluster
	c := namedCluster{Name: cluster}
	c.Cluster.Server, c.Cluster.Name, c.Cluster.Authority = server, name, base64Of(b.CACertificate())
	u := namedUser{Name: entry}
	u.User.Certificate, u.User.Key = base64Of(client.Certificate), base64Of(client.Key.Reveal())
	x := namedContext{Name: cluster}
	x.Context.Cluster, x.Context.User = cluster, entry
	data, err := yaml.Marshal(kubeconfig{
		APIVersion: "v1", Kind: "Config", CurrentContext: cluster,
		Clusters: []namedCluster{c}, Users: []namedUser{u}, Contexts: []namedContext{x},
	})
	if err != nil {
		return secret.Text{}, errors.New("the kubeconfig cannot be written")
	}
	return secret.New(string(data)), nil
}

func base64Of(text string) string { return base64.StdEncoding.EncodeToString([]byte(text)) }
