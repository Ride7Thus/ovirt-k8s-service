package pki

import (
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"strings"
	"testing"
	"time"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
)

func encoded(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(data)
}

// issue signs a token as the API of the cluster does.
func issue(t *testing.T, b *Bundle, claims map[string]any) string {
	t.Helper()
	block, _ := pem.Decode([]byte(b.serviceAccount.Private))
	key, err := x509.ParsePKCS1PrivateKey(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	text := encoded(t, map[string]any{"alg": "RS256", "kid": "k"}) + "." + encoded(t, claims)
	sum := sha256.Sum256([]byte(text))
	signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return text + "." + base64.RawURLEncoding.EncodeToString(signature)
}

func TestServiceAccountToken(t *testing.T) {
	now := time.Now()
	ours, err := generate(now)
	if err != nil {
		t.Fatal(err)
	}
	other, err := generate(now)
	if err != nil {
		t.Fatal(err)
	}
	const account = "system:serviceaccount:kube-system:csi"
	claims := func(changes ...any) map[string]any {
		c := map[string]any{"sub": account, "aud": []string{"else", "csi"}, "exp": now.Unix() + 600, "nbf": now.Unix(), "iss": "https://kubernetes"}
		for i := 0; i < len(changes); i += 2 {
			c[changes[i].(string)] = changes[i+1]
		}
		return c
	}
	good := issue(t, ours, claims())
	parts := strings.Split(good, ".")
	// signed with the public key as if it were a shared secret
	confused := encoded(t, map[string]any{"alg": "HS256"}) + "." + parts[1]
	mac := hmac.New(sha256.New, []byte(ours.serviceAccount.Public))
	mac.Write([]byte(confused))
	for name, c := range map[string]struct {
		token string
		want  error
	}{
		"good":           {good, nil},
		"one audience":   {issue(t, ours, claims("aud", "csi")), nil},
		"clock behind":   {issue(t, ours, claims("nbf", now.Unix()+30)), nil},
		"other cluster":  {issue(t, other, claims()), errToken},
		"changed":        {parts[0] + "." + encoded(t, claims("exp", now.Unix()+9999)) + "." + parts[2], errToken},
		"no signature":   {encoded(t, map[string]any{"alg": "none"}) + "." + parts[1] + ".", errToken},
		"shared secret":  {confused + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), errToken},
		"nothing":        {"", errToken},
		"no token":       {"a.b.c", errToken},
		"expired":        {issue(t, ours, claims("exp", now.Unix()-120)), errExpired},
		"without an end": {issue(t, ours, map[string]any{"sub": account, "aud": "csi"}), errExpired},
		"other audience": {issue(t, ours, claims("aud", []string{"https://kubernetes"})), errPurpose},
		"no audience":    {issue(t, ours, claims("aud", nil)), errPurpose},
		"other account":  {issue(t, ours, claims("sub", "system:serviceaccount:default:csi")), errPurpose},
	} {
		if err := ours.CheckServiceAccountToken(secret.New(c.token), "csi", account, now); err != c.want { //nolint:errorlint // the very ones
			t.Errorf("%s: %v, not %v", name, err, c.want)
		}
	}
	if err := ours.CheckServiceAccountToken(secret.New(issue(t, ours, claims("nbf", now.Unix()+600))), "csi", account, now); err == nil {
		t.Error("not valid yet")
	}
}
