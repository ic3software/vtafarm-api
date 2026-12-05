package k8s

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestRestartDeploymentWaitsForItsReplacement(t *testing.T) {
	for _, tc := range []struct {
		name, wantError    string
		replacement, ready bool
	}{
		{name: "old ready pod", wantError: "timed out"},
		{name: "replacement crashing", replacement: true, wantError: "CrashLoopBackOff"},
		{name: "replacement ready", replacement: true, ready: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deploy := tuningTestDeployment("fs-7-mediator", "fs-mediator")
			deploy.Spec.Template.Annotations = map[string]string{"existing": "keep"}
			clientset := fake.NewSimpleClientset(deploy)
			clientset.PrependReactor("list", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
				obj, err := clientset.Tracker().Get(appsv1.SchemeGroupVersion.WithResource("deployments"), "test", deploy.Name)
				if err != nil {
					return true, nil, err
				}
				current := obj.(*appsv1.Deployment)
				id := current.Spec.Template.Annotations[serviceRestartAnnotation]
				if id == "" || current.Spec.Strategy.Type != appsv1.RecreateDeploymentStrategyType ||
					current.Spec.Template.Annotations["existing"] != "keep" || !reflect.DeepEqual(current.Spec.Template.Spec, deploy.Spec.Template.Spec) {
					t.Fatal("restart must replace the pod and preserve its specification")
				}
				pod := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "mediator", Labels: deploy.Labels}}
				pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
				if tc.replacement {
					pod.Annotations = map[string]string{serviceRestartAnnotation: id}
					if !tc.ready {
						pod.Status.Conditions[0].Status = corev1.ConditionFalse
						pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "mediator", RestartCount: 3,
							State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}}}
					}
				}
				return true, &corev1.PodList{Items: []corev1.Pod{pod}}, nil
			})
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			err := (&Client{kube: clientset}).RestartDeployment(ctx, "test", deploy.Name, "app=fs-mediator")
			if tc.wantError == "" && err != nil || tc.wantError != "" && (err == nil || !strings.Contains(err.Error(), tc.wantError)) {
				t.Fatalf("restart error = %v, want %q", err, tc.wantError)
			}
			var mutations int
			for _, action := range clientset.Actions() {
				if action.GetVerb() == "get" || action.GetVerb() == "list" {
					continue
				}
				update, ok := action.(k8stesting.UpdateAction)
				if !ok || action.GetResource().Resource != "deployments" || update.GetObject().(*appsv1.Deployment).Name != deploy.Name {
					t.Fatalf("unexpected mutation: %v", action)
				}
				mutations++
			}
			if mutations != 1 {
				t.Fatalf("got %d mutations, want one", mutations)
			}
		})
	}
}
