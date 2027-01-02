// Package pki makes the certificate authorities of a cluster, the files its nodes get from them,
// and the client certificates of its administrators.
//
// The service makes the authorities, not the first control plane node: so the nodes do not have
// to pass keys to one another, and a kubeconfig is issued without a login on a node.
package pki

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
)

const (
	// secretName is the secret of a cluster with all of its authorities. They are one secret, so
	// that there is never a part of them.
	secretName = "pki"

	// authorityValidity is the one of kubeadm.
	authorityValidity = 10 * 365 * 24 * time.Hour
	// clockSkew is how far the clock of a node may be behind the one of the service.
	clockSkew = 10 * time.Minute

	directory = "/etc/kubernetes/pki/"
)

// authority is a certificate authority.
type authority struct {
	certificate *x509.Certificate
	key         crypto.Signer
	pair        pair
}

// pair is a certificate, or a public key, and the private key of it, in PEM.
type pair struct {
	Public  string `json:"public"`
	Private string `json:"private"`
}

// Bundle is what the certificates of a cluster come from. Its fields are not exported, and it
// prints without them: they are private keys.
type Bundle struct {
	cluster    authority
	frontProxy authority
	etcd       authority
	// serviceAccount signs the tokens of the service accounts
	serviceAccount pair
	// of is the cluster
	of uuid.UUID
}

// Cluster is the id of the cluster whose authorities these are.
func (b *Bundle) Cluster() uuid.UUID { return b.of }

// String keeps the keys out of logs.
func (b *Bundle) String() string { return "the certificate authorities of a cluster" }

// GoString is String, for %#v.
func (b *Bundle) GoString() string { return b.String() }

// File is a file of a node.
type File struct {
	Path string
	// Mode is the octal one, "0600".
	Mode    string
	Content secret.Text
}

// Secrets keeps the secrets of the clusters; *store.Store does.
type Secrets interface {
	ClusterSecret(ctx context.Context, cluster uuid.UUID, name string) (secret.Text, error)
	// AddClusterSecret stores a secret unless there is one, and returns the one that is stored.
	AddClusterSecret(ctx context.Context, cluster uuid.UUID, name string, value secret.Text) (secret.Text, error)
}

// Ensure returns the authorities of a cluster and makes them the first time. They never change:
// when two make them at once, both get the same.
func Ensure(ctx context.Context, secrets Secrets, cluster uuid.UUID) (*Bundle, error) {
	bundle, err := Load(ctx, secrets, cluster)
	if !errors.Is(err, store.ErrNotFound) {
		return bundle, err
	}
	if bundle, err = generate(time.Now()); err != nil {
		return nil, err
	}
	stored, err := secrets.AddClusterSecret(ctx, cluster, secretName, bundle.encode())
	if err != nil {
		return nil, err
	}
	return decode(stored, cluster)
}

// Load returns the authorities of a cluster, or store.ErrNotFound.
func Load(ctx context.Context, secrets Secrets, cluster uuid.UUID) (*Bundle, error) {
	stored, err := secrets.ClusterSecret(ctx, cluster, secretName)
	if err != nil {
		return nil, err
	}
	return decode(stored, cluster)
}

func generate(now time.Time) (*Bundle, error) {
	b := &Bundle{}
	// the names are the ones kubeadm gives
	for name, a := range map[string]*authority{
		"kubernetes": &b.cluster, "front-proxy-ca": &b.frontProxy, "etcd-ca": &b.etcd,
	} {
		made, err := newAuthority(name, now)
		if err != nil {
			return nil, err
		}
		*a = made
	}
	// RSA here: RS256 is the algorithm everybody who checks the tokens has to know
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, err
	}
	public, err := x509.MarshalPKIXPublicKey(key.Public())
	if err != nil {
		return nil, err
	}
	b.serviceAccount = pair{
		Public:  encodePEM("PUBLIC KEY", public),
		Private: encodePEM("RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(key)),
	}
	return b, nil
}

func newAuthority(name string, now time.Time) (authority, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return authority{}, err
	}
	serial, err := newSerial()
	if err != nil {
		return authority{}, err
	}
	template := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: name},
		DNSNames:              []string{name},
		NotBefore:             now.Add(-clockSkew),
		NotAfter:              now.Add(authorityValidity),
		KeyUsage:              x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	certificate, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		return authority{}, err
	}
	private, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return authority{}, err
	}
	return readAuthority(pair{Public: encodePEM("CERTIFICATE", certificate), Private: encodePEM("EC PRIVATE KEY", private)})
}

// readAuthority checks that the two belong together.
func readAuthority(p pair) (authority, error) {
	both, err := tls.X509KeyPair([]byte(p.Public), []byte(p.Private))
	if err != nil {
		return authority{}, err
	}
	key, ok := both.PrivateKey.(crypto.Signer)
	if !ok || !both.Leaf.IsCA {
		return authority{}, errors.New("it is no certificate authority")
	}
	return authority{certificate: both.Leaf, key: key, pair: p}, nil
}

func newSerial() (*big.Int, error) {
	// positive and up to 20 bytes, as RFC 5280 wants it
	return rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 159))
}

func encodePEM(kind string, der []byte) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}))
}

// stored is the form of a bundle in the database.
type stored struct {
	Cluster        pair `json:"cluster"`
	FrontProxy     pair `json:"front_proxy"`
	Etcd           pair `json:"etcd"`
	ServiceAccount pair `json:"service_account"`
}

func (b *Bundle) encode() secret.Text {
	// strings only: this cannot fail
	data, _ := json.Marshal(stored{b.cluster.pair, b.frontProxy.pair, b.etcd.pair, b.serviceAccount})
	return secret.New(string(data))
}

func decode(value secret.Text, cluster uuid.UUID) (*Bundle, error) {
	var s stored
	if err := json.Unmarshal([]byte(value.Reveal()), &s); err != nil {
		// without the error: it may show a part of the value
		return nil, errors.New("the certificate authorities of the cluster cannot be read")
	}
	b := &Bundle{serviceAccount: s.ServiceAccount, of: cluster}
	for _, part := range []struct {
		name string
		from pair
		to   *authority
	}{{"cluster", s.Cluster, &b.cluster}, {"front proxy", s.FrontProxy, &b.frontProxy}, {"etcd", s.Etcd, &b.etcd}} {
		a, err := readAuthority(part.from)
		if err != nil {
			return nil, fmt.Errorf("the certificate authority of the %s cannot be read: %w", part.name, err)
		}
		*part.to = a
	}
	return b, nil
}

// ControlPlaneFiles are the files a control plane node needs before kubeadm runs, the first node
// and the ones that join. kubeadm makes the other certificates from them on the node. They have
// the private keys of the cluster: no worker may get them.
func (b *Bundle) ControlPlaneFiles() []File {
	var files []File
	add := func(p pair, public, private string) {
		files = append(files,
			File{Path: directory + public, Mode: "0644", Content: secret.New(p.Public)},
			File{Path: directory + private, Mode: "0600", Content: secret.New(p.Private)})
	}
	add(b.cluster.pair, "ca.crt", "ca.key")
	add(b.frontProxy.pair, "front-proxy-ca.crt", "front-proxy-ca.key")
	add(b.etcd.pair, "etcd/ca.crt", "etcd/ca.key")
	add(b.serviceAccount, "sa.pub", "sa.key")
	return files
}

// CACertificate is the certificate of the cluster authority, in PEM. It is public.
func (b *Bundle) CACertificate() string { return b.cluster.pair.Public }

// CAHash is all a worker needs to know about the authorities: with it kubeadm recognizes the
// API of the cluster (discovery.bootstrapToken.caCertHashes).
func (b *Bundle) CAHash() string {
	sum := sha256.Sum256(b.cluster.certificate.RawSubjectPublicKeyInfo)
	return "sha256:" + hex.EncodeToString(sum[:])
}
