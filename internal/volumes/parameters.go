package volumes

import (
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/validation"
)

// The parameters of a StorageClass, the same as with an account of the engine in the driver.
const (
	storageDomainName            = "storageDomainName"
	storageDomainSelectionPolicy = "storageDomainSelectionPolicy"
	diskProfileName              = "diskProfileName"
	thinProvisioning             = "thinProvisioning"
	// leastUsed is the only policy: the storage domain with the most space
	leastUsed = "leastUsed"
)

type parameters struct {
	domain, profile string
	thin            bool
}

func readParameters(given *map[string]string) (parameters, error) {
	p := parameters{thin: true}
	if given == nil {
		return p, nil
	}
	var errs validation.Errors
	add := func(name, message string) {
		errs = append(errs, openapi.FieldError{Field: "parameters." + name, Message: message})
	}
	for _, name := range slices.Sorted(maps.Keys(*given)) {
		value := (*given)[name]
		switch {
		case name == storageDomainName:
			p.domain = value
		case name == diskProfileName:
			p.profile = value
		case name == storageDomainSelectionPolicy:
			if value != "" && value != leastUsed {
				add(name, "must be "+leastUsed)
			}
		case name == thinProvisioning:
			thin, err := strconv.ParseBool(value)
			if value != "" && err != nil {
				add(name, "must be true or false")
			}
			p.thin = thin || value == ""
		// for the driver itself, or from the sidecar
		case strings.EqualFold(name, "fsType"), strings.HasPrefix(name, "csi.storage.k8s.io/"):
		default:
			add(name, "there is no such parameter")
		}
	}
	if p.domain != "" && p.profile != "" {
		add(diskProfileName, "cannot be used together with "+storageDomainName)
	}
	if len(errs) > 0 {
		return p, errs
	}
	return p, nil
}
