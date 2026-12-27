package secret_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/sirupsen/logrus"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/logging"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
)

type holder struct {
	Token secret.Text `json:"token"`
}

func TestSecretIsNeverPrinted(t *testing.T) {
	const value = "s3cret-value"
	h := holder{Token: secret.New(value)}

	var logs bytes.Buffer
	logger, err := logging.New(&logs, "info")
	if err != nil {
		t.Fatal(err)
	}
	logger.WithField("token", h.Token).Info("direct")
	logger.WithField("holder", h).Info("nested")
	logger.Infof("in the message: %v %+v", h.Token, h)
	var text bytes.Buffer // the other format of logrus
	logger.SetOutput(&text)
	logger.SetFormatter(&logrus.TextFormatter{})
	logger.WithField("token", h.Token).WithField("holder", h).Info("text")

	encoded, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	outputs := map[string]string{"log": logs.String(), "text log": text.String(), "json": string(encoded)}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x"} {
		outputs[verb] = fmt.Sprintf(verb, h.Token)
		outputs["struct "+verb] = fmt.Sprintf(verb, h)
	}
	hexValue := fmt.Sprintf("%x", value)
	for name, out := range outputs {
		if strings.Contains(out, value) || strings.Contains(out, hexValue) {
			t.Errorf("%s shows the secret: %s", name, out)
		}
		if !strings.Contains(out, "***") {
			t.Errorf("%s has no mask: %s", name, out)
		}
	}
	if h.Token.Reveal() != value {
		t.Error("Reveal does not return the value")
	}
}

func TestEmptySecret(t *testing.T) {
	var s secret.Text
	if s.IsSet() || s.String() != "" {
		t.Errorf("an empty secret looks set: %q", s.String())
	}
}
