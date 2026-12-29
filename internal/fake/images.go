package fake

import (
	"net/http"
	"strings"

	"github.com/google/uuid"
)

// The import of an image: disks, transfers, VMs that are not run, and templates.

func (e *Engine) imageHandlers(handlers map[string]handler) {
	for operation, h := range map[string]handler{
		"listTemplates": func(r *request) (int, any) {
			name, _ := strings.CutPrefix(r.URL.Query().Get("search"), "name=")
			list := []object{}
			for _, t := range e.templates {
				if t["name"] == name {
					list = append(list, t)
				}
			}
			return http.StatusOK, listOf("template", list)
		},
		"addDisk": func(r *request) (int, any) {
			disk := decode[object](r)
			disk["id"], disk["status"], disk["polls"] = uuid.NewString(), "locked", 1
			e.disks[disk["id"].(string)] = disk
			return http.StatusCreated, disk
		},
		"getDisk":    func(r *request) (int, any) { return e.settling(e.disks, r, "ok") },
		"deleteDisk": func(r *request) (int, any) { return remove(e.disks, r) },
		"addImageTransfer": func(r *request) (int, any) {
			disk := decode[struct{ Disk struct{ ID string } }](r).Disk.ID
			if e.disks[disk] == nil {
				return fail(http.StatusNotFound, "Entity not found")
			}
			id := uuid.NewString()
			e.transfers[id] = object{
				"id": id, "phase": "initializing", "disk": disk,
				"transfer_url": e.URL + "/images/" + id, "proxy_url": e.URL + "/images/" + id,
			}
			return http.StatusCreated, e.transfers[id]
		},
		"getImageTransfer": func(r *request) (int, any) {
			t := e.transfers[r.PathValue("id")]
			if t == nil {
				return fail(http.StatusNotFound, "Entity not found")
			}
			switch t["phase"] {
			case "initializing":
				t["phase"] = "transferring"
			case "finalizing_success":
				t["phase"] = "finished_success"
			}
			return http.StatusOK, t
		},
		"finalizeImageTransfer": func(r *request) (int, any) {
			t := e.transfers[r.PathValue("id")]
			t["phase"] = "finalizing_success"
			return http.StatusOK, nil
		},
		"cancelImageTransfer": func(r *request) (int, any) {
			// the engine deletes the disk of an upload that is cancelled
			t := e.transfers[r.PathValue("id")]
			delete(e.disks, t["disk"].(string))
			t["phase"] = "cancelled_user"
			return http.StatusOK, nil
		},
		"imageOptions": func(*request) (int, any) { return http.StatusOK, nil },
		"putImage": func(r *request) (int, any) {
			t := e.transfers[r.PathValue("id")]
			if t == nil || t["phase"] != "transferring" {
				return fail(http.StatusForbidden, "no ticket")
			}
			e.disks[t["disk"].(string)]["content"] = string(r.body)
			return http.StatusOK, nil
		},
		"addVm": func(r *request) (int, any) {
			vm := decode[object](r)
			vm["id"], vm["status"], vm["polls"] = uuid.NewString(), "image_locked", 1
			e.vms[vm["id"].(string)] = vm
			return http.StatusCreated, vm
		},
		"getVm": func(r *request) (int, any) { return e.settling(e.vms, r, "down") },
		"deleteVm": func(r *request) (int, any) {
			if vm := e.vms[r.PathValue("id")]; vm != nil && vm["disk"] != nil {
				delete(e.disks, vm["disk"].(string))
			}
			return remove(e.vms, r)
		},
		"addNic": func(r *request) (int, any) {
			e.vms[r.PathValue("id")]["nic"] = decode[object](r)["name"]
			return http.StatusCreated, object{"id": uuid.NewString()}
		},
		"addDiskAttachment": func(r *request) (int, any) {
			disk := decode[struct{ Disk struct{ ID string } }](r).Disk.ID
			e.vms[r.PathValue("id")]["disk"] = disk
			return http.StatusCreated, object{"id": disk}
		},
		"addTemplate": func(r *request) (int, any) {
			body := decode[struct {
				Name string
				VM   struct{ ID string }
			}](r)
			vm := e.vms[body.VM.ID]
			id := uuid.NewString()
			e.templates[id] = object{
				"id": id, "name": body.Name, "status": "locked", "polls": 1,
				"nic": vm["nic"], "content": e.disks[vm["disk"].(string)]["content"],
			}
			return http.StatusCreated, e.templates[id]
		},
		"getTemplate": func(r *request) (int, any) { return e.settling(e.templates, r, "ok") },
	} {
		handlers[operation] = h
	}
}

// settling answers with an object the engine is at work with for one more request.
func (e *Engine) settling(objects map[string]object, r *request, status string) (int, any) {
	o := objects[r.PathValue("id")]
	if o == nil {
		return fail(http.StatusNotFound, "Entity not found")
	}
	switch o["polls"] {
	case 1:
		o["polls"] = 0
	case 0:
		o["status"] = status
		delete(o, "polls")
	}
	return http.StatusOK, o
}

func remove(objects map[string]object, r *request) (int, any) {
	if objects[r.PathValue("id")] == nil {
		return fail(http.StatusNotFound, "Entity not found")
	}
	delete(objects, r.PathValue("id"))
	return http.StatusOK, nil
}

// Left returns how many disks and VMs there are, and the templates by their name: the NIC and the
// content.
func (e *Engine) Left() (disks, vms int, templates map[string][2]any) {
	e.mu.Lock()
	defer e.mu.Unlock()
	templates = map[string][2]any{}
	for _, t := range e.templates {
		templates[t["name"].(string)] = [2]any{t["nic"], t["content"]}
	}
	return len(e.disks), len(e.vms), templates
}
