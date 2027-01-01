package httpapi

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
)

func TestNodeGroups(t *testing.T) {
	t.Parallel()
	s := startService(t)
	s.ovn.AddNetwork("nodes", "10.0.0.0/24")
	s.ovn.AddNetwork("other", "10.1.0.0/24")
	cluster := s.db.AddCluster(t, "prod")
	cluster.VnicProfileID = uuid.MustParse(s.engine.AddVnicProfile("nodes", "nodes"))
	s.db.Save(t, cluster)
	groups := clustersPath + "/" + cluster.ID.String() + "/node-groups"
	with := func(more string) string {
		return `{"name":"default","scaling":{"min_size":1,"desired_size":2,"max_size":5},"cpu":4,"memory_gb":8,"disk_size_gb":60` + more + `}`
	}

	if got := s.send(t, 200, get, groups, ""); strings.TrimSpace(got) != "[]" {
		t.Error(got)
	}
	contains(t, s.send(t, 422, post, groups, with(`,"vnic_profile_id":"`+s.engine.AddVnicProfile("other", "other")+`"`)),
		`"field":"vnic_profile_id"`, "is of the network other")
	contains(t, s.send(t, 422, post, groups, with(`,"vnic_profile_id":"`+uuid.NewString()+`"`)), "does not exist")
	var g openapi.NodeGroup
	if err := json.Unmarshal([]byte(s.send(t, 201, post, groups, with(`,"labels":{"pool":"default"},"vnic_profile_id":"`+
		s.engine.AddVnicProfile("second", "nodes")+`","taints":[{"key":"dedicated","effect":"NoSchedule"}]`))), &g); err != nil {
		t.Fatal(err)
	}
	if g.Status != openapi.NodeGroupStatusCREATING || g.Labels["pool"] != "default" || len(g.Taints) != 1 || g.AutoscalingGroupID != nil {
		t.Errorf("%+v", g)
	}
	contains(t, s.send(t, 409, post, groups, with("")), "with this name")
	s.db.ThinClusterMax = 7
	contains(t, s.send(t, 422, post, groups, strings.Replace(with(""), "default", "more", 1)), `"field":"scaling.max_size"`, "must be at most 2", "can have 7 workers")
	contains(t, s.send(t, 422, patch, "/v1/node-groups/"+g.ID.String(), `{"scaling":{"max_size":8}}`), `"field":"scaling.max_size"`, "must be at most 7")
	s.db.ThinClusterMax = 0
	contains(t, s.send(t, 422, post, groups, with(`,"os":"debian-13"`)), `"field":"os"`, "only of: rocky-9")
	contains(t, s.send(t, 422, patch, "/v1/node-groups/"+g.ID.String(), `{"os":"rocky-9"}`), "cannot be set")
	const debian = "/v1/kubernetes-versions/1.37/images/debian-13"
	s.send(t, 200, put, debian, `{"patch":"1.37.3","template_id":"`+s.engine.AddTemplate("debian")+`"}`)
	small := strings.NewReplacer(`"disk_size_gb":60`, `"disk_size_gb":1`, "default", "small").Replace(with(`,"os":"debian-13"`))
	contains(t, s.send(t, 422, post, groups, small), `"field":"disk_size_gb"`, "must be at least 10")
	var other openapi.NodeGroup
	if err := json.Unmarshal([]byte(s.send(t, 201, post, groups, strings.Replace(with(`,"os":"debian-13"`), "default", "debian", 1))), &other); err != nil {
		t.Fatal(err)
	}
	if g.Os != "rocky-9" || other.Os != "debian-13" {
		t.Errorf("%s, %s", g.Os, other.Os)
	}
	contains(t, s.send(t, 409, remove, debian, ""), "node group has this image")
	contains(t, s.send(t, 422, patch, "/v1/node-groups/"+other.ID.String(), `{"disk_size_gb":9}`), `"field":"disk_size_gb"`, "must be at least 10")
	upgrade := "/v1/node-groups/" + other.ID.String() + "/upgrade"
	contains(t, s.send(t, 200, post, upgrade, ""), `"platform_version":"1.37.3"`, `"upgrade_available":false`)
	s.send(t, 200, put, debian, `{"patch":"1.37.4","template_id":"`+s.engine.AddTemplate("debian again")+`"}`)
	contains(t, s.send(t, 200, get, "/v1/node-groups/"+other.ID.String(), ""), `"platform_version":"1.37.3"`, `"upgrade_available":true`)
	contains(t, s.send(t, 200, post, upgrade, ""), `"platform_version":"1.37.4"`, `"upgrade_available":false`, `"kubernetes_version":"1.37"`)
	contains(t, s.send(t, 404, post, "/v1/node-groups/"+uuid.NewString()+"/upgrade", ""), "not found")
	// nothing was made for it yet, so it is gone at once
	s.send(t, 202, remove, "/v1/node-groups/"+other.ID.String(), "")
	s.send(t, 204, remove, debian, "")

	external, path := uuid.NewString(), "/v1/node-groups/"+g.ID.String()
	s.db.Insert(t,
		&store.Resource{ClusterID: cluster.ID, NodeGroupID: &g.ID, Kind: store.ResourceAutoscalingGroup, Name: "ovks-1-ng-default", ExternalID: &external, Step: "x"},
		&store.Node{VMID: uuid.New(), ClusterID: cluster.ID, NodeGroupID: &g.ID, Name: "n", Role: "worker", BootstrapState: "Ready", BootstrapKeyHash: []byte("x"), KubernetesReady: true},
		&store.Node{VMID: uuid.New(), ClusterID: cluster.ID, Name: "m", Role: "control-plane", BootstrapState: "Ready", BootstrapKeyHash: []byte("x"), KubernetesReady: true},
	)
	for _, where := range []string{path, groups} {
		contains(t, s.send(t, 200, get, where, ""), external, `"autoscaling_group_name":"ovks-1-ng-default"`, `"nodes_ready":1`, `"desired_size":2`)
	}
	contains(t, s.send(t, 200, patch, path, `{"scaling":{"desired_size":4},"cpu":8}`), `"desired_size":4`, `"min_size":1`, `"cpu":8`, `"memory_gb":8`, `"pool":"default"`)
	contains(t, s.send(t, 200, patch, path, `{"labels":{},"taints":[]}`), `"labels":{}`, `"taints":[]`)
	contains(t, s.send(t, 422, patch, path, `{"scaling":{"max_size":3}}`), `"field":"scaling.desired_size"`)
	contains(t, s.send(t, 200, get, path, ""), `"max_size":5`)

	contains(t, s.send(t, 200, get, path, ""), `"autoscaling":false`)
	contains(t, s.send(t, 200, patch, path, `{"autoscaling":true,"scaling":{"desired_size":3}}`), `"autoscaling":true`, `"desired_size":3`)
	contains(t, s.send(t, 422, patch, path, `{"scaling":{"desired_size":4}}`), `"field":"scaling.desired_size"`, "follows the pods")
	contains(t, s.send(t, 200, patch, path, `{"scaling":{"max_size":2}}`), `"desired_size":2`, `"max_size":2`)
	contains(t, s.send(t, 200, patch, path, `{"scaling":{"min_size":4,"max_size":6}}`), `"desired_size":4`, `"min_size":4`)
	contains(t, s.send(t, 422, patch, path, `{"scaling":{"min_size":7}}`), "scaling")
	contains(t, s.send(t, 200, patch, path, `{"autoscaling":false,"scaling":{"desired_size":5}}`), `"autoscaling":false`, `"desired_size":5`)
	contains(t, s.send(t, 202, remove, path, ""), "DELETING")
	contains(t, s.send(t, 202, remove, path+"?force=true", ""), "DELETING")
	contains(t, s.send(t, 409, patch, path, `{"cpu":1}`), "is being deleted")
	if row, err := s.db.NodeGroup(t.Context(), g.ID); err != nil || !row.DeleteNow {
		t.Errorf("%v %+v", err, row)
	}

	nobody := uuid.NewString()
	for _, method := range []string{get, patch, remove} {
		contains(t, s.send(t, 404, method, "/v1/node-groups/"+nobody, "{}"), "Node group not found")
	}
	s.send(t, 404, get, clustersPath+"/"+nobody+"/node-groups", "")
	s.send(t, 404, post, clustersPath+"/"+nobody+"/node-groups", with(""))
	s.send(t, 202, remove, clustersPath+"/"+cluster.ID.String(), "")
	contains(t, s.send(t, 409, post, groups, strings.Replace(with(""), "default", "late", 1)), "being deleted")
}

// hooked is the store of a webhook.
type hooked struct {
	*store.Store
	touched []uuid.UUID
}

func (h *hooked) TouchGroup(_ context.Context, group uuid.UUID) (bool, error) {
	h.touched = append(h.touched, group)
	return true, nil
}

func TestWebhook(t *testing.T) {
	t.Parallel()
	const key = "shared"
	clusters, asked := &hooked{}, 0
	failing := false
	server := handlers{Options: Options{Clusters: clusters}}
	handler := newTest(t, t.Output(), map[string]Authenticator{"webhookSignature": WebhookSignature(func(context.Context) (secret.Text, error) {
		asked++
		if failing {
			return secret.Text{}, errors.New("no database")
		}
		return secret.New(key), nil
	})}, server)
	group := uuid.New()
	action := `{"Event":null,"LifecycleTransition":"autoscaling:EC2_INSTANCE_LAUNCHING","AutoScalingGroupId":"` + group.String() + `","EC2InstanceId":"` + uuid.NewString() + `","VmName":"n"}`
	action = strings.Replace(action, `"Event":null,`, "", 1)
	sign := func(key, timestamp, body string) string {
		mac := hmac.New(sha256.New, []byte(key))
		mac.Write([]byte(timestamp + "." + body))
		return "sha256=" + hex.EncodeToString(mac.Sum(nil))
	}
	at := func(d time.Duration) string { return strconv.FormatInt(time.Now().Add(d).Unix(), 10) }
	now := at(0)
	send := func(timestamp, signature, body string) int {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/hooks/v1/autoscaling", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Autoscaling-Timestamp", timestamp)
		r.Header.Set("X-Autoscaling-Signature", signature)
		answer := httptest.NewRecorder()
		handler.ServeHTTP(answer, r)
		return answer.Code
	}
	for name, c := range map[string]struct{ timestamp, signature, body string }{
		"nothing":          {"", "", action},
		"no time":          {"", sign(key, "", action), action},
		"no signature":     {now, "", action},
		"no prefix":        {now, strings.TrimPrefix(sign(key, now, action), "sha256="), action},
		"cut":              {now, sign(key, now, action)[:20], action},
		"another key":      {now, sign("other", now, action), action},
		"another body":     {now, sign(key, now, action), action + " "},
		"another time":     {at(time.Second * 5), sign(key, now, action), action},
		"too old":          {at(-6 * time.Minute), sign(key, at(-6*time.Minute), action), action},
		"from the future":  {at(6 * time.Minute), sign(key, at(6*time.Minute), action), action},
		"far in the past":  {"-9223372036854775808", sign(key, "-9223372036854775808", action), action},
		"not even a body ": {now, sign("", now, "{}"), "{}"},
	} {
		if code := send(c.timestamp, c.signature, c.body); code != http.StatusUnauthorized {
			t.Errorf("%s: %d", name, code)
		}
	}
	if len(clusters.touched) > 0 {
		t.Fatal("a message that was refused has an effect")
	}
	if asked > 5 {
		t.Errorf("the key was looked for %d times", asked)
	}
	for _, body := range []string{action, `{"Event":"autoscaling:TEST_NOTIFICATION","AutoScalingGroupId":"` + group.String() + `"}`, `{"Something":"new"}`} {
		if code := send(now, sign(key, now, body), body); code != http.StatusNoContent {
			t.Errorf("%d for %s", code, body)
		}
	}
	if len(clusters.touched) != 1 || clusters.touched[0] != group {
		t.Errorf("%v", clusters.touched)
	}
	if large := strings.Repeat(" ", maxBody+1); send(now, sign(key, now, large), large) != http.StatusRequestEntityTooLarge {
		t.Error("a body without an end")
	}
	failing = true
	if code := send(now, sign(key, now, action), action); code != http.StatusInternalServerError {
		t.Errorf("without the key: %d", code)
	}
}
