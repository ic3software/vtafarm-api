package k8s

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
)

type VolumeSizeOption struct {
	Label string `json:"label"`
	Mi    int64  `json:"mi"`
}

var volumeSizes = []VolumeSizeOption{
	{"200Mi", 200},
	{"400Mi", 400},
	{"600Mi", 600},
	{"800Mi", 800},
	{"1Gi", 1024},
	{"2Gi", 2048},
}

type VTAVolume struct {
	Requested  string                                  `json:"requested"`
	Capacity   string                                  `json:"capacity"`
	Conditions []corev1.PersistentVolumeClaimCondition `json:"conditions,omitempty"`
	Options    []VolumeSizeOption                      `json:"options"`
}

func volumeView(pvc *corev1.PersistentVolumeClaim) VTAVolume {
	requested := pvc.Spec.Resources.Requests.Storage()
	view := VTAVolume{Requested: requested.String(), Capacity: pvc.Status.Capacity.Storage().String(), Conditions: pvc.Status.Conditions, Options: []VolumeSizeOption{}}
	for _, option := range volumeSizes {
		if requested.CmpInt64(option.Mi<<20) < 0 && pvc.Status.Capacity.Storage().CmpInt64(option.Mi<<20) < 0 {
			view.Options = append(view.Options, option)
		}
	}
	return view
}

func (c *Client) VTAVolume(ctx context.Context, ns, name string, targetMi *int64) (VTAVolume, error) {
	claims := c.kube.CoreV1().PersistentVolumeClaims(ns)
	pvc, err := claims.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return VTAVolume{}, err
	}
	view := volumeView(pvc)
	if targetMi == nil {
		return view, nil
	}
	// An older preset may already be requested and still need a remount.
	if *targetMi > 0 && *targetMi <= 2048 && pvc.Spec.Resources.Requests.Storage().CmpInt64(*targetMi<<20) == 0 && pvc.Status.Capacity.Storage().CmpInt64(*targetMi<<20) <= 0 {
		return view, nil
	}
	for _, option := range volumeSizes {
		if option.Mi != *targetMi {
			continue
		}
		size := resource.NewQuantity(option.Mi<<20, resource.BinarySI)
		current := pvc.Spec.Resources.Requests.Storage()
		if current.Cmp(*size) > 0 || pvc.Status.Capacity.Storage().Cmp(*size) > 0 {
			return view, apierrors.NewBadRequest("volume size cannot decrease")
		}
		patch, err := json.Marshal(map[string]any{
			"metadata": map[string]string{"resourceVersion": pvc.ResourceVersion},
			"spec":     map[string]any{"resources": map[string]any{"requests": map[string]string{"storage": size.String()}}},
		})
		if err != nil {
			return view, err
		}
		updated, err := claims.Patch(ctx, name, types.MergePatchType, patch, metav1.PatchOptions{})
		if err != nil {
			return view, err
		}
		return volumeView(updated), nil
	}
	return view, apierrors.NewBadRequest(fmt.Sprintf("unsupported volume size: %dMi", *targetMi))
}

// Wait for controller expansion before restarting: a pod recreated earlier
// can mount the old filesystem and miss the resize.
func (c *Client) FinishVolumeExpansion(ctx context.Context, ns, claim, deployment, selector string, sizeMi int64) (VTAVolume, error) {
	var view VTAVolume
	restarted := false
	err := wait.PollUntilContextCancel(ctx, 2*time.Second, true, func(ctx context.Context) (bool, error) {
		pvc, err := c.kube.CoreV1().PersistentVolumeClaims(ns).Get(ctx, claim, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		view = volumeView(pvc)
		pending := false
		for _, condition := range pvc.Status.Conditions {
			if condition.Status == corev1.ConditionTrue && condition.Type == corev1.PersistentVolumeClaimFileSystemResizePending {
				pending = true
			}
		}
		if pending && !restarted {
			if err := c.RestartDeployment(ctx, ns, deployment, selector); err != nil {
				return false, err
			}
			restarted = true
			return false, nil
		}
		return !pending && pvc.Status.Capacity.Storage().CmpInt64(sizeMi<<20) >= 0, nil
	})
	if err != nil {
		return view, fmt.Errorf("could not confirm %s reached %dMi: %w", claim, sizeMi, err)
	}
	return view, nil
}
