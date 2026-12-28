package httpapi

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
)

// signatureAge is how far the time of a message may be off.
const signatureAge = 300 * time.Second

// WebhookSignature is the Authenticator of ovirt-autoscaling. key returns what both have in common.
func WebhookSignature(key func(context.Context) (secret.Text, error)) Authenticator {
	refused := &Error{Status: http.StatusUnauthorized, Detail: "The signature of the message is missing, wrong or too old"}
	return func(r *http.Request) (*http.Request, error) {
		timestamp := r.Header.Get("X-Autoscaling-Timestamp")
		sent, err := strconv.ParseInt(timestamp, 10, 64)
		if err != nil {
			return nil, refused
		}
		if now := time.Now().Unix(); sent < now-int64(signatureAge.Seconds()) || sent > now+int64(signatureAge.Seconds()) {
			return nil, refused
		}
		signature, has := strings.CutPrefix(r.Header.Get("X-Autoscaling-Signature"), "sha256=")
		got, err := hex.DecodeString(signature)
		if !has || err != nil || len(got) != sha256.Size {
			return nil, refused
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		shared, err := key(r.Context())
		if err != nil {
			return nil, err
		}
		mac := hmac.New(sha256.New, []byte(shared.Reveal()))
		_, _ = mac.Write([]byte(timestamp + "."))
		_, _ = mac.Write(body)
		if !shared.IsSet() || !hmac.Equal(got, mac.Sum(nil)) {
			return nil, refused
		}
		r = r.WithContext(r.Context())
		r.Body = io.NopCloser(bytes.NewReader(body))
		return r, nil
	}
}

// ReceiveAutoscalingMessage has the controller look at the cluster the message is about. It asks
// ovirt-autoscaling for the state itself: a message that is late, lost or repeated does no harm.
func (h handlers) ReceiveAutoscalingMessage(ctx context.Context, request openapi.ReceiveAutoscalingMessageRequestObject) (openapi.ReceiveAutoscalingMessageResponseObject, error) {
	if group := request.Body.AutoScalingGroupID; group != nil && request.Body.LifecycleTransition != nil {
		if _, err := h.Clusters.TouchGroup(ctx, *group); err != nil {
			return nil, err
		}
	}
	return openapi.ReceiveAutoscalingMessage204Response{}, nil
}
