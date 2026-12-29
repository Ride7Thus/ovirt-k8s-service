package store

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
)

func TestOlder(t *testing.T) {
	t.Parallel()
	for _, pair := range [][2]string{{"1.37.4", "1.37.5"}, {"1.37.9", "1.37.10"}, {"1.9.9", "1.10.0"}, {"1.37", "1.37.0"}} {
		if !older(pair[0], pair[1]) || older(pair[1], pair[0]) || older(pair[0], pair[0]) {
			t.Error(pair)
		}
	}
}

func TestUpgradeCluster(t *testing.T) {
	t.Parallel()
	s := migrated(t)
	ctx, id := t.Context(), s.addCluster(t, "prod")
	upgrade := func(version string) (*Cluster, error) { return s.UpgradeCluster(ctx, id, version, "admin@internal") }
	put := func(version, patch string, status openapi.KubernetesVersionStatus) uuid.UUID {
		t.Helper()
		image := KubernetesVersionImage{Version: version, OS: "rocky-9", Patch: patch, TemplateID: uuid.New()}
		err := s.PutVersionImage(ctx, &image, "x")
		if errors.Is(err, ErrNotFound) {
			err = s.AddVersion(ctx, &KubernetesVersion{Version: version, Status: status, DefaultOS: "rocky-9", Images: []KubernetesVersionImage{image}}, "x")
		}
		if err != nil {
			t.Fatal(err)
		}
		return image.TemplateID
	}
	refuses := func(version, reason string) {
		t.Helper()
		var unfit *VersionError
		if _, err := upgrade(version); !errors.As(err, &unfit) || !strings.Contains(unfit.Reason, reason) {
			t.Errorf("%s: %v", version, err)
		}
	}

	if _, err := s.UpgradeCluster(ctx, uuid.New(), "", "x"); !errors.Is(err, ErrNotFound) {
		t.Error(err)
	}
	for status, want := range map[openapi.ClusterStatus]error{
		openapi.ClusterStatusCREATING: ErrNotActive, openapi.ClusterStatusFAILED: ErrNotActive,
		openapi.ClusterStatusDELETING: ErrClusterClosed, openapi.ClusterStatusUPDATING: ErrNoDataDisk, openapi.ClusterStatusACTIVE: ErrNoDataDisk,
	} {
		s.set(t, &Cluster{ID: id}, "status", status)
		if _, err := upgrade(""); !errors.Is(err, want) {
			t.Errorf("%s: %v", status, err)
		}
	}
	s.set(t, &Cluster{ID: id}, "status", openapi.ClusterStatusACTIVE)
	s.insert(t, &Resource{ClusterID: id, Kind: ResourceDataDisk, Name: "data", ExternalID: new("x"), Step: "x"})
	if _, err := upgrade(""); !errors.Is(err, ErrNoDataDisk) {
		t.Errorf("the image is not known: %v", err)
	}
	s.set(t, &Cluster{ID: id}, "template_id", id)
	s.set(t, &Cluster{ID: id}, "platform_version", "1.37.5")
	if row, err := upgrade(""); err != nil || row.Status != openapi.ClusterStatusACTIVE || slices.Contains(s.reasons(t), "ClusterUpgrade") {
		t.Errorf("there is nothing newer: %v %+v", err, row)
	}

	refuses("1.36", "is older than the one the cluster has, 1.37")
	refuses("1.39", "one at a time")
	refuses("1.38", "is not in the catalog")
	put("1.37", "1.37.4", "")
	refuses("", "has an older image in the catalog, 1.37.4, than the control plane, 1.37.5")
	put("1.38", "1.38.0", openapi.KubernetesVersionStatusDeprecated)
	refuses("1.38", "is deprecated")

	template := put("1.37", "1.37.6", "")
	group := &NodeGroup{ClusterID: id, Name: "old", MaxSize: 1}
	if err := s.AddNodeGroup(ctx, group, "x"); err != nil {
		t.Fatal(err)
	}
	s.touched(t, id)
	row, err := upgrade("")
	if err != nil || row.Status != openapi.ClusterStatusUPDATING || *row.PlatformVersion != "1.37.6" || *row.TemplateID != template {
		t.Fatalf("%v %+v", err, row)
	}
	stored, err := s.Cluster(ctx, id)
	if err != nil || stored.Status != openapi.ClusterStatusUPDATING || *stored.TemplateID != template || stored.UpdatingSince == nil ||
		!s.touched(t, id) || !slices.Contains(s.reasons(t), "ClusterUpgrade") {
		t.Errorf("%v %+v", err, stored)
	}
	if _, err := s.UpgradeNodeGroup(ctx, group.ID, "x"); !errors.Is(err, ErrUpdating) {
		t.Errorf("a node group meanwhile: %v", err)
	}

	// the image is broken: only another one of the same version helps
	for _, version := range []string{"", "1.37", "1.38"} {
		if _, err := upgrade(version); !errors.Is(err, ErrUpdating) {
			t.Errorf("%q, in an upgrade: %v", version, err)
		}
	}
	good := put("1.37", "1.37.5", "")
	if row, err := upgrade(""); err != nil || row.Status != openapi.ClusterStatusUPDATING || *row.PlatformVersion != "1.37.5" || *row.TemplateID != good {
		t.Errorf("no way out of a broken image: %v %+v", err, row)
	}

	s.set(t, &Cluster{ID: id}, "status", openapi.ClusterStatusACTIVE)
	s.set(t, &KubernetesVersion{Version: "1.38"}, "status", openapi.KubernetesVersionStatusAvailable)
	put("1.34", "1.34.9", openapi.KubernetesVersionStatusDeprecated)
	put("1.35", "1.35.9", openapi.KubernetesVersionStatusDeprecated)
	s.set(t, &NodeGroup{ID: group.ID}, "kubernetes_version", "1.34")
	var skew *SkewError
	if _, err := upgrade("1.38"); !errors.As(err, &skew) || !slices.Equal(skew.Groups, []string{"old"}) {
		t.Errorf("a kubelet four versions behind: %v", err)
	}
	s.set(t, &NodeGroup{ID: group.ID}, "kubernetes_version", "1.35")
	if row, err := upgrade("1.38"); err != nil || row.KubernetesVersion != "1.38" || *row.PlatformVersion != "1.38.0" {
		t.Errorf("%v %+v", err, row)
	}
}
