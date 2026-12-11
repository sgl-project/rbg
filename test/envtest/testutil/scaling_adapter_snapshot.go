/*
Copyright 2026 The RBG Authors.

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

package testutil

import (
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
)

// Ignore readiness progress, but retain templates, revisions, identities and container restart state.
type ScalingAdapterRenderedSnapshot struct {
	Workloads map[string]workloadsv1alpha2.RoleInstanceSet
	Instances map[string]workloadsv1alpha2.RoleInstance
	Pods      map[string]corev1.Pod
	Revisions map[string]appsv1.ControllerRevision
	Services  map[string]corev1.Service
}

// SnapshotScalingAdapterResources captures rendered resources in the namespace for comparison.
func SnapshotScalingAdapterResources(g Gomega, namespace string) ScalingAdapterRenderedSnapshot {
	result := ScalingAdapterRenderedSnapshot{
		Workloads: map[string]workloadsv1alpha2.RoleInstanceSet{},
		Instances: map[string]workloadsv1alpha2.RoleInstance{},
		Pods:      map[string]corev1.Pod{},
		Revisions: map[string]appsv1.ControllerRevision{},
		Services:  map[string]corev1.Service{},
	}
	workloads := &workloadsv1alpha2.RoleInstanceSetList{}
	g.Expect(K8sClient.List(Ctx, workloads, client.InNamespace(namespace))).To(Succeed())
	for _, workload := range workloads.Items {
		workload.ResourceVersion = ""
		workload.ManagedFields = nil
		workload.Status = workloadsv1alpha2.RoleInstanceSetStatus{
			CurrentRevision: workload.Status.CurrentRevision,
			UpdateRevision:  workload.Status.UpdateRevision,
		}
		result.Workloads[workload.Name] = workload
	}
	instances := &workloadsv1alpha2.RoleInstanceList{}
	g.Expect(K8sClient.List(Ctx, instances, client.InNamespace(namespace))).To(Succeed())
	for _, instance := range instances.Items {
		instance.ResourceVersion = ""
		instance.ManagedFields = nil
		instance.Status = workloadsv1alpha2.RoleInstanceStatus{
			CurrentRevision: instance.Status.CurrentRevision,
			UpdateRevision:  instance.Status.UpdateRevision,
		}
		result.Instances[instance.Name] = instance
	}
	pods := &corev1.PodList{}
	g.Expect(K8sClient.List(Ctx, pods, client.InNamespace(namespace))).To(Succeed())
	for _, pod := range pods.Items {
		pod.ResourceVersion = ""
		pod.ManagedFields = nil
		pod.Status = corev1.PodStatus{
			ContainerStatuses:     pod.Status.ContainerStatuses,
			InitContainerStatuses: pod.Status.InitContainerStatuses,
		}
		result.Pods[pod.Name] = pod
	}
	revisions := &appsv1.ControllerRevisionList{}
	g.Expect(K8sClient.List(Ctx, revisions, client.InNamespace(namespace))).To(Succeed())
	for _, revision := range revisions.Items {
		result.Revisions[revision.Name] = revision
	}
	services := &corev1.ServiceList{}
	g.Expect(K8sClient.List(Ctx, services, client.InNamespace(namespace))).To(Succeed())
	for _, service := range services.Items {
		result.Services[service.Name] = service
	}
	return result
}
