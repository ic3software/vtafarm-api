package privatevta

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	app "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"

	"github.com/ic3software/vtafarm-api/internal/k8s"
)

type cluster interface {
	Kubernetes() kubernetes.Interface
	RunningPod(context.Context, string, string) (string, string, error)
	ExecInput(context.Context, string, string, string, []string, io.Reader) (string, error)
	WaitForComponentDeploymentReadyOrRestarts(context.Context, string, string, string, time.Duration, int32) error
	WaitForComponentPodsGone(context.Context, string, string, time.Duration) error
	CreateVtaService(context.Context, string, uint) error
	CreateVtaIngress(context.Context, string, uint, string) error
	PodLogsSnapshot(context.Context, string, string, int64) (string, error)
}

const maintenance = "vtafarm.ic3software.com/private-vta-maintenance"
const checkpoint = "vtafarm.ic3software.com/private-vta-original"

func (m *migration) selector() string { return fmt.Sprintf("app=vta,session-id=%d", m.s.ID) }
func (m *migration) name() string     { return k8s.VtaDeploymentName(m.s.ID) }

func (m *migration) workload(ctx context.Context) (*app.Deployment, error) {
	d, err := m.k.Kubernetes().AppsV1().Deployments(m.ns).Get(ctx, m.name(), meta.GetOptions{})
	if err != nil {
		return nil, err
	}
	spec := d.Spec.Template.Spec
	if d.DeletionTimestamp != nil || d.Spec.Paused || d.Spec.Replicas == nil || *d.Spec.Replicas > 1 ||
		d.Labels["session-id"] != fmt.Sprint(m.s.ID) || d.Spec.Template.Labels["app"] != "vta" || d.Spec.Template.Labels["session-id"] != fmt.Sprint(m.s.ID) ||
		len(spec.Containers) != 1 || spec.Containers[0].Name != "vta" || spec.Containers[0].Image != m.s.VtaImage || spec.ServiceAccountName != k8s.VtaServiceAccount ||
		spec.Containers[0].WorkingDir != "/work/vta" || len(spec.Volumes) != 1 || spec.Volumes[0].PersistentVolumeClaim == nil || spec.Volumes[0].PersistentVolumeClaim.ClaimName != k8s.VtaPVCName(m.s.ID) {
		return nil, errors.New("unexpected deployment identity, image, replicas or storage")
	}
	mounts := spec.Containers[0].VolumeMounts
	if len(mounts) != 1 || mounts[0].Name != spec.Volumes[0].Name || mounts[0].MountPath != "/work/vta" || mounts[0].ReadOnly || mounts[0].SubPath != "" || mounts[0].SubPathExpr != "" || len(spec.SchedulingGates) > 0 {
		return nil, errors.New("VTA storage or scheduling policy requires manual review")
	}
	if err := k8s.SetVTAProbeMode(d.DeepCopy(), true); err != nil {
		return nil, err
	}
	return d, nil
}

func (m *migration) exec(ctx context.Context, pod string, cmd []string, input []byte) ([]byte, error) {
	var in io.Reader
	if input != nil {
		in = bytes.NewReader(input)
	}
	out, err := m.k.ExecInput(ctx, m.ns, pod, "vta", cmd, in)
	if err != nil {
		return nil, errors.New("VTA container command failed")
	}
	return []byte(out), nil
}

func (m *migration) verifyRunning(ctx context.Context, private bool) error {
	if err := m.k.WaitForComponentDeploymentReadyOrRestarts(ctx, m.ns, m.name(), m.selector(), 3*time.Minute, 2); err != nil {
		return err
	}
	pod, _, err := m.k.RunningPod(ctx, m.ns, m.selector())
	if err != nil {
		return err
	}
	raw, err := m.readConfig(ctx, pod)
	if err != nil {
		return err
	}
	want, err := m.config(raw, private)
	if err != nil || !bytes.Equal(raw, want) {
		return errors.New("running listener config does not match target")
	}
	if _, err = m.exec(ctx, pod, []string{"sh", "-ec", `for path in livez readyz; do curl --noproxy '*' -fsS --max-time 3 -o /dev/null "http://127.0.0.1:8100/$path"; done`}, nil); err != nil {
		return errors.New("local /livez or /readyz failed")
	}
	if !private && !m.selfService {
		return nil
	}
	return m.checkMediator(ctx, pod)
}

// Old pods may have rotated away their startup logs. After restart the
// positive connection event must follow any observed disconnect.
func messagingState(logs string) int {
	connected := strings.LastIndex(logs, "VTA messaging connected to mediator")
	stopped := max(strings.LastIndex(logs, "VTA messaging stopped"), strings.LastIndex(logs, "failed to start DIDComm messaging"), strings.LastIndex(logs, "mediator reconnect gave up"))
	if connected > stopped {
		return 1
	}
	if stopped >= 0 {
		return -1
	}
	return 0
}

func (m *migration) checkMediator(ctx context.Context, pod string) error {
	// Neither health endpoint covers messaging. Require evidence from the
	// new process, without printing any potentially sensitive application logs.
	err := wait.PollUntilContextTimeout(ctx, 3*time.Second, 90*time.Second, true, func(ctx context.Context) (bool, error) {
		logs, e := m.k.PodLogsSnapshot(ctx, m.ns, m.selector(), 2000)
		if e != nil {
			return false, e
		}
		current, _, e := m.k.RunningPod(ctx, m.ns, m.selector())
		if e != nil || current != pod {
			return false, errors.New("pod changed during verification")
		}
		return messagingState(logs) > 0, nil
	})
	if err != nil {
		return errors.New("could not confirm mediator connection; public resources retained")
	}
	return nil
}

func (m *migration) maintenancePod(d *app.Deployment) *core.Pod {
	c := d.Spec.Template.Spec.Containers[0]
	owner := meta.NewControllerRef(d, app.SchemeGroupVersion.WithKind("Deployment"))
	owner.BlockOwnerDeletion = nil
	return &core.Pod{
		ObjectMeta: meta.ObjectMeta{
			Name: m.name() + "-private-migration", Namespace: m.ns,
			OwnerReferences: []meta.OwnerReference{*owner},
		},
		Spec: core.PodSpec{
			ServiceAccountName:            k8s.VtaServiceAccount,
			RestartPolicy:                 core.RestartPolicyNever,
			ActiveDeadlineSeconds:         ptr.To[int64](600),
			TerminationGracePeriodSeconds: ptr.To[int64](5),
			Volumes:                       d.Spec.Template.Spec.Volumes,
			Containers: []core.Container{{
				Name: "vta", Image: c.Image, WorkingDir: c.WorkingDir,
				Resources: c.Resources, VolumeMounts: c.VolumeMounts,
				Command: []string{"sleep", "600"},
			}},
		},
	}
}

func (m *migration) removePod(ctx context.Context, pod *core.Pod) error {
	pods := m.k.Kubernetes().CoreV1().Pods(m.ns)
	err := pods.Delete(ctx, pod.Name, meta.DeleteOptions{Preconditions: &meta.Preconditions{UID: &pod.UID}})
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return wait.PollUntilContextTimeout(ctx, time.Second, time.Minute, true, func(ctx context.Context) (bool, error) {
		_, err := pods.Get(ctx, pod.Name, meta.GetOptions{})
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		return false, err
	})
}

// Only one process may open the fjall store. Persist a recovery marker with
// scale-down, then restore a single replica even on cancellation.
func (m *migration) offline(ctx context.Context, d *app.Deployment, private bool) (err error) {
	pods := m.k.Kubernetes().CoreV1().Pods(m.ns)
	deployments := m.k.Kubernetes().AppsV1().Deployments(m.ns)
	worker := m.maintenancePod(d)
	stale, e := pods.Get(ctx, worker.Name, meta.GetOptions{})
	if e == nil {
		if *d.Spec.Replicas != 0 || !meta.IsControlledBy(stale, d) || d.Annotations[checkpoint] == "" {
			return errors.New("unexpected existing maintenance pod")
		}
		if err = m.removePod(ctx, stale); err != nil {
			return err
		}
	} else if !apierrors.IsNotFound(e) {
		return e
	}
	if d.Annotations == nil {
		d.Annotations = map[string]string{}
	}
	d.Annotations[checkpoint] = m.original
	d.Annotations[maintenance] = "true"
	d.Spec.Replicas = ptr.To[int32](0)
	stopped, err := deployments.Update(ctx, d, meta.UpdateOptions{})
	if err != nil {
		return err
	}
	resumePrivate := stopped.Spec.Template.Spec.Containers[0].ReadinessProbe.Exec != nil
	var p *core.Pod
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 100*time.Second)
		defer cancel()
		if p != nil && p.UID != "" {
			if e := m.removePod(cleanup, p); e != nil {
				err = errors.Join(err, fmt.Errorf("remove maintenance pod before restart: %w", e))
				return
			}
		}
		dep, e := m.workload(cleanup)
		if e == nil && (dep.UID != stopped.UID || dep.Generation != stopped.Generation || *dep.Spec.Replicas != 0 || dep.Annotations[checkpoint] != m.original) {
			e = errors.New("Deployment changed during migration")
		}
		if e == nil {
			e = k8s.SetVTAProbeMode(dep, resumePrivate)
		}
		if e == nil {
			delete(dep.Annotations, maintenance)
			dep.Spec.Replicas = ptr.To[int32](1)
			_, e = deployments.Update(cleanup, dep, meta.UpdateOptions{})
		}
		if e != nil {
			err = errors.Join(err, fmt.Errorf("restart VTA: %w", e))
		}
	}()
	if err = m.k.WaitForComponentPodsGone(ctx, m.ns, m.selector(), 2*time.Minute); err != nil {
		return err
	}
	p, err = pods.Create(ctx, worker, meta.CreateOptions{})
	if err != nil {
		return err
	}
	err = wait.PollUntilContextTimeout(ctx, 2*time.Second, 2*time.Minute, true, func(ctx context.Context) (bool, error) {
		live, e := pods.Get(ctx, p.Name, meta.GetOptions{})
		if e != nil {
			return false, e
		}
		if live.UID != p.UID || live.Status.Phase == core.PodFailed {
			return false, errors.New("maintenance pod failed or replaced")
		}
		return live.Status.Phase == core.PodRunning, nil
	})
	if err != nil {
		return err
	}
	raw, err := m.readConfig(ctx, p.Name)
	if err != nil {
		return err
	}
	desired, err := m.config(raw, private)
	if err != nil {
		return err
	}
	resumePrivate = private
	if !bytes.Equal(raw, desired) {
		resumePrivate = !private
	}
	if private && !bytes.Equal(raw, desired) {
		// Keep the original only on its own PVC. A retry must never replace it.
		const backup = `umask 077
file=config.toml.vtafarm-before-private
if test -e "$file"; then test -f "$file"; test ! -L "$file"; exit 0; fi
tmp=$(mktemp ./config.backup.XXXXXXXX)
trap 'rm -f "$tmp"' EXIT
cat config.toml > "$tmp"
mv "$tmp" "$file"`
		if _, err = m.exec(ctx, p.Name, []string{"sh", "-ec", backup}, nil); err != nil {
			return errors.New("cannot save original config on PVC")
		}
	}
	fmt.Println("  reconcile signed WebVH log and verify publication")
	if err = m.updateDID(ctx, p.Name, private); err != nil {
		return err
	}
	if err = m.writeConfig(ctx, p.Name, raw, desired); err != nil {
		return err
	}
	resumePrivate = private
	return nil
}
