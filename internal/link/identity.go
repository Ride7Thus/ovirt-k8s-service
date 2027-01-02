package link

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"sync"
	"time"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
)

const (
	// Name is the one the service has for the clusters. No DNS server knows it.
	Name = "service.ovks.internal"

	authoritySecret = "clusters-ca"
	authorityTTL    = 30 * 365 * 24 * time.Hour
	certificateTTL  = 30 * 24 * time.Hour
	// clockSkew is how far the clock of a VM may be behind
	clockSkew = time.Hour
)

// Values keeps secrets of the service itself; *store.Store does.
type Values interface {
	// ServiceValue returns a stored secret; the first call stores what create returns.
	ServiceValue(ctx context.Context, name string, create func() (secret.Text, error)) (secret.Text, error)
}

// Identity is the certificate authority the service proves itself with to the clusters. The VMs get
// its certificate when they are made, so it never changes.
type Identity struct {
	certificate *x509.Certificate
	key         *ecdsa.PrivateKey
	pem         string

	mu      sync.Mutex
	current *tls.Certificate
	now     func() time.Time
}

// LoadIdentity returns the identity of the service and makes it the first time.
func LoadIdentity(ctx context.Context, values Values) (*Identity, error) {
	stored, err := values.ServiceValue(ctx, authoritySecret, newAuthority)
	if err != nil {
		return nil, err
	}
	pair, err := tls.X509KeyPair([]byte(stored.Reveal()), []byte(stored.Reveal()))
	if err != nil {
		return nil, errors.New("the certificate authority for the clusters cannot be read")
	}
	key, ok := pair.PrivateKey.(*ecdsa.PrivateKey)
	if !ok {
		return nil, errors.New("the certificate authority for the clusters has no ECDSA key")
	}
	return &Identity{
		certificate: pair.Leaf, key: key, now: time.Now,
		pem: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: pair.Leaf.Raw})),
	}, nil
}

// Authority is the certificate of the authority, in PEM. It is public.
func (i *Identity) Authority() string { return i.pem }

// TLS is the configuration of the server.
func (i *Identity) TLS() *tls.Config {
	return &tls.Config{
		MinVersion:     tls.VersionTLS12,
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return i.serving() },
	}
}

// serving returns the certificate of the server and makes the next one in time.
func (i *Identity) serving() (*tls.Certificate, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	now := i.now()
	if i.current != nil && now.Before(i.current.Leaf.NotAfter.Add(-certificateTTL/2)) {
		return i.current, nil
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	template, err := newTemplate(Name, now, certificateTTL)
	if err != nil {
		return nil, err
	}
	template.DNSNames = []string{Name}
	template.KeyUsage = x509.KeyUsageDigitalSignature
	template.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
	der, err := x509.CreateCertificate(rand.Reader, template, i.certificate, key.Public(), i.key)
	if err != nil {
		return nil, err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	i.current = &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}
	return i.current, nil
}

func newTemplate(name string, now time.Time, ttl time.Duration) (*x509.Certificate, error) {
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, err
	}
	return &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: name, Organization: []string{"ovirt-k8s-service"}},
		NotBefore: now.Add(-clockSkew), NotAfter: now.Add(ttl), BasicConstraintsValid: true,
	}, nil
}

func newAuthority() (secret.Text, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return secret.Text{}, err
	}
	template, err := newTemplate("ovirt-k8s-service clusters", time.Now(), authorityTTL)
	if err != nil {
		return secret.Text{}, err
	}
	template.IsCA, template.MaxPathLenZero = true, true
	template.KeyUsage = x509.KeyUsageCertSign
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		return secret.Text{}, err
	}
	private, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return secret.Text{}, err
	}
	return secret.New(string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})) +
		string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: private}))), nil
}
