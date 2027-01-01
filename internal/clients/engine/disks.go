package engine

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients"
)

// The statuses of a Disk.
const (
	DiskOK = "ok"
	// DiskLocked: the engine is at work with it
	DiskLocked = "locked"
)

// diskInterface has the disk in the VM with its id as the serial number, also when it is attached
// while the VM runs.
const diskInterface = "virtio_scsi"

// Disk is a virtual disk.
type Disk struct {
	ID     string
	Status string
	// Size is in bytes. While the disk is made larger it is the old one.
	Size int64
	// VMs are the ids of the ones it is attached to
	VMs []string
}

// NewDisk is a disk to make.
type NewDisk struct {
	// ID is the one the disk gets. The engine makes no second disk with it.
	ID                string
	Name, Description string
	// Size is in bytes
	Size int64
	// StorageDomain and DiskProfile are ids; without a profile the engine takes one
	StorageDomain, DiskProfile string
	// Format is raw or cow
	Format string
	Sparse bool
}

// Attachment is a disk of a VM.
type Attachment struct {
	Interface string `json:"interface"`
	// Active: the VM sees the disk, or will when it starts
	Active bool `json:"active,string"`
}

// StorageDomain is a place for disks.
type StorageDomain struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Type is data for the ones with disks
	Type string `json:"type"`
	// Available is in bytes, 0 when the engine does not know it: the domain is not active
	Available int64 `json:"available,string"`
	Storage   struct {
		// Type is the kind of the storage: nfs, iscsi, fcp...
		Type string `json:"type"`
	} `json:"storage"`
	DataCenters struct {
		List []link `json:"data_center"`
	} `json:"data_centers"`
}

// In tells whether the VMs of a data center can have disks of it.
func (d *StorageDomain) In(dataCenter string) bool {
	for _, c := range d.DataCenters.List {
		if c.ID == dataCenter {
			return true
		}
	}
	return false
}

// DiskProfile is a profile of the disks of a storage domain.
type DiskProfile struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	StorageDomain link   `json:"storage_domain"`
}

type link struct {
	ID string `json:"id"`
}

// Disk reads a disk with the VMs it is attached to.
func (c *Client) Disk(ctx context.Context, id string) (Disk, error) {
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/api/disks/"+url.PathEscape(id), nil)
	if err != nil {
		return Disk{}, err
	}
	r.Header.Set("Accept", "application/json")
	// without it the engine leaves the VMs out
	r.Header.Set("All-Content", "true")
	response, err := c.api.Do(r)
	if err != nil {
		return Disk{}, err
	}
	defer func() { _ = response.Body.Close() }()
	var answer struct {
		ID     string `json:"id"`
		Status string `json:"status"`
		Size   int64  `json:"provisioned_size,string"`
		VMs    struct {
			List []link `json:"vm"`
		} `json:"vms"`
	}
	if err := c.api.Decode(response, &answer); err != nil {
		return Disk{}, err
	}
	disk := Disk{ID: answer.ID, Status: answer.Status, Size: answer.Size}
	for _, vm := range answer.VMs.List {
		disk.VMs = append(disk.VMs, vm.ID)
	}
	return disk, nil
}

// AddDisk starts to make a disk; it is locked until it is there.
func (c *Client) AddDisk(ctx context.Context, disk NewDisk) error {
	body := object{
		"id": disk.ID, "name": disk.Name, "description": disk.Description, "provisioned_size": disk.Size,
		"format": disk.Format, "sparse": disk.Sparse,
		"storage_domains": object{"storage_domain": []object{{"id": disk.StorageDomain}}},
	}
	if disk.DiskProfile != "" {
		body["disk_profile"] = object{"id": disk.DiskProfile}
	}
	return c.api.JSON(ctx, http.MethodPost, c.base+"/api/disks", body, nil)
}

// ExpandDisk starts to make a disk larger; it is locked until it is.
func (c *Client) ExpandDisk(ctx context.Context, id string, size int64) error {
	return c.api.JSON(ctx, http.MethodPut, c.base+"/api/disks/"+url.PathEscape(id), object{"provisioned_size": size}, nil)
}

// DeleteDisk starts to delete a disk. The engine does it to one of a VM that is down too: look
// before.
func (c *Client) DeleteDisk(ctx context.Context, id string) error {
	return c.api.JSON(ctx, http.MethodDelete, c.base+"/api/disks/"+url.PathEscape(id), nil, nil)
}

func (c *Client) attachments(vm string) string {
	return "/vms/" + url.PathEscape(vm) + "/diskattachments"
}

// Attachment reads how a disk is attached to a VM. "Not found": it is not, or there is no such VM.
func (c *Client) Attachment(ctx context.Context, vm, disk string) (Attachment, error) {
	var a Attachment
	err := c.get(ctx, c.attachments(vm)+"/"+url.PathEscape(disk), &a)
	return a, err
}

// DisksOf returns the ids of the disks of a VM, none when there is no such VM.
func (c *Client) DisksOf(ctx context.Context, vm string) ([]string, error) {
	var answer struct {
		List []link `json:"disk_attachment"`
	}
	if err := c.get(ctx, c.attachments(vm), &answer); err != nil {
		return nil, err
	}
	var ids []string
	for _, a := range answer.List {
		ids = append(ids, a.ID)
	}
	return ids, nil
}

// AttachDisk gives a disk to a VM, also to one that runs.
func (c *Client) AttachDisk(ctx context.Context, vm, disk string) (Attachment, error) {
	var a Attachment
	err := c.api.JSON(ctx, http.MethodPost, c.base+"/api"+c.attachments(vm), object{
		"active": true, "bootable": false, "interface": diskInterface, "disk": object{"id": disk},
	}, &a)
	return a, err
}

// DetachDisk takes a disk away from a VM and keeps it.
func (c *Client) DetachDisk(ctx context.Context, vm, disk string) error {
	// without the parameter the engine deletes the disk
	return c.api.JSON(ctx, http.MethodDelete, c.base+"/api"+c.attachments(vm)+"/"+url.PathEscape(disk)+"?detach_only=true", nil, nil)
}

// StorageDomains returns the storage domains with disks.
func (c *Client) StorageDomains(ctx context.Context) ([]StorageDomain, error) {
	var answer struct {
		List []StorageDomain `json:"storage_domain"`
	}
	if err := c.get(ctx, "/storagedomains", &answer); err != nil {
		return nil, err
	}
	var data []StorageDomain
	for _, d := range answer.List {
		if d.Type == "data" {
			data = append(data, d)
		}
	}
	return data, nil
}

// TemplateDisks is what a template has of disks.
type TemplateDisks struct {
	// Largest is the size of the largest one in bytes
	Largest int64
	// Domains are the ids of the storage domains with them
	Domains []string
}

// TemplateDisks reads the disks of a template: nothing for a template that is not there.
func (c *Client) TemplateDisks(ctx context.Context, template string) (TemplateDisks, error) {
	var answer struct {
		List []struct {
			Disk struct {
				Size    int64 `json:"provisioned_size,string"`
				Domains struct {
					List []link `json:"storage_domain"`
				} `json:"storage_domains"`
			} `json:"disk"`
		} `json:"disk_attachment"`
	}
	if err := c.get(ctx, "/templates/"+url.PathEscape(template)+"/diskattachments?follow=disk", &answer); err != nil {
		return TemplateDisks{}, err
	}
	var disks TemplateDisks
	for _, a := range answer.List {
		disks.Largest = max(disks.Largest, a.Disk.Size)
		for _, d := range a.Disk.Domains.List {
			disks.Domains = append(disks.Domains, d.ID)
		}
	}
	return disks, nil
}

// DiskProfiles returns the disk profiles of all storage domains.
func (c *Client) DiskProfiles(ctx context.Context) ([]DiskProfile, error) {
	var answer struct {
		List []DiskProfile `json:"disk_profile"`
	}
	err := c.get(ctx, "/diskprofiles", &answer)
	return answer.List, err
}

// IsNoSpace tells whether the storage domain has not enough space for a disk.
func IsNoSpace(err error) bool { return refusedWith(err, "Low disk space") }

// IsBusy tells whether the engine is still at work with the object.
func IsBusy(err error) bool { return refusedWith(err, "Related operation is currently in progress") }

// refusedWith looks into the text: the engine has the same status for most refusals.
func refusedWith(err error, text string) bool {
	var refusal *clients.Error
	return clients.IsRefused(err) && errors.As(err, &refusal) && strings.Contains(refusal.Message, text)
}
