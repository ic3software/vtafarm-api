package k8s

import (
	"context"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestFinishPendingVolumeExpansion(t *testing.T) {
	deploy := tuningTestDeployment("fs-7-mediator", "fs-mediator")
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: deploy.Name, Namespace: "test"}}
	pvc.Spec.Resources.Requests = corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("512Mi")}
	pvc.Status.Capacity = corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("200Mi")}
	pvc.Status.Conditions = []corev1.PersistentVolumeClaimCondition{{Type: corev1.PersistentVolumeClaimFileSystemResizePending, Status: corev1.ConditionTrue}}
	cs := fake.NewSimpleClientset(deploy, pvc)
	cs.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		obj, err := cs.Tracker().Get(appsv1.SchemeGroupVersion.WithResource("deployments"), "test", deploy.Name)
		if err != nil {
			return true, nil, err
		}
		id := obj.(*appsv1.Deployment).Spec.Template.Annotations[serviceRestartAnnotation]
		if id == "" {
			t.Fatal("expected replacement pod")
		}
		pod := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Labels: deploy.Labels, Annotations: map[string]string{serviceRestartAnnotation: id}}}
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		pvc.Status.Capacity = pvc.Spec.Resources.Requests.DeepCopy()
		pvc.Status.Conditions = nil
		err = cs.Tracker().Update(corev1.SchemeGroupVersion.WithResource("persistentvolumeclaims"), pvc, "test")
		return true, &corev1.PodList{Items: []corev1.Pod{pod}}, err
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	size := int64(512)
	if _, err := (&Client{kube: cs}).VTAVolume(ctx, "test", pvc.Name, &size); err != nil {
		t.Fatalf("resume legacy 512Mi request: %v", err)
	}
	for i := 0; i < 2; i++ {
		view, err := (&Client{kube: cs}).FinishVolumeExpansion(ctx, "test", pvc.Name, deploy.Name, "app=fs-mediator", 512)
		if err != nil || view.Capacity != "512Mi" {
			t.Fatalf("expansion: %+v, %v", view, err)
		}
	}
	restarts := 0
	for _, action := range cs.Actions() {
		if action.Matches("update", "deployments") {
			restarts++
		}
	}
	if restarts != 1 {
		t.Fatalf("expected one restart across both calls, got %d", restarts)
	}
}
