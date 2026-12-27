package openapi_test

import (
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
)

func load(t *testing.T) *openapi3.T {
	t.Helper()
	doc, err := openapi3.NewLoader().LoadFromData(openapi.Contract)
	if err != nil {
		t.Fatal(err)
	}
	return doc
}

func TestContractIsValid(t *testing.T) {
	if err := load(t).Validate(t.Context()); err != nil {
		t.Error(err)
	}
}

// walk visits the properties of a schema and of all schemas in it.
func walk(s *openapi3.Schema, path string, visit func(path, name string, property *openapi3.Schema)) {
	for name, property := range s.Properties {
		visit(path+"."+name, name, property.Value)
		walk(property.Value, path+"."+name, visit)
	}
	if s.Items != nil {
		walk(s.Items.Value, path, visit)
	}
	if s.AdditionalProperties.Schema != nil {
		walk(s.AdditionalProperties.Schema.Value, path, visit)
	}
	for _, part := range slices.Concat(s.AllOf, s.AnyOf, s.OneOf) {
		walk(part.Value, path, visit)
	}
}

// No answer has a secret, but for the three whose purpose it is to hand one out.
func TestAnswersHaveNoSecrets(t *testing.T) {
	suspicious := regexp.MustCompile(`(?i)secret|password|token|key|private|credential|kubeconfig|content|kubeadm`)
	allowed := []string{
		"createToken.token",
		"createKubeconfig.kubeconfig",
		"bootstrapNode.files.content",
		"bootstrapNode.kubeadm_config",
	}
	// not secret at all
	public := []string{"ssh_authorized_keys", "key"}
	seen := map[string]bool{}
	for _, item := range load(t).Paths.Map() {
		for _, op := range item.Operations() {
			for _, response := range op.Responses.Map() {
				media := response.Value.Content.Get("application/json")
				if media == nil {
					continue
				}
				walk(media.Schema.Value, op.OperationID, func(path, name string, _ *openapi3.Schema) {
					if !suspicious.MatchString(name) || slices.Contains(public, name) {
						return
					}
					seen[path] = true
					if !slices.Contains(allowed, path) {
						t.Errorf("%s looks like a secret", path)
					}
				})
			}
		}
	}
	for _, path := range allowed {
		if !seen[path] {
			t.Errorf("%s is not in the contract any more", path)
		}
	}
}

// A default in a change would reset what the client left out.
func TestChangesHaveNoDefaults(t *testing.T) {
	for path, item := range load(t).Paths.Map() {
		if item.Patch == nil {
			continue
		}
		schema := item.Patch.RequestBody.Value.Content.Get("application/json").Schema.Value
		walk(schema, path, func(path, _ string, property *openapi3.Schema) {
			// an item of a list is replaced as a whole
			if property.Default != nil && !strings.Contains(path, ".taints.") {
				t.Errorf("%s has a default", path)
			}
		})
	}
}

// Requests of users are closed schemas: a misspelled field is an error, not ignored.
func TestRequestsAreClosed(t *testing.T) {
	for path, item := range load(t).Paths.Map() {
		if strings.HasPrefix(path, "/hooks/") {
			continue
		}
		for _, op := range item.Operations() {
			if op.RequestBody == nil {
				continue
			}
			check := func(path, _ string, s *openapi3.Schema) {
				if len(s.Properties) > 0 && (s.AdditionalProperties.Has == nil || *s.AdditionalProperties.Has) {
					t.Errorf("%s takes unknown fields", path)
				}
			}
			schema := op.RequestBody.Value.Content.Get("application/json").Schema.Value
			check(op.OperationID, "", schema)
			walk(schema, op.OperationID, check)
		}
	}
}
