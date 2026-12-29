package pki

import (
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
)

// tokenSkew is how far the clocks of the cluster and of the service may be apart.
const tokenSkew = time.Minute

var (
	errToken   = errors.New("the token is not one of this cluster")
	errExpired = errors.New("the token has expired")
	errPurpose = errors.New("the token is for something else")
)

// audience is one name or several.
type audience []string

func (a *audience) UnmarshalJSON(data []byte) error {
	var one string
	if json.Unmarshal(data, &one) == nil {
		*a = audience{one}
		return nil
	}
	return json.Unmarshal(data, (*[]string)(a))
}

// CheckServiceAccountToken checks a token the API of the cluster has issued: that it is for the
// audience and of the service account, "system:serviceaccount:<namespace>:<name>". The cluster is not
// asked, so a token of an account that was deleted is good until its end.
func (b *Bundle) CheckServiceAccountToken(token secret.Text, wanted, account string, now time.Time) error {
	parts := strings.Split(token.Reveal(), ".")
	if len(parts) != 3 {
		return errToken
	}
	var header struct {
		Algorithm string `json:"alg"`
	}
	// the algorithm is not for the token to choose
	if !readPart(parts[0], &header) || header.Algorithm != "RS256" {
		return errToken
	}
	signature, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return errToken
	}
	block, _ := pem.Decode([]byte(b.serviceAccount.Public))
	if block == nil {
		return errors.New("the key of the service accounts cannot be read")
	}
	key, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return err
	}
	public, ok := key.(*rsa.PublicKey)
	if !ok {
		return errors.New("the key of the service accounts is no RSA key")
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if rsa.VerifyPKCS1v15(public, crypto.SHA256, sum[:], signature) != nil {
		return errToken
	}
	var claims struct {
		Subject   string   `json:"sub"`
		Audience  audience `json:"aud"`
		Expires   float64  `json:"exp"`
		NotBefore float64  `json:"nbf"`
	}
	if !readPart(parts[1], &claims) {
		return errToken
	}
	seconds, skew := float64(now.Unix()), tokenSkew.Seconds()
	switch {
	// also one without an end: those are the old ones in a Secret
	case seconds > claims.Expires+skew:
		return errExpired
	case seconds < claims.NotBefore-skew:
		return errors.New("the token is not valid yet")
	case claims.Subject != account || !slices.Contains(claims.Audience, wanted):
		return errPurpose
	}
	return nil
}

func readPart(part string, into any) bool {
	data, err := base64.RawURLEncoding.DecodeString(part)
	return err == nil && json.Unmarshal(data, into) == nil
}
