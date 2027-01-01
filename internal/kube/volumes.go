package kube

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	csiDriver    = "csi.ovirt.org"
	storageClass = "ovirt"
	defaultClass = "storageclass.kubernetes.io/is-default-class"
)

// InstallVolumes creates or changes the driver of the persistent volumes. With the first one comes a
// StorageClass, the default one unless there is one already. After that it belongs to the users: it is
// neither changed nor made again.
func (c *Cluster) InstallVolumes(ctx context.Context, manifest []byte) error {
	_, err := c.api.StorageV1().CSIDrivers().Get(ctx, csiDriver, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		// before the driver: it tells that this is done
		err = c.addStorageClass(ctx)
	}
	if err != nil {
		return fmt.Errorf("the storage of the cluster: %w", err)
	}
	return c.Apply(ctx, manifest)
}

func (c *Cluster) addStorageClass(ctx context.Context) error {
	classes, err := c.api.StorageV1().StorageClasses().List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	isDefault := "true"
	for _, class := range classes.Items {
		if class.Annotations[defaultClass] == "true" {
			isDefault = "false"
		}
	}
	_, err = c.api.StorageV1().StorageClasses().Create(ctx, &storagev1.StorageClass{
		ObjectMeta:  metav1.ObjectMeta{Name: storageClass, Annotations: map[string]string{defaultClass: isDefault}},
		Provisioner: csiDriver, Parameters: map[string]string{"csi.storage.k8s.io/fstype": "ext4"},
		ReclaimPolicy: new(corev1.PersistentVolumeReclaimDelete), AllowVolumeExpansion: new(true),
		// no disk for a claim nobody uses
		VolumeBindingMode: new(storagev1.VolumeBindingWaitForFirstConsumer),
	}, metav1.CreateOptions{FieldManager: "ovirt-k8s-service"})
	if apierrors.IsAlreadyExists(err) {
		return nil
	}
	return err
}
