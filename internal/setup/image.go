package setup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/bootstrap"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/engine"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/config"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/controller"
)

var patchVersion = regexp.MustCompile(`^1\.\d+\.\d+$`)

// nodeImage is what `make node-image` writes next to the image.
type nodeImage struct {
	SHA256     string `json:"sha256"`
	Built      string `json:"built"`
	OS         string `json:"os"`
	Kubernetes string `json:"kubernetes"`
}

// minor is the version of the catalog, 1.37 for 1.37.4.
func (n *nodeImage) minor() string { return n.Kubernetes[:strings.LastIndex(n.Kubernetes, ".")] }

func (s *Setup) nodeImage(flags *flag.FlagSet) func(context.Context) error {
	file := flags.String("file", "", "the image, ovks-node-<version>-<os>.x86_64.qcow2, with its .json next to it")
	cluster := flags.String("cluster", "Default", "the oVirt cluster of the template")
	domain := flags.String("storage-domain", "", "the storage domain of the template")
	return func(ctx context.Context) error {
		if *file == "" || *domain == "" {
			return errors.New("give --file and --storage-domain")
		}
		// a container has another working directory
		if s.root != "" && !filepath.IsAbs(*file) {
			return errors.New("--file must be a whole path, from / on")
		}
		cfg, _, err := config.Load(s.Dir, s.RunDir, s.Environ)
		if err != nil {
			return err
		}
		if cfg.Engine.URL == "" || cfg.Engine.Username == "" {
			return errors.New("the service has no account of the engine: run engine-user before")
		}
		web, err := clients.NewHTTP(cfg.Engine.CAFile, clients.Timeout)
		if err != nil {
			return fmt.Errorf("[ENGINE] ca-file: %w", err)
		}
		content, err := clients.NewHTTP(cfg.Engine.CAFile, 0)
		if err != nil {
			return err
		}
		client := engine.New(cfg.Engine.URL, cfg.Engine.Username, cfg.Engine.Password, web)
		importer := &engine.Importer{Client: client, Web: content, Say: s.say, Pause: s.pause}
		about, template, err := s.template(ctx, importer, s.root+*file, *cluster, *domain)
		if err != nil {
			return err
		}
		s.say("The template %s has Kubernetes %s and %s", template, about.Kubernetes, about.OS)
		if err := s.catalog(ctx, cfg.API.LocalURL(), client.Token(), about, template); err != nil {
			return fmt.Errorf("the template is there, but not in the catalog of the service (run this again): %w", err)
		}
		return nil
	}
}

// template finds or makes the template of an image.
func (s *Setup) template(ctx context.Context, importer *engine.Importer, path, cluster, domain string) (*nodeImage, uuid.UUID, error) {
	data, err := os.ReadFile(strings.TrimSuffix(path, ".qcow2") + ".json") // #nosec G304 G703 -- given by the administrator
	if err != nil {
		return nil, uuid.Nil, err
	}
	about := &nodeImage{}
	if err := json.Unmarshal(data, about); err != nil || !patchVersion.MatchString(about.Kubernetes) || about.OS == "" || len(about.SHA256) != 2*sha256.Size {
		return nil, uuid.Nil, fmt.Errorf("the .json of %s does not tell what is in it", path)
	}
	// before gigabytes are sent
	if err := bootstrap.CheckVersion(about.minor()); err != nil {
		return nil, uuid.Nil, err
	}
	// another build of the same version is another template
	name := "ovks-node-" + about.Kubernetes + "-" + about.OS + "-" + about.SHA256[:8]
	id, err := importer.FindTemplate(ctx, name)
	if err != nil {
		return nil, uuid.Nil, err
	}
	if id == "" {
		f, err := os.Open(path) // #nosec G304 G703 -- given by the administrator
		if err != nil {
			return nil, uuid.Nil, err
		}
		defer func() { _ = f.Close() }()
		size, virtual, err := checkImage(f, about.SHA256)
		if err != nil {
			return nil, uuid.Nil, fmt.Errorf("%s: %w", path, err)
		}
		if id, err = importer.Import(ctx, engine.Image{
			Name: name, Description: "Kubernetes " + about.Kubernetes + " and " + about.OS + " for ovirt-k8s-service, built " + about.Built,
			Cluster: cluster, StorageDomain: domain, Nic: controller.ImageNic, VirtualSize: virtual, Size: size, Content: f,
		}); err != nil {
			return nil, uuid.Nil, err
		}
	}
	template, err := uuid.Parse(id)
	return about, template, err
}

// checkImage compares a qcow2 file with its checksum, and leaves it at its start.
func checkImage(f *os.File, sum string) (size, virtual int64, err error) {
	hash := sha256.New()
	header := &bytes.Buffer{}
	if _, err := io.CopyN(io.MultiWriter(hash, header), f, 32); err != nil {
		return 0, 0, errors.New("it is not a qcow2 image")
	}
	if !bytes.HasPrefix(header.Bytes(), []byte("QFI\xfb")) {
		return 0, 0, errors.New("it is not a qcow2 image")
	}
	rest, err := io.Copy(hash, f)
	if err != nil {
		return 0, 0, err
	}
	if hex.EncodeToString(hash.Sum(nil)) != sum {
		return 0, 0, errors.New("its SHA-256 is not the one in its .json")
	}
	_, err = f.Seek(0, io.SeekStart)
	return rest + 32, int64(binary.BigEndian.Uint64(header.Bytes()[24:])), err // #nosec G115 -- an image of ours
}

// catalog tells the service which template a version of Kubernetes has with an operating system.
func (s *Setup) catalog(ctx context.Context, address string, token *clients.Token, about *nodeImage, template uuid.UUID) error {
	service := clients.Transport{
		Service: "ovirt-k8s-service", HTTP: &http.Client{Timeout: clients.Timeout},
		Token: token, Authorize: engine.Authorize, Refused: []int{http.StatusUnauthorized},
		Message: func(body []byte) string {
			var answer openapi.Error
			_ = json.Unmarshal(body, &answer)
			return answer.Detail
		},
	}
	version := about.minor()
	err := service.JSON(ctx, http.MethodPost, address+"/v1/kubernetes-versions", openapi.KubernetesVersionCreate{
		Version: version, Os: about.OS, Patch: about.Kubernetes, TemplateID: template, Status: openapi.KubernetesVersionStatusAvailable,
	}, nil)
	if err == nil {
		s.say("New clusters can have Kubernetes %s, with %s", version, about.OS)
		return nil
	}
	if !clients.IsConflict(err) {
		return err
	}
	if err := service.JSON(ctx, http.MethodPut, address+"/v1/kubernetes-versions/"+version+"/images/"+url.PathEscape(about.OS),
		openapi.NodeImageUpdate{Patch: about.Kubernetes, TemplateID: template}, nil); err != nil {
		return err
	}
	s.say("New clusters with Kubernetes %s and %s get this template; the VMs that exist stay as they are", version, about.OS)
	return nil
}
