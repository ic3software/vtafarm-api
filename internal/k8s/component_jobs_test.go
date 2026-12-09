package k8s

import (
	"context"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestCreateComponentPVCUsesRequestedStorageSize(t *testing.T) {
	client := &Client{kube: fake.NewSimpleClientset()}

	tests := []struct {
		name string
		size string
	}{
		{name: "vta", size: "200Mi"},
		{name: "did-hosting", size: "500Mi"},
		{name: "mediator", size: "1Gi"},
		{name: "vtc", size: "2Gi"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := client.CreateComponentPVC(context.Background(), "test", tt.name, tt.size); err != nil {
				t.Fatalf("CreateComponentPVC() error = %v", err)
			}

			pvc, err := client.kube.CoreV1().PersistentVolumeClaims("test").Get(
				context.Background(), tt.name, metav1.GetOptions{},
			)
			if err != nil {
				t.Fatalf("get PVC: %v", err)
			}
			got := pvc.Spec.Resources.Requests[corev1.ResourceStorage]
			want := resource.MustParse(tt.size)
			if got.Cmp(want) != 0 {
				t.Fatalf("storage request = %s, want %s", got.String(), want.String())
			}
		})
	}
}

func TestCreateComponentPVCRejectsInvalidStorageSize(t *testing.T) {
	client := &Client{kube: fake.NewSimpleClientset()}

	if err := client.CreateComponentPVC(context.Background(), "test", "vta", "invalid"); err == nil {
		t.Fatal("CreateComponentPVC() error = nil, want invalid size error")
	}
}

func TestCreateComponentPVCKeepsExistingStorageSize(t *testing.T) {
	client := &Client{kube: fake.NewSimpleClientset()}
	ctx := context.Background()
	if err := client.CreateComponentPVC(ctx, "test", "vta", "200Mi"); err != nil {
		t.Fatal(err)
	}
	if err := client.CreateComponentPVC(ctx, "test", "vta", "2Gi"); err != nil {
		t.Fatal(err)
	}
	pvc, err := client.kube.CoreV1().PersistentVolumeClaims("test").Get(ctx, "vta", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	got := pvc.Spec.Resources.Requests[corev1.ResourceStorage]
	want := resource.MustParse("200Mi")
	if got.Cmp(want) != 0 {
		t.Fatalf("existing storage request = %s, want %s", got.String(), want.String())
	}
}

func TestCreateComponentJobMountsSecretConfig(t *testing.T) {
	client := &Client{kube: fake.NewSimpleClientset()}
	if err := client.CreateComponentJob(context.Background(), "test", ComponentJobSpec{
		Name:       "config-update",
		Image:      "example/vta:test",
		SecretData: map[string][]byte{"vta.toml": []byte("ok = true\n")},
	}); err != nil {
		t.Fatalf("CreateComponentJob() error = %v", err)
	}
	secret, err := client.kube.CoreV1().Secrets("test").Get(
		context.Background(), "config-update", metav1.GetOptions{},
	)
	if err != nil {
		t.Fatalf("get Secret: %v", err)
	}
	if got := string(secret.Data["vta.toml"]); got != "ok = true\n" {
		t.Fatalf("secret data = %q", got)
	}
	job, err := client.kube.BatchV1().Jobs("test").Get(
		context.Background(), "config-update", metav1.GetOptions{},
	)
	if err != nil {
		t.Fatalf("get Job: %v", err)
	}
	mounts := job.Spec.Template.Spec.Containers[0].VolumeMounts
	if len(mounts) != 1 || mounts[0].MountPath != "/config" || !mounts[0].ReadOnly {
		t.Fatalf("secret mount = %#v", mounts)
	}
}

func TestCreateComponentJobMountsExtraVolume(t *testing.T) {
	client := &Client{kube: fake.NewSimpleClientset()}
	if err := client.CreateComponentJob(context.Background(), "test", ComponentJobSpec{
		Name:         "mediator-setup",
		Image:        "example/mediator:test",
		ExtraVolumes: []corev1.Volume{VaultCAVolume()},
		ExtraMounts:  []corev1.VolumeMount{VaultCAVolumeMount()},
	}); err != nil {
		t.Fatalf("CreateComponentJob() error = %v", err)
	}
	job, err := client.kube.BatchV1().Jobs("test").Get(
		context.Background(), "mediator-setup", metav1.GetOptions{},
	)
	if err != nil {
		t.Fatalf("get Job: %v", err)
	}
	volumes := job.Spec.Template.Spec.Volumes
	mounts := job.Spec.Template.Spec.Containers[0].VolumeMounts
	if len(volumes) != 1 || volumes[0].ConfigMap == nil || volumes[0].ConfigMap.Name != VaultCAConfigMapName {
		t.Fatalf("extra volumes = %#v", volumes)
	}
	if len(mounts) != 1 || mounts[0].MountPath != VaultCAMountPath || !mounts[0].ReadOnly {
		t.Fatalf("extra mounts = %#v", mounts)
	}
}

func TestCreateComponentDeploymentUsesConfiguredHealthReadinessProbe(t *testing.T) {
	client := &Client{kube: fake.NewSimpleClientset()}

	if err := client.CreateComponentDeployment(context.Background(), "test", ComponentDeploymentSpec{
		Name:          "mediator",
		Image:         "example/mediator:test",
		Port:          7037,
		ReadinessPath: "/mediator/v1/readyz",
		LivenessPath:  "/mediator/v1/livez",
		StartupPath:   "/mediator/v1/livez",
	}); err != nil {
		t.Fatalf("CreateComponentDeployment() error = %v", err)
	}

	deployment, err := client.kube.AppsV1().Deployments("test").Get(
		context.Background(), "mediator", metav1.GetOptions{},
	)
	if err != nil {
		t.Fatalf("get Deployment: %v", err)
	}
	probe := deployment.Spec.Template.Spec.Containers[0].ReadinessProbe
	if probe == nil || probe.HTTPGet == nil {
		t.Fatal("readiness probe is not an HTTP probe")
	}
	if probe.HTTPGet.Path != "/mediator/v1/readyz" {
		t.Fatalf("readiness path = %q, want /mediator/v1/readyz", probe.HTTPGet.Path)
	}
	liveness := deployment.Spec.Template.Spec.Containers[0].LivenessProbe
	if liveness == nil || liveness.HTTPGet == nil || liveness.HTTPGet.Path != "/mediator/v1/livez" {
		t.Fatalf("unexpected liveness probe: %+v", liveness)
	}
	startup := deployment.Spec.Template.Spec.Containers[0].StartupProbe
	if startup == nil || startup.HTTPGet == nil || startup.HTTPGet.Path != "/mediator/v1/livez" {
		t.Fatalf("unexpected startup probe: %+v", startup)
	}
	if probe.HTTPGet.Port.IntVal != 7037 {
		t.Fatalf("readiness port = %d, want 7037", probe.HTTPGet.Port.IntVal)
	}
}

func TestCreateSetupResourcesUsesVtaStorageSize(t *testing.T) {
	client := &Client{kube: fake.NewSimpleClientset()}
	storageSize := "512Mi"

	if err := client.CreateSetupResources(
		context.Background(), "test", 42, "setup = true", "example/vta:test", storageSize,
	); err != nil {
		t.Fatalf("CreateSetupResources() error = %v", err)
	}

	pvc, err := client.kube.CoreV1().PersistentVolumeClaims("test").Get(
		context.Background(), VtaPVCName(42), metav1.GetOptions{},
	)
	if err != nil {
		t.Fatalf("get PVC: %v", err)
	}
	got := pvc.Spec.Resources.Requests[corev1.ResourceStorage]
	want := resource.MustParse(storageSize)
	if got.Cmp(want) != 0 {
		t.Fatalf("storage request = %s, want %s", got.String(), want.String())
	}
}

func TestCreateSetupResourcesRejectsInvalidStorageSize(t *testing.T) {
	client := &Client{kube: fake.NewSimpleClientset()}
	if err := client.CreateSetupResources(
		context.Background(), "test", 42, "setup = true", "example/vta:test", "invalid",
	); err == nil {
		t.Fatal("CreateSetupResources() error = nil, want invalid storage error")
	}
}

func TestCreateSetupResourcesKeepsExistingVtaStorageSize(t *testing.T) {
	client := &Client{kube: fake.NewSimpleClientset()}
	ctx := context.Background()
	if err := client.CreateSetupResources(ctx, "test", 42, "setup = true", "example/vta:test", "200Mi"); err != nil {
		t.Fatal(err)
	}
	if err := client.CreateSetupResources(ctx, "test", 42, "setup = true", "example/vta:test", "2Gi"); err != nil {
		t.Fatal(err)
	}
	pvc, err := client.kube.CoreV1().PersistentVolumeClaims("test").Get(ctx, VtaPVCName(42), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	got := pvc.Spec.Resources.Requests[corev1.ResourceStorage]
	want := resource.MustParse("200Mi")
	if got.Cmp(want) != 0 {
		t.Fatalf("existing storage request = %s, want %s", got.String(), want.String())
	}
}

func TestDeleteAllComponentJobsDeletesMediatorAdminReader(t *testing.T) {
	readerJob := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
		Name: FSMediatorAdminReaderName(14), Namespace: "test",
	}}
	readerPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: FSMediatorAdminReaderName(14) + "-pod", Namespace: "test",
		Labels: map[string]string{"job-name": FSMediatorAdminReaderName(14)},
	}}
	unrelated := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "unrelated", Namespace: "test",
	}}
	client := &Client{kube: fake.NewSimpleClientset(readerJob, readerPod, unrelated)}

	client.DeleteAllComponentJobs(context.Background(), "test", 14)

	if _, err := client.kube.BatchV1().Jobs("test").Get(context.Background(), readerJob.Name, metav1.GetOptions{}); !k8serrors.IsNotFound(err) {
		t.Fatalf("mediator admin reader Job remains after teardown: %v", err)
	}
	if _, err := client.kube.CoreV1().Pods("test").Get(context.Background(), readerPod.Name, metav1.GetOptions{}); !k8serrors.IsNotFound(err) {
		t.Fatalf("mediator admin reader Pod remains after teardown: %v", err)
	}
	if _, err := client.kube.CoreV1().Pods("test").Get(context.Background(), unrelated.Name, metav1.GetOptions{}); err != nil {
		t.Fatalf("unrelated Pod was deleted: %v", err)
	}
}

func TestExpandExistingVTAVolume(t *testing.T) {
	ctx := context.Background()
	client := &Client{kube: fake.NewSimpleClientset()}
	if err := client.CreateComponentPVC(ctx, "test", "vta", "1Gi"); err != nil {
		t.Fatal(err)
	}
	view, err := client.VTAVolume(ctx, "test", "vta", nil)
	if err != nil || view.Requested != "1Gi" || len(view.Options) != 1 || view.Options[0].Mi != 2048 {
		t.Fatalf("import manually expanded claim: %+v, %v", view, err)
	}
	size := int64(2048)
	for i := 0; i < 2; i++ {
		view, err = client.VTAVolume(ctx, "test", "vta", &size)
		if err != nil || view.Requested != "2Gi" || view.Capacity == "2Gi" || len(view.Options) != 0 {
			t.Fatalf("request pending expansion: %+v, %v", view, err)
		}
	}
	for _, size := range []int64{512, 400, 4096} {
		if _, err := client.VTAVolume(ctx, "test", "vta", &size); !k8serrors.IsBadRequest(err) {
			t.Errorf("requested %dMi: want rejection, got %v", size, err)
		}
	}
}
