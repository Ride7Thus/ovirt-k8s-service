package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/validation"
)

// operation is one method of one path of the contract.
type operation struct {
	route routers.Route
	// security are the names of the schemes, any of which is enough; none: anybody may call it
	security []string
}

// operations reads the contract.
func operations() ([]operation, error) {
	doc, err := openapi3.NewLoader().LoadFromData(openapi.Contract)
	if err != nil {
		return nil, fmt.Errorf("the API contract: %w", err)
	}
	var all []operation
	for path, item := range doc.Paths.Map() {
		for method, op := range item.Operations() {
			security := doc.Security
			if op.Security != nil {
				security = *op.Security
			}
			var schemes []string
			for _, alternative := range security {
				if len(alternative) != 1 {
					return nil, fmt.Errorf("the API contract: %s: one security scheme per alternative", op.OperationID)
				}
				for scheme := range alternative {
					schemes = append(schemes, scheme)
				}
			}
			all = append(all, operation{
				route:    routers.Route{Spec: doc, Path: path, PathItem: item, Method: method, Operation: op},
				security: schemes,
			})
		}
	}
	return all, nil
}

// uuidFormat takes any UUID: many ids of oVirt, e.g. of vNIC profiles, are none of RFC 4122.
var uuidFormat = openapi3.NewRegexpFormatValidator(
	`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// validate checks a request against the contract and fills in the defaults. The mux has matched
// the request to the path of the operation already.
func (o *operation) validate(r *http.Request) error {
	params := map[string]string{}
	for _, parameters := range []openapi3.Parameters{o.route.PathItem.Parameters, o.route.Operation.Parameters} {
		for _, p := range parameters {
			if p.Value.In == openapi3.ParameterInPath {
				params[p.Value.Name] = r.PathValue(p.Value.Name)
			}
		}
	}
	err := openapi3filter.ValidateRequest(r.Context(), &openapi3filter.RequestValidationInput{
		Request:    r,
		PathParams: params,
		Route:      &o.route,
		Options: &openapi3filter.Options{
			MultiError: true,
			// done before, by api.authenticate
			AuthenticationFunc: func(context.Context, *openapi3filter.AuthenticationInput) error { return nil },
			SchemaValidationOptions: []openapi3.SchemaValidationOption{
				openapi3.EnableFormatValidation(),
				openapi3.WithStringFormatValidator("uuid", uuidFormat),
			},
		},
	})
	if err == nil {
		return nil
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return tooLarge
	}
	var errs validation.Errors
	collect(&errs, "", err)
	return errs
}

// collect turns the errors of kin-openapi into fields and messages. The texts of the library
// are not used as they are: they may repeat the value.
func collect(errs *validation.Errors, parameter string, err error) {
	add := func(field, message string) {
		*errs = append(*errs, openapi.FieldError{Field: field, Message: message})
	}
	switch e := err.(type) { //nolint:errorlint // walks the tree itself, level by level
	case openapi3.MultiError:
		for _, nested := range e {
			collect(errs, parameter, nested)
		}
	case *openapi3filter.RequestError:
		var schemaErr *openapi3.SchemaError
		var multi openapi3.MultiError
		bySchema := errors.As(e.Err, &schemaErr) || errors.As(e.Err, &multi)
		switch {
		case e.Parameter != nil && bySchema:
			collect(errs, e.Parameter.Name, e.Err)
		case e.Parameter != nil:
			add(e.Parameter.Name, "must be "+typeName(e.Parameter.Schema.Value))
		case bySchema:
			collect(errs, "", e.Err)
		case errors.Is(e.Err, openapi3filter.ErrInvalidRequired):
			add("", "the request needs a JSON body")
		case e.Err == nil:
			add("", "Content-Type must be application/json")
		default:
			add("", "the body is not valid JSON")
		}
	case *openapi3.SchemaError:
		path := e.JSONPointer()
		if parameter != "" {
			path = append([]string{parameter}, path...)
		}
		field, message := strings.Join(path, "."), schemaMessage(e)
		var unknown string
		if _, err := fmt.Sscanf(e.Reason, "property %q is unsupported", &unknown); err == nil {
			field, message = strings.Join(append(path, unknown), "."), "there is no such field, or it cannot be set"
		}
		add(field, message)
	default:
		add(parameter, "is not valid")
	}
}

func schemaMessage(e *openapi3.SchemaError) string {
	s := e.Schema
	if m, ok := s.Extensions["x-message"].(string); ok &&
		slices.Contains([]string{"pattern", "minLength", "maxLength"}, e.SchemaField) {
		return m
	}
	switch e.SchemaField {
	case "required":
		return "is required"
	case "nullable":
		return "must not be null"
	case "type":
		return "must be " + typeName(s)
	case "format":
		if s.Format == "uuid" {
			return "must be a UUID"
		}
		if s.Type.Is("integer") {
			return "is out of range"
		}
	case "enum":
		values := make([]string, len(s.Enum))
		for i, v := range s.Enum {
			values[i] = fmt.Sprint(v)
		}
		return "must be one of: " + strings.Join(values, ", ")
	case "minimum":
		return fmt.Sprintf("must be at least %v", *s.Min)
	case "maximum":
		return fmt.Sprintf("must be at most %v", *s.Max)
	case "minLength":
		if s.MinLength == 1 {
			return "must not be empty"
		}
		return fmt.Sprintf("must have at least %d characters", s.MinLength)
	case "maxLength":
		return fmt.Sprintf("must have at most %d characters", *s.MaxLength)
	case "maxItems":
		return fmt.Sprintf("must have at most %d items", *s.MaxItems)
	}
	return "is not valid"
}

var vowel = regexp.MustCompile(`^[aeiou]`)

func typeName(s *openapi3.Schema) string {
	if s.Type == nil || len(*s.Type) == 0 {
		return "valid"
	}
	name := (*s.Type)[0]
	if vowel.MatchString(name) {
		return "an " + name
	}
	return "a " + name
}
