package k8s

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
)

const serviceRestartAnnotation = "vtafarm.ic3software.com/service-restart-id"

func (c *Client) RestartDeployment(ctx context.Context, ns, name, selector string) error {
	deployments := c.kube.AppsV1().Deployments(ns)
	restartID := uuid.NewString()
	replicas := int32(1)
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		deploy, err := deployments.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if deploy.Spec.Replicas != nil {
			replicas = *deploy.Spec.Replicas
		}
		if replicas == 0 || deploy.Spec.Paused {
			return fmt.Errorf("deployment %s is scaled down or paused", name)
		}
		// Older deployments can still use RollingUpdate with a single-writer PVC.
		deploy.Spec.Strategy = appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType}
		if deploy.Spec.Template.Annotations == nil {
			deploy.Spec.Template.Annotations = map[string]string{}
		}
		deploy.Spec.Template.Annotations[serviceRestartAnnotation] = restartID
		_, err = deployments.Update(ctx, deploy, metav1.UpdateOptions{})
		return err
	})
	if err != nil {
		return fmt.Errorf("could not restart %s: %w", name, err)
	}

	reason := "waiting for a replacement pod"
	err = wait.PollUntilContextCancel(ctx, 2*time.Second, true, func(ctx context.Context) (bool, error) {
		pods, err := c.kube.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{LabelSelector: selector})
		if err != nil {
			return false, err
		}
		var ready int32
		for _, pod := range pods.Items {
			// An old Ready pod can still match the deployment selector during replacement.
			if pod.Annotations[serviceRestartAnnotation] != restartID || pod.DeletionTimestamp != nil {
				continue
			}
			if podReady(&pod) {
				ready++
				continue
			}
			reason = fmt.Sprintf("pod %s is not ready", pod.Name)
			for _, status := range append(pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses...) {
				if w := status.State.Waiting; w != nil {
					reason = fmt.Sprintf("pod %s container %s: %s", pod.Name, status.Name, w.Reason)
					if w.Reason == "CrashLoopBackOff" && status.RestartCount >= 3 {
						return false, errors.New(reason)
					}
				}
			}
		}
		return ready == replicas, nil
	})
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("timed out waiting for %s: %s: %w", name, reason, err)
	}
	return err
}
