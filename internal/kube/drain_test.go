package kube

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// A kubelet that does not answer will not confirm the end of a pod.
func TestDrainLostNode(t *testing.T) {
	t.Parallel()
	for ago, want := range map[time.Duration]int{0: 1, 2 * time.Minute: 0} {
		c := &Cluster{api: fake.NewClientset(&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: "web", Namespace: "default", Finalizers: []string{"x/y"},
				DeletionTimestamp: &metav1.Time{Time: time.Now().Add(-ago)},
			},
			Spec: corev1.PodSpec{NodeName: "worker"},
		})}
		for _, ready := range []bool{true, false} {
			left, err := c.Drain(t.Context(), Node{Name: "worker", Ready: ready, cordoned: true})
			if ready {
				want := 1
				if err != nil || len(left) != want {
					t.Errorf("%s ago, the node is ready: %v %v", ago, err, left)
				}
			} else if err != nil || len(left) != want {
				t.Errorf("%s ago: %v %v", ago, err, left)
			}
		}
	}
}
