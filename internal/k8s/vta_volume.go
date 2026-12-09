package k8s

import (
	"context"
	"encoding/json"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

type VolumeSizeOption struct {
	Label string `json:"label"`
	Mi    int64  `json:"mi"`
}

var volumeSizes = []VolumeSizeOption{
	{"512Mi", 512},
	{"1Gi", 1024},
	{"1.5Gi", 1536},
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
	for _, option := range volumeSizes {
		if option.Mi != *targetMi {
			continue
		}
		size := resource.NewQuantity(option.Mi<<20, resource.BinarySI)
		current := pvc.Spec.Resources.Requests.Storage()
		if current.Cmp(*size) > 0 || pvc.Status.Capacity.Storage().Cmp(*size) > 0 {
			return view, apierrors.NewBadRequest("volume size cannot decrease")
		}
		if current.Equal(*size) {
			return view, nil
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
	return view, apierrors.NewBadRequest(fmt.Sprintf("unsupported VTA volume size: %dMi", *targetMi))
}
