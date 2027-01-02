// Package engine is the client of the oVirt engine: the sign-in, and what the parameters of a
// cluster are checked against.
package engine

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
)

const (
	// Name of the service.
	Name = "engine"

	// scope lets the services check the token
	scope = "ovirt-app-api ovirt-ext=token-info:validate"

	// maxExpiry is the end of the year 9999: JSON has no later time
	maxExpiry = 253402300799000
)

// Client calls the engine with one account.
type Client struct {
	base  string
	token *clients.Token
	api   clients.Transport
	sso   clients.Transport
}

// Template is a template of virtual machines.
type Template struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"`
	// Cluster is absent for a template of the whole data center.
	Cluster struct {
		ID string `json:"id"`
	} `json:"cluster"`
}

// VnicProfile is a vNIC profile with the name of its network. For a network of
// ovirt-provider-ovn it is the name there too, the only thing the two have in common.
type VnicProfile struct {
	ID          string
	Name        string
	NetworkID   string
	NetworkName string
	// DataCenterID is the one of the network, and so of the VMs that use it
	DataCenterID string
}

// parallel is how many requests the engine gets at once. It opens a connection to its database for each, up
// to a hundred, and each of them needs memory: more requests make a small engine slower, not faster.
const parallel = 10

// New makes the client. address is the one of the engine, https://<host>/ovirt-engine.
func New(address, username string, password secret.Text, web *http.Client) *Client {
	c := &Client{base: strings.TrimRight(address, "/")}
	c.token = clients.NewToken(func(ctx context.Context) (secret.Text, error) {
		token, _, err := c.SignIn(ctx, username, password)
		return token, err
	})
	c.sso = clients.Transport{Service: Name, HTTP: web, Message: message}
	c.api = clients.Transport{
		Service: Name, HTTP: web, Message: message,
		Token: c.token, Refused: []int{http.StatusUnauthorized}, Authorize: Authorize,
		Turns: make(chan struct{}, parallel),
	}
	return c
}

// Authorize puts an engine token into a request.
func Authorize(r *http.Request, token secret.Text) {
	r.Header.Set("Authorization", "Bearer "+token.Reveal())
}

// Token is the token of the account, for the services that accept the ones of the engine.
func (c *Client) Token() *clients.Token { return c.token }

// SignIn gets a token for a user, "admin@internal" for one, and tells when it ends: nil when the
// engine does not say.
func (c *Client) SignIn(ctx context.Context, username string, password secret.Text) (secret.Text, *time.Time, error) {
	form := url.Values{
		"grant_type": {"password"},
		"scope":      {scope},
		"username":   {username},
		"password":   {password.Reveal()},
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/sso/oauth/token", strings.NewReader(form.Encode()))
	if err != nil {
		return secret.Text{}, nil, err
	}
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Accept", "application/json")
	response, err := c.sso.Do(r)
	if err != nil {
		return secret.Text{}, nil, err
	}
	defer func() { _ = response.Body.Close() }()
	var answer struct {
		AccessToken string `json:"access_token"`
		// Expires is in milliseconds since 1970
		Expires     json.Number `json:"exp"`
		Error       string      `json:"error"`
		Description string      `json:"error_description"`
	}
	if err := c.sso.Decode(response, &answer); err != nil {
		return secret.Text{}, nil, err
	}
	// the engine may refuse with 200
	if answer.Error != "" {
		return secret.Text{}, nil, &clients.Error{
			Service: Name, Status: http.StatusUnauthorized, Message: cmp.Or(answer.Description, answer.Error),
		}
	}
	if answer.AccessToken == "" {
		return secret.Text{}, nil, &clients.UnansweredError{Service: Name, Err: errors.New("the answer has no token")}
	}
	return secret.New(answer.AccessToken), expiry(answer.Expires), nil
}

func expiry(milliseconds json.Number) *time.Time {
	at, err := milliseconds.Int64()
	// the engine sends the greatest number for "never"
	if err != nil || at <= 0 || at > maxExpiry {
		return nil
	}
	return new(time.UnixMilli(at).UTC())
}

// Version of the engine.
func (c *Client) Version(ctx context.Context) (string, error) {
	var api struct {
		ProductInfo struct {
			Version struct {
				FullVersion string `json:"full_version"`
			} `json:"version"`
		} `json:"product_info"`
	}
	if err := c.get(ctx, "", &api); err != nil {
		return "", err
	}
	return api.ProductInfo.Version.FullVersion, nil
}

// Template reads a template.
func (c *Client) Template(ctx context.Context, id string) (Template, error) {
	var t Template
	err := c.get(ctx, "/templates/"+url.PathEscape(id), &t)
	return t, err
}

// VnicProfile reads a vNIC profile and the name of its network.
func (c *Client) VnicProfile(ctx context.Context, id string) (VnicProfile, error) {
	var profile struct {
		ID      string `json:"id"`
		Name    string `json:"name"`
		Network struct {
			ID string `json:"id"`
		} `json:"network"`
	}
	if err := c.get(ctx, "/vnicprofiles/"+url.PathEscape(id), &profile); err != nil {
		return VnicProfile{}, err
	}
	var network struct {
		Name       string `json:"name"`
		DataCenter link   `json:"data_center"`
	}
	if err := c.get(ctx, "/networks/"+url.PathEscape(profile.Network.ID), &network); err != nil {
		return VnicProfile{}, err
	}
	return VnicProfile{
		ID: profile.ID, Name: profile.Name, NetworkID: profile.Network.ID, NetworkName: network.Name,
		DataCenterID: network.DataCenter.ID,
	}, nil
}

// VM is a virtual machine.
type VM struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"`
}

// VM reads a virtual machine. "Not found": it is deleted.
func (c *Client) VM(ctx context.Context, id string) (VM, error) {
	var vm VM
	err := c.get(ctx, "/vms/"+url.PathEscape(id), &vm)
	return vm, err
}

// NICs returns the VMs by the ids of their NICs, of those with a name that begins with prefix; "" is for all. This is
// what the engine writes as the device of a port in OVN; it does not find a VM by it.
func (c *Client) NICs(ctx context.Context, prefix string) (map[string]string, error) {
	var answer struct {
		VMs []struct {
			ID   string `json:"id"`
			NICs *struct {
				List []struct {
					ID string `json:"id"`
				} `json:"nic"`
			} `json:"nics"`
		} `json:"vm"`
	}
	query := url.Values{"follow": {"nics"}}
	if prefix != "" {
		query.Set("search", "name="+prefix+"*")
	}
	if err := c.get(ctx, "/vms?"+query.Encode(), &answer); err != nil {
		return nil, err
	}
	vms := map[string]string{}
	for _, vm := range answer.VMs {
		if vm.NICs == nil {
			return nil, errors.New("the engine does not tell the NICs of its VMs")
		}
		for _, nic := range vm.NICs.List {
			vms[nic.ID] = vm.ID
		}
	}
	return vms, nil
}

// HasSnapshots tells whether a VM has snapshots. The engine lets no disk go that is in one of them.
func (c *Client) HasSnapshots(ctx context.Context, vm string) (bool, error) {
	var answer struct {
		List []struct {
			// Type is "active" for the VM as it is
			Type string `json:"snapshot_type"`
		} `json:"snapshot"`
	}
	if err := c.get(ctx, "/vms/"+url.PathEscape(vm)+"/snapshots", &answer); err != nil {
		return false, err
	}
	for _, s := range answer.List {
		if s.Type != "active" {
			return true, nil
		}
	}
	return false, nil
}

func (c *Client) get(ctx context.Context, path string, out any) error {
	return c.api.JSON(ctx, http.MethodGet, c.base+"/api"+path, nil, out)
}

// errorPage is what the engine answers with 401, whatever format was asked for.
var errorPage = regexp.MustCompile(`(?s)^\s*<html><head><title>Error</title></head><body>(.*)</body></html>\s*$`)

// message reads the errors of the REST API and of the SSO.
func message(body []byte) string {
	var fault struct {
		Reason      string `json:"reason"`
		Detail      string `json:"detail"`
		Error       string `json:"error"`
		Description string `json:"error_description"`
	}
	if json.Unmarshal(body, &fault) != nil {
		if page := errorPage.FindSubmatch(body); page != nil {
			// its web server answers everything with 404 before the engine itself has started; the engine
			// has no page for that, so this must not pass for an object that is gone
			if text := html.UnescapeString(string(page[1])); !strings.HasPrefix(text, "404") {
				return text
			}
		}
		return ""
	}
	return cmp.Or(fault.Detail, fault.Reason, fault.Description, fault.Error)
}
