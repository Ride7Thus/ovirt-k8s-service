package kube

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	zonesBegin = "# ovirt-k8s-service begin"
	zonesEnd   = "# ovirt-k8s-service end"
)

var ourZones = regexp.MustCompile(`(?s)\n*` + zonesBegin + `.*?` + zonesEnd + `\n*`)

// SetNames makes CoreDNS answer for the domains of OVN itself that a name has no IPv6 address, and tells whether that is
// new. OVN has IPv4 addresses only and asks a real DNS server for the others, which does not know the name at all. The
// resolver of Alpine (musl) takes that for an answer to both questions, and finds nothing.
func (c *Cluster) SetNames(ctx context.Context, domains []string) (bool, error) {
	maps := c.api.CoreV1().ConfigMaps(metav1.NamespaceSystem)
	config, err := maps.Get(ctx, "coredns", metav1.GetOptions{})
	if err != nil {
		return false, fmt.Errorf("the configuration of CoreDNS: %w", err)
	}
	text := corefile(config.Data["Corefile"], domains)
	if text == config.Data["Corefile"] {
		return false, nil
	}
	config.Data["Corefile"] = text
	// its version is in it: what somebody else has changed meanwhile stays
	if _, err := maps.Update(ctx, config, metav1.UpdateOptions{FieldManager: "ovirt-k8s-service"}); err != nil {
		return false, fmt.Errorf("the configuration of CoreDNS: %w", err)
	}
	return true, nil
}

// corefile is the configuration with zones for the domains after what others have written. A domain they have a zone for
// is theirs: with two of them CoreDNS would not start.
func corefile(text string, domains []string) string {
	others := ourZones.ReplaceAllString(text, "\n")
	zones := ""
	for _, domain := range domains {
		if regexp.MustCompile(`(?m)^[^#\n]*(^|[\s,/])` + regexp.QuoteMeta(domain) + `\.?(:\d+)?[\s,][^\n]*\{`).MatchString(others) {
			continue
		}
		zones += domain + `:53 {
    errors
    template IN AAAA . {
        rcode NOERROR
    }
    forward . /etc/resolv.conf
    cache 30
}
`
	}
	if zones == "" {
		if !strings.Contains(text, zonesBegin) {
			return text
		}
		return others
	}
	return strings.TrimRight(others, "\n") + "\n" + zonesBegin + "\n" + zones + zonesEnd + "\n"
}
