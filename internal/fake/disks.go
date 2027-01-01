package fake

import (
	"net/http"
	"slices"
	"strconv"

	"github.com/google/uuid"
)

const (
	// DataCenter is the id of the one with all networks.
	DataCenter = "00000000-0000-0000-0000-00000000dc01"
	// TemplateDomain is the id of the storage domain with the disks of the templates.
	TemplateDomain = "00000000-0000-0000-0000-00000000d0c1"
	// TemplateDisk is the size of the disk of every template in bytes.
	TemplateDisk = 10 << 30
)

// attachment is a disk of a VM.
type attachment struct {
	vm, kind string
	active   bool
}

func (a attachment) object(disk string) object {
	return object{"id": disk, "active": strconv.FormatBool(a.active), "interface": a.kind}
}

// Disk is what a test sees of a disk.
type Disk struct {
	Name, Description, Format, Profile, Domain, Status string
	Sparse                                             bool
	Size                                               int64
	// VM is "" for a disk that is not attached
	VM string
}

// AddStorageDomain adds a storage domain with disks, of the data center with the networks when
// dataCenter is "", and returns its id.
func (e *Engine) AddStorageDomain(name, kind string, available int64, dataCenter string) string {
	if dataCenter == "" {
		dataCenter = DataCenter
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	id := uuid.NewString()
	e.domains = append(e.domains, object{
		"id": id, "name": name, "type": "data", "available": strconv.FormatInt(available, 10), "storage": object{"type": kind},
		"data_centers": object{"data_center": []object{{"id": dataCenter}}},
	})
	return id
}

// AddDiskProfile adds a disk profile to a storage domain and returns its id.
func (e *Engine) AddDiskProfile(name, domain string) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	id := uuid.NewString()
	e.diskProfiles = append(e.diskProfiles, object{"id": id, "name": name, "storage_domain": object{"id": domain}})
	return id
}

// Disks returns the disks by their ids.
func (e *Engine) Disks() map[string]Disk {
	e.mu.Lock()
	defer e.mu.Unlock()
	disks := map[string]Disk{}
	for id, d := range e.disks {
		seen := Disk{Status: d["status"].(string), Size: d["size"].(int64), VM: e.attachments[id].vm}
		seen.Name, _ = d["name"].(string)
		seen.Description, _ = d["description"].(string)
		seen.Format, _ = d["format"].(string)
		seen.Sparse, _ = d["sparse"].(bool)
		seen.Domain, _ = d["domain"].(string)
		seen.Profile, _ = d["profile"].(string)
		disks[id] = seen
	}
	return disks
}

// SetTemplateDomain changes the kind of the storage with the disks of the templates.
func (e *Engine) SetTemplateDomain(kind string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.domains[0]["storage"] = object{"type": kind}
}

// LoseStorage forgets all disks and templates, as after the storage domain with them was destroyed.
func (e *Engine) LoseStorage() {
	e.mu.Lock()
	defer e.mu.Unlock()
	clear(e.disks)
	clear(e.attachments)
	clear(e.templates)
}

// Attach gives a disk to a virtual machine as a request would, and tells whether it has it.
func (e *Engine) Attach(vm, disk string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, ok := e.attachments[disk]; !ok && e.disks[disk] != nil && e.vms[vm] != nil {
		e.attachments[disk] = attachment{vm: vm, kind: "virtio_scsi", active: true}
	}
	return e.attachments[disk].vm == vm
}

// SetDisk changes the status of a disk; the engine is done with it.
func (e *Engine) SetDisk(id, status string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.disks[id], "polls")
	e.disks[id]["status"] = status
}

// LoseDisk deletes a disk behind the back of everybody.
func (e *Engine) LoseDisk(id string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.disks, id)
}

// Deactivate unplugs an attached disk.
func (e *Engine) Deactivate(disk string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	a := e.attachments[disk]
	a.active = false
	e.attachments[disk] = a
}

// Snapshot makes a snapshot with a disk, or deletes it.
func (e *Engine) Snapshot(disk string, there bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.snapshots[disk] = there
}

func (e *Engine) diskHandlers(handlers map[string]handler) {
	handlers["listStorageDomains"] = func(*request) (int, any) {
		return http.StatusOK, listOf("storage_domain", append(e.domains, object{
			"id": uuid.NewString(), "name": "ovirt-image-repository", "type": "image", "storage": object{"type": "glance"},
		}))
	}
	handlers["listDiskProfiles"] = func(*request) (int, any) { return http.StatusOK, listOf("disk_profile", e.diskProfiles) }
	handlers["listTemplateDisks"] = func(r *request) (int, any) {
		if e.templates[r.PathValue("id")] == nil {
			// not 404, as the engine does
			return http.StatusOK, object{}
		}
		return http.StatusOK, listOf("disk_attachment", []object{{
			"disk": object{"provisioned_size": strconv.Itoa(TemplateDisk), "storage_domains": object{"storage_domain": []object{{"id": TemplateDomain}}}},
		}})
	}
	handlers["addDisk"] = e.addDisk
	handlers["getDisk"] = e.getDisk
	handlers["updateDisk"] = e.updateDisk
	handlers["deleteDisk"] = e.deleteDisk
	handlers["addDiskAttachment"] = e.addDiskAttachment
	handlers["listDiskAttachments"] = func(r *request) (int, any) {
		var list []object
		for disk, a := range e.attachments {
			if a.vm == r.PathValue("id") {
				list = append(list, a.object(disk))
			}
		}
		return http.StatusOK, listOf("disk_attachment", list)
	}
	handlers["listSnapshots"] = func(r *request) (int, any) {
		list := []object{{"id": uuid.NewString(), "snapshot_type": "active", "description": "Active VM"}}
		if e.held(r.PathValue("id")) {
			list = append(list, object{"id": uuid.NewString(), "snapshot_type": "regular", "description": "by hand"})
		}
		return http.StatusOK, listOf("snapshot", list)
	}
	handlers["getDiskAttachment"] = func(r *request) (int, any) {
		disk := r.PathValue("disk")
		if a, ok := e.attachments[disk]; ok && a.vm == r.PathValue("id") && e.vms[a.vm] != nil {
			return http.StatusOK, a.object(disk)
		}
		return fail(http.StatusNotFound, "Entity not found")
	}
	handlers["deleteDiskAttachment"] = e.deleteDiskAttachment
}

// held tells whether a disk of a VM is in a snapshot.
func (e *Engine) held(vm string) bool {
	for disk, a := range e.attachments {
		if a.vm == vm && e.snapshots[disk] {
			return true
		}
	}
	return false
}

// full tells whether a storage domain has no space for a disk. The engine lets the sparse ones promise
// more than there is, until little is left.
func full(domain object, size int64, sparse bool) bool {
	const little = 5 << 30
	available, _ := strconv.ParseInt(domain["available"].(string), 10, 64)
	return available < little || !sparse && available < size
}

func (e *Engine) addDisk(r *request) (int, any) {
	body := decode[struct {
		ID, Name, Description, Format string
		Sparse                        bool
		Size                          int64               `json:"provisioned_size"`
		Profile                       struct{ ID string } `json:"disk_profile"`
		Domains                       struct {
			List []struct{ ID, Name string } `json:"storage_domain"`
		} `json:"storage_domains"`
	}](r)
	if e.disks[body.ID] != nil {
		return fail(http.StatusConflict, "[Cannot add Virtual Disk. The selected disk ID: %s is already used by the following existing disk: %s.]",
			body.ID, e.disks[body.ID]["name"])
	}
	domain := body.Domains.List[0]
	// the tests of the images name domains that nobody has added
	if i := slices.IndexFunc(e.domains, func(d object) bool { return d["id"] == domain.ID }); i >= 0 {
		if full(e.domains[i], body.Size, body.Sparse) {
			return fail(http.StatusConflict, "[Cannot add Virtual Disk. Low disk space on Storage Domain %s.]", e.domains[i]["name"])
		}
	} else if domain.ID != "" {
		return fail(http.StatusNotFound, "Entity not found: %s", domain.ID)
	}
	if body.ID == "" {
		body.ID = uuid.NewString()
	}
	disk := object{
		"id": body.ID, "name": body.Name, "description": body.Description, "format": body.Format, "sparse": body.Sparse,
		"provisioned_size": strconv.FormatInt(body.Size, 10), "size": body.Size, "domain": domain.ID, "profile": body.Profile.ID,
		"status": "locked", "polls": 1,
	}
	e.disks[body.ID] = disk
	return http.StatusCreated, disk
}

// getDisk is done with what the engine is at work with at the second request.
func (e *Engine) getDisk(r *request) (int, any) {
	id := r.PathValue("id")
	if d := e.disks[id]; d != nil && d["polls"] == 0 {
		if d["deleting"] != nil {
			delete(e.disks, id)
		}
		if size, ok := d["wanted"].(int64); ok {
			d["size"], d["provisioned_size"] = size, strconv.FormatInt(size, 10)
			delete(d, "wanted")
		}
	}
	status, answer := e.settling(e.disks, r, "ok")
	disk, ok := answer.(object)
	if a := e.attachments[id]; ok && a.vm != "" && r.Header.Get("All-Content") == "true" {
		disk["vms"] = object{"vm": []object{{"id": a.vm}}}
	} else {
		delete(disk, "vms")
	}
	return status, answer
}

func (e *Engine) updateDisk(r *request) (int, any) {
	disk := e.disks[r.PathValue("id")]
	size := decode[struct {
		Size int64 `json:"provisioned_size"`
	}](r).Size
	switch {
	case disk == nil:
		return fail(http.StatusNotFound, "Entity not found")
	case disk["status"] != "ok":
		return fail(http.StatusConflict, "[Cannot edit Virtual Disk. Disk is locked.]")
	case size <= disk["size"].(int64):
		return fail(http.StatusBadRequest, "[Cannot edit Virtual Disk. New disk size must be larger than the current disk size.]")
	}
	for _, d := range e.domains {
		if sparse, _ := disk["sparse"].(bool); d["id"] == disk["domain"] && full(d, size, sparse) {
			return fail(http.StatusConflict, "[Cannot edit Virtual Disk. Low disk space on Storage Domain %s.]", d["name"])
		}
	}
	disk["status"], disk["wanted"], disk["polls"] = "locked", size, 1
	return http.StatusOK, disk
}

func (e *Engine) deleteDisk(r *request) (int, any) {
	disk := e.disks[r.PathValue("id")]
	if disk == nil {
		return fail(http.StatusNotFound, "Entity not found")
	}
	if disk["deleting"] != nil {
		return fail(http.StatusConflict, "[Cannot remove Virtual Disk. Related operation is currently in progress. Please try again later.]")
	}
	// one that is attached too, when the VM is down
	if vm := e.vms[e.attachments[r.PathValue("id")].vm]; vm != nil && vm["status"] == "up" {
		return fail(http.StatusConflict, "[Cannot remove Virtual Disk. At least one of the VMs is not down.]")
	}
	disk["status"], disk["deleting"], disk["polls"] = "locked", true, 1
	return http.StatusOK, nil
}

func (e *Engine) addDiskAttachment(r *request) (int, any) {
	body := decode[struct {
		Active    bool
		Interface string
		Disk      struct{ ID string }
	}](r)
	id, vm := body.Disk.ID, e.vms[r.PathValue("id")]
	if vm == nil {
		return fail(http.StatusBadRequest, "[Cannot attach Virtual Disk to VM. VM is not found.]")
	}
	if e.disks[id] == nil {
		return fail(http.StatusNotFound, "Entity not found")
	}
	if a, ok := e.attachments[id]; ok {
		if a.vm == r.PathValue("id") {
			return fail(http.StatusConflict, "[Cannot attach Virtual Disk. The disk is already attached to VM.]")
		}
		return fail(http.StatusConflict, "[Cannot attach Virtual Disk. The disk is not shareable and is already attached to a VM.]")
	}
	e.attachments[id] = attachment{vm: r.PathValue("id"), kind: body.Interface, active: body.Active}
	vm["disk"] = id
	return http.StatusCreated, e.attachments[id].object(id)
}

func (e *Engine) deleteDiskAttachment(r *request) (int, any) {
	disk, vm := r.PathValue("disk"), r.PathValue("id")
	switch {
	case e.vms[vm] == nil:
		return fail(http.StatusBadRequest, "[Cannot detach Virtual Disk from VM. VM is not found.]")
	case e.attachments[disk].vm != vm:
		return fail(http.StatusBadRequest, "[Cannot detach Virtual Disk from VM. The disk is not attached to the VM.]")
	case e.snapshots[disk]:
		return fail(http.StatusConflict, "[Cannot detach Virtual Disk from VM. The disk has a snapshot.]")
	}
	delete(e.attachments, disk)
	delete(e.vms[vm], "disk")
	return http.StatusOK, nil
}
