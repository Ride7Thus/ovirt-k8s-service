package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients"
)

// Image is a disk to make a template of.
type Image struct {
	// Name of the template, and of its disk
	Name        string
	Description string
	// Cluster and StorageDomain are names
	Cluster, StorageDomain string
	// Nic is the name of its only NIC, without a network
	Nic string
	// VirtualSize and Size are in bytes: of the disk, and of its qcow2 file
	VirtualSize, Size int64
	Content           io.Reader
}

const imageMemory = 4 << 30

// slow is after how many questions the administrator is told that something takes long, 15 minutes.
const slow = 300

type (
	object = map[string]any
	entity struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	transfer struct {
		ID          string `json:"id"`
		Phase       string `json:"phase"`
		TransferURL string `json:"transfer_url"`
		ProxyURL    string `json:"proxy_url"`
	}
)

// Importer makes templates of images.
type Importer struct {
	*Client
	// Web sends the content to a host, which has a certificate of the engine; without a timeout
	Web *http.Client
	// Say tells the progress
	Say func(format string, values ...any)
	// Pause is how long to wait before the engine is asked again
	Pause time.Duration
}

// FindTemplate returns the id of a template that is ready, "" when there is none with the name.
func (c *Client) FindTemplate(ctx context.Context, name string) (string, error) {
	var answer struct {
		Templates []Template `json:"template"`
	}
	if err := c.get(ctx, "/templates?search="+url.QueryEscape("name="+name), &answer); err != nil {
		return "", err
	}
	for _, t := range answer.Templates {
		if t.Name == name {
			if t.Status != "ok" {
				return "", fmt.Errorf("the template %s is in the status %q", name, t.Status)
			}
			return t.ID, nil
		}
	}
	return "", nil
}

// Import uploads the image and makes a template of it. What it made on the way is removed again,
// whatever comes of it.
func (i *Importer) Import(ctx context.Context, image Image) (id string, err error) {
	var disk, vm entity
	// the context may be done already
	cleaning := context.WithoutCancel(ctx)
	defer func() {
		if vm.ID != "" {
			// with the disk, if it has it by now
			err = errors.Join(err, i.remove(cleaning, "/vms/"+vm.ID))
		}
		if disk.ID != "" && id == "" {
			err = errors.Join(err, i.remove(cleaning, "/disks/"+disk.ID))
		}
	}()

	if err := i.post(ctx, "/disks", object{
		"name": image.Name, "description": image.Description, "format": "cow", "sparse": true,
		"provisioned_size": image.VirtualSize, "initial_size": image.Size,
		"storage_domains": object{"storage_domain": []object{{"name": image.StorageDomain}}},
	}, &disk); err != nil {
		return "", fmt.Errorf("the disk: %w", err)
	}
	if err := i.ready(ctx, "/disks/"+disk.ID, "ok"); err != nil {
		return "", fmt.Errorf("the disk: %w", err)
	}
	i.Say("Uploading %d MiB", image.Size>>20)
	if err := i.upload(ctx, disk.ID, image); err != nil {
		return "", fmt.Errorf("the upload: %w", err)
	}

	i.Say("Making the template")
	if err := i.post(ctx, "/vms", object{
		"name": image.Name, "description": image.Description,
		"cluster": object{"name": image.Cluster}, "template": object{"name": "Blank"},
		"type": "server", "memory": int64(imageMemory), "cpu": object{"topology": object{"sockets": 2, "cores": 1, "threads": 1}},
		"os": object{"type": "rhel_9x64", "boot": object{"devices": object{"device": []string{"hd"}}}},
	}, &vm); err != nil {
		return "", fmt.Errorf("the VM of the template: %w", err)
	}
	if err := i.ready(ctx, "/vms/"+vm.ID, "down"); err != nil {
		return "", fmt.Errorf("the VM of the template: %w", err)
	}
	if err := i.post(ctx, "/vms/"+vm.ID+"/nics", object{"name": image.Nic, "interface": "virtio"}, nil); err != nil {
		return "", fmt.Errorf("the NIC of the template: %w", err)
	}
	if err := i.post(ctx, "/vms/"+vm.ID+"/diskattachments", object{
		"bootable": true, "active": true, "interface": "virtio_scsi", "disk": object{"id": disk.ID},
	}, nil); err != nil {
		return "", fmt.Errorf("the disk of the template: %w", err)
	}
	disk.ID = ""
	var template entity
	if err := i.post(ctx, "/templates", object{
		"name": image.Name, "description": image.Description, "vm": object{"id": vm.ID},
	}, &template); err != nil {
		return "", fmt.Errorf("the template: %w", err)
	}
	if err := i.ready(ctx, "/templates/"+template.ID, "ok"); err != nil {
		return "", fmt.Errorf("the template: %w", err)
	}
	return template.ID, nil
}

func (i *Importer) post(ctx context.Context, path string, in, out any) error {
	return i.api.JSON(ctx, http.MethodPost, i.base+"/api"+path, in, out)
}

// remove deletes what the engine may still be at work with.
func (i *Importer) remove(ctx context.Context, path string) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	for {
		err := i.api.JSON(ctx, http.MethodDelete, i.base+"/api"+path, nil, nil)
		if err == nil || clients.IsNotFound(err) {
			return nil
		}
		if !i.wait(ctx) {
			return fmt.Errorf("%s is left behind, delete it: %w", path[1:], err)
		}
	}
}

func (i *Importer) wait(ctx context.Context) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(i.Pause):
		return true
	}
}

// ready waits until an object has a status.
// It waits without an end: a slow storage may take long. But the engine may also have lost its task, and then the
// object stays locked.
func (i *Importer) ready(ctx context.Context, path, status string) error {
	for asked := 1; ; asked++ {
		var e entity
		if err := i.get(ctx, path, &e); err != nil {
			return err
		}
		switch e.Status {
		case status:
			return nil
		case "illegal":
			return fmt.Errorf("it is in the status %q", e.Status)
		}
		if asked%slow == 0 {
			i.Say("Still waiting after %s, the engine says %q. If no host is at work on it, the engine has lost the task: "+
				"interrupt this, restart ovirt-engine, delete what is left of it and run this again",
				(time.Duration(asked) * i.Pause).Round(time.Second), e.Status)
		}
		if !i.wait(ctx) {
			return ctx.Err()
		}
	}
}

func (i *Importer) upload(ctx context.Context, disk string, image Image) error {
	var t transfer
	if err := i.post(ctx, "/imagetransfers", object{
		"disk": object{"id": disk}, "direction": "upload", "format": "cow", "timeout_policy": "cancel",
	}, &t); err != nil {
		return err
	}
	path := "/imagetransfers/" + t.ID
	cancel := func(err error) error {
		ctx, stop := context.WithTimeout(context.WithoutCancel(ctx), clients.Timeout)
		defer stop()
		_ = i.post(ctx, path+"/cancel", object{}, nil)
		return err
	}
	for t.Phase != "transferring" {
		if t.Phase != "initializing" && t.Phase != "unknown" {
			return cancel(fmt.Errorf("the transfer is in the phase %q", t.Phase))
		}
		if !i.wait(ctx) {
			return cancel(ctx.Err())
		}
		if err := i.get(ctx, path, &t); err != nil {
			return cancel(err)
		}
	}
	if err := i.send(ctx, i.address(ctx, t), image); err != nil {
		return cancel(err)
	}
	if err := i.post(ctx, path+"/finalize", object{}, nil); err != nil {
		return cancel(err)
	}
	for {
		err := i.get(ctx, path, &t)
		// the engine forgets the transfer after a while; the disk tells what came of it
		if clients.IsNotFound(err) || err == nil && t.Phase == "finished_success" {
			return i.ready(ctx, "/disks/"+disk, "ok")
		}
		if err != nil {
			return err
		}
		if t.Phase != "transferring" && t.Phase != "finalizing_success" {
			return fmt.Errorf("the transfer is in the phase %q", t.Phase)
		}
		if !i.wait(ctx) {
			return ctx.Err()
		}
	}
}

// address is the one of the host, or of the proxy on the engine when the host cannot be reached
// from here.
func (i *Importer) address(ctx context.Context, t transfer) string {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, http.MethodOptions, t.TransferURL, nil)
	if err == nil {
		response, err := i.Web.Do(r) // #nosec G704 -- the address comes from the engine
		if err == nil {
			_ = response.Body.Close()
			return t.TransferURL
		}
	}
	return cmp.Or(t.ProxyURL, t.TransferURL)
}

func (i *Importer) send(ctx context.Context, address string, image Image) error {
	r, err := http.NewRequestWithContext(ctx, http.MethodPut, address, io.NopCloser(image.Content))
	if err != nil {
		return errors.New("the engine gave no address for the content")
	}
	r.ContentLength = image.Size
	r.Header.Set("Content-Type", "application/octet-stream")
	response, err := i.Web.Do(r) // #nosec G704 -- the address comes from the engine
	if err != nil {
		// not the address around it: who knows it may write
		var wrapped *url.Error
		if errors.As(err, &wrapped) {
			err = wrapped.Err
		}
		return err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("the host answered %s", response.Status)
	}
	return nil
}
