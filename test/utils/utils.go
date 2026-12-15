/*
Copyright 2025 The RBG Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package utils

import (
	"context"
	"os"
	"time"

	"github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kubecontroller "k8s.io/kubernetes/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha1 "sigs.k8s.io/rbgs/api/workloads/v1alpha1"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
)

const (
	Timeout  = 150 * time.Second
	Interval = time.Millisecond * 250

	DefaultEngineRuntimeProfileName = "patio-runtime"
)

// DefaultImage is the main container image of the e2e workloads. It defaults to
// docker.io nginx:latest and can be overridden with E2E_DEFAULT_IMAGE, for
// example to use a registry mirror. hack/preload-e2e-images.sh preloads the
// image into the Kind cluster and exports E2E_DEFAULT_IMAGE for its registry mode.
var DefaultImage = defaultImage()

func defaultImage() string {
	if image := os.Getenv("E2E_DEFAULT_IMAGE"); image != "" {
		return image
	}
	return "nginx:latest"
}

func CreatePatioRuntime(ctx context.Context, rclient client.Client) error {
	runtime := workloadsv1alpha2.ClusterEngineRuntimeProfile{
		ObjectMeta: metav1.ObjectMeta{
			Name: DefaultEngineRuntimeProfileName,
		},
		Spec: workloadsv1alpha2.ClusterEngineRuntimeProfileSpec{
			Volumes: []v1.Volume{
				{
					Name: "patio-group-config",
					VolumeSource: v1.VolumeSource{
						EmptyDir: &v1.EmptyDirVolumeSource{},
					},
				},
			},
			Containers: []v1.Container{
				{
					Name:  "patio-runtime",
					Image: "registry-cn-hangzhou.ack.aliyuncs.com/dev/patio-runtime:v0.2.0",
					VolumeMounts: []v1.VolumeMount{
						{
							Name:      "patio-group-config",
							MountPath: "/etc/patio",
						},
					},
				},
			},
			UpdateStrategy: workloadsv1alpha2.NoUpdateStrategy,
		},
	}

	if err := rclient.Create(ctx, &runtime); err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}

	return nil
}

func UpdateRbg(
	ctx context.Context, rclient client.Client, rbg *workloadsv1alpha1.RoleBasedGroup,
	updateFunc func(rbg *workloadsv1alpha1.RoleBasedGroup),
) {
	logger := log.FromContext(ctx)

	gomega.Eventually(
		func() bool {
			err := rclient.Get(
				ctx, client.ObjectKey{
					Name:      rbg.Name,
					Namespace: rbg.Namespace,
				}, rbg,
			)
			if err != nil {
				logger.V(1).Error(err, "get rbg error")
				return false
			}
			updateFunc(rbg)

			err = rclient.Update(ctx, rbg)
			if err != nil {
				logger.V(1).Error(err, "update rbg error")
			}
			return err == nil
		}, Timeout, Interval,
	).Should(gomega.BeTrue())
}

func UpdateRbgSet(
	ctx context.Context, rclient client.Client, rbgset *workloadsv1alpha1.RoleBasedGroupSet,
	updateFunc func(rbgset *workloadsv1alpha1.RoleBasedGroupSet),
) {
	logger := log.FromContext(ctx)

	gomega.Eventually(
		func() bool {
			err := rclient.Get(
				ctx, client.ObjectKey{
					Name:      rbgset.Name,
					Namespace: rbgset.Namespace,
				}, rbgset,
			)
			if err != nil {
				logger.V(1).Error(err, "get rbg error")
				return false
			}
			updateFunc(rbgset)

			err = rclient.Update(ctx, rbgset)
			if err != nil {
				logger.V(1).Error(err, "update rbgset error")
			}
			return err == nil
		}, Timeout, Interval,
	).Should(gomega.BeTrue())
}

func MapContains(m map[string]string, key, value string) bool {
	for k, v := range m {
		if k == key && v == value {
			return true
		}
	}
	return false
}

// GetActivePodCount returns the count of active pods for a given RBG.
// Uses the native Kubernetes IsPodActive function for consistency.
func GetActivePodCount(ctx context.Context, rclient client.Client, namespace, rbgName string) (int, error) {
	podList := &v1.PodList{}
	if err := rclient.List(ctx, podList,
		client.InNamespace(namespace),
		client.MatchingLabels{constants.GroupNameLabelKey: rbgName}); err != nil {
		return 0, err
	}

	// Use native IsPodActive from k8s.io/kubernetes/pkg/controller
	// Pod is active if: Phase != Succeeded && Phase != Failed && DeletionTimestamp == nil
	count := 0
	for i := range podList.Items {
		if kubecontroller.IsPodActive(&podList.Items[i]) {
			count++
		}
	}
	return count, nil
}
