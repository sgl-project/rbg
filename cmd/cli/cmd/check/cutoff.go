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

package check

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/cli-runtime/pkg/genericclioptions"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/cmd/cli/util"
)

const (
	// v1alpha1 is the API version whose storage the v0.10.0 cutoff removes.
	v1alpha1 = "v1alpha1"
	// migrationDoc is the operator guide for emptying a pre-cutoff cluster.
	// It is printed in Job logs, where no repository checkout exists, so it
	// points to the published document rather than a repo-relative path.
	migrationDoc = "https://github.com/sgl-project/rbg/blob/main/doc/migration-v1alpha1-to-v1alpha2.md"
	// listPageSize keeps every list request bounded on large clusters.
	listPageSize = 500
)

var crdGVR = schema.GroupVersionResource{
	Group:    "apiextensions.k8s.io",
	Version:  "v1",
	Resource: "customresourcedefinitions",
}

// dualVersionCRDs served both v1alpha1 and v1alpha2 before the cutoff. Their
// status.storedVersions must contain only v1alpha2: a remaining v1alpha1 entry
// means objects may still be encoded as v1alpha1 in etcd.
var dualVersionCRDs = []string{
	"clusterengineruntimeprofiles.workloads.x-k8s.io",
	"rolebasedgroups.workloads.x-k8s.io",
	"rolebasedgroupscalingadapters.workloads.x-k8s.io",
	"rolebasedgroupsets.workloads.x-k8s.io",
}

// removedV1alpha1OnlyCRDs held only v1alpha1 objects. v0.10.0 installs no
// replacement, so the cutoff requires that they have been deleted after their
// objects were removed.
var removedV1alpha1OnlyCRDs = []string{
	"instances.workloads.x-k8s.io",
	"instancesets.workloads.x-k8s.io",
}

// roleBasedGroupCRD and roleBasedGroupSetCRD gate the object scans: on a fresh
// install the CRDs do not exist yet and there is nothing to inventory.
const (
	roleBasedGroupCRD    = "rolebasedgroups.workloads.x-k8s.io"
	roleBasedGroupSetCRD = "rolebasedgroupsets.workloads.x-k8s.io"
)

type cutoffOptions struct {
	cf      *genericclioptions.ConfigFlags
	timeout time.Duration
}

func newCutoffCmd(cf *genericclioptions.ConfigFlags) *cobra.Command {
	o := &cutoffOptions{cf: cf}
	cmd := &cobra.Command{
		Use:   "cutoff",
		Short: "Report resources that block the v0.10.0 v1alpha2-only cutoff",
		Long: `Report resources that block the v0.10.0 v1alpha2-only cutoff.

The check is cluster-wide and read-only. It fails when a RoleBasedGroup or a
RoleBasedGroupSet template role still declares a workload type other than
RoleInstanceSet, when the removed v1alpha1-only Instance/InstanceSet CRDs
still exist, or when a
dual-version CRD still records v1alpha1 in status.storedVersions. See ` + migrationDoc + `.`,
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE:         func(cmd *cobra.Command, _ []string) error { return o.run(cmd) },
	}
	cmd.Flags().DurationVar(&o.timeout, "timeout", 2*time.Minute, "Overall check timeout")
	return cmd
}

// roleBasedGroupLister and roleBasedGroupSetLister are satisfied by the
// generated clientset and by its fake in tests.
type roleBasedGroupLister interface {
	List(ctx context.Context, opts metav1.ListOptions) (*workloadsv1alpha2.RoleBasedGroupList, error)
}

type roleBasedGroupSetLister interface {
	List(ctx context.Context, opts metav1.ListOptions) (*workloadsv1alpha2.RoleBasedGroupSetList, error)
}

type cutoffChecker struct {
	// crds reads CustomResourceDefinitions by name.
	crds dynamic.ResourceInterface
	// groups lists RoleBasedGroups across all namespaces.
	groups roleBasedGroupLister
	// sets lists RoleBasedGroupSets across all namespaces.
	sets roleBasedGroupSetLister
	out  io.Writer
}

func (o *cutoffOptions) run(cmd *cobra.Command) error {
	if o.timeout <= 0 {
		return fmt.Errorf("timeout must be positive")
	}
	dynamicClient, err := util.GetDefaultDynamicClient(o.cf)
	if err != nil {
		return err
	}
	rbgClient, err := util.GetRBGClient(o.cf)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), o.timeout)
	defer cancel()

	checker := &cutoffChecker{
		// An empty namespace lists across every namespace.
		crds:   dynamicClient.Resource(crdGVR),
		groups: rbgClient.WorkloadsV1alpha2().RoleBasedGroups(""),
		sets:   rbgClient.WorkloadsV1alpha2().RoleBasedGroupSets(""),
		out:    cmd.OutOrStdout(),
	}
	return checker.run(ctx)
}

func (c *cutoffChecker) run(ctx context.Context) error {
	crds, err := c.getCRDs(ctx)
	if err != nil {
		return err
	}

	findings := c.crdFindings(crds)
	roleFindings, err := c.roleFindings(ctx, crds)
	if err != nil {
		return err
	}
	findings = append(findings, roleFindings...)

	if len(findings) > 0 {
		return fmt.Errorf(
			"cluster is not ready for the v0.10.0 v1alpha2-only cutoff:\n  - %s",
			strings.Join(findings, "\n  - "),
		)
	}
	if _, err := fmt.Fprintln(c.out, "cutoff check passed: no role declares a workload type other than RoleInstanceSet and no v1alpha1 storage remains"); err != nil {
		return err
	}
	return nil
}

// getCRDs reads every CRD the check needs. A missing CRD is not an error: a
// fresh install has none of them yet, and the check must pass so the hook can
// continue into CRD installation.
func (c *cutoffChecker) getCRDs(ctx context.Context) (map[string]*unstructured.Unstructured, error) {
	names := slices.Concat(dualVersionCRDs, removedV1alpha1OnlyCRDs)
	crds := make(map[string]*unstructured.Unstructured, len(names))
	for _, name := range names {
		crd, err := c.crds.Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("get CRD %s: %w", name, err)
		}
		crds[name] = crd
	}
	return crds, nil
}

func (c *cutoffChecker) crdFindings(crds map[string]*unstructured.Unstructured) []string {
	var findings []string
	for _, name := range removedV1alpha1OnlyCRDs {
		if crds[name] == nil {
			continue
		}
		findings = append(findings, fmt.Sprintf(
			"customresourcedefinition %s still exists: delete it after confirming it holds no objects (%s)",
			name, migrationDoc,
		))
	}
	for _, name := range dualVersionCRDs {
		crd := crds[name]
		if crd == nil {
			continue
		}
		stored, found, err := unstructured.NestedStringSlice(crd.Object, "status", "storedVersions")
		if err != nil || !found {
			continue
		}
		if slices.Contains(stored, v1alpha1) {
			findings = append(findings, fmt.Sprintf(
				"customresourcedefinition %s still records %s in status.storedVersions: rewrite every object through v1alpha2 before upgrading (%s)",
				name, v1alpha1, migrationDoc,
			))
		}
	}
	return findings
}

func (c *cutoffChecker) roleFindings(
	ctx context.Context, crds map[string]*unstructured.Unstructured,
) ([]string, error) {
	var findings []string
	if crds[roleBasedGroupCRD] != nil {
		opts := metav1.ListOptions{Limit: listPageSize}
		restarted := false
		findingsBefore := len(findings)
		for {
			list, err := c.groups.List(ctx, opts)
			if err != nil {
				// A compacted continuation token is transient: restart the
				// inventory once from a fresh resource version. A second
				// expiration is an error, not a reason to loop.
				if opts.Continue != "" && !restarted && listExpired(err) {
					restarted = true
					opts.Continue = ""
					// The restart inventories this resource type from a
					// fresh resource version, so discard the partial walk.
					findings = findings[:findingsBefore]
					continue
				}
				return nil, fmt.Errorf("list RoleBasedGroups: %w", err)
			}
			for i := range list.Items {
				group := &list.Items[i]
				findings = append(findings, roleSelectorFindings(
					"RoleBasedGroup", group.Namespace, group.Name, group.Spec.Roles,
				)...)
			}
			opts.Continue = list.Continue
			if opts.Continue == "" {
				break
			}
		}
	}
	if crds[roleBasedGroupSetCRD] != nil {
		opts := metav1.ListOptions{Limit: listPageSize}
		restarted := false
		findingsBefore := len(findings)
		for {
			list, err := c.sets.List(ctx, opts)
			if err != nil {
				if opts.Continue != "" && !restarted && listExpired(err) {
					restarted = true
					opts.Continue = ""
					findings = findings[:findingsBefore]
					continue
				}
				return nil, fmt.Errorf("list RoleBasedGroupSets: %w", err)
			}
			for i := range list.Items {
				set := &list.Items[i]
				findings = append(findings, roleSelectorFindings(
					"RoleBasedGroupSet", set.Namespace, set.Name, set.Spec.GroupTemplate.Spec.Roles,
				)...)
			}
			opts.Continue = list.Continue
			if opts.Continue == "" {
				break
			}
		}
	}
	return findings, nil
}

// listExpired reports whether err is a list continuation-token expiration that
// a fresh list can resolve.
func listExpired(err error) bool {
	return apierrors.IsResourceExpired(err) || apierrors.IsGone(err)
}

// roleSelectorFindings reports every role whose stored workload selector is not
// the v1alpha2 RoleInstanceSet default. The annotation form is authoritative in
// the preferred v1alpha2 representation, so unset means the default.
func roleSelectorFindings(kind, namespace, name string, roles []workloadsv1alpha2.RoleSpec) []string {
	var findings []string
	for i := range roles {
		role := &roles[i]
		workloadType := role.GetWorkloadType()
		if workloadType == constants.RoleInstanceSetWorkloadType {
			continue
		}
		findings = append(findings, fmt.Sprintf(
			"%s %s/%s role %q still selects workload type %q; migrate it to %s before upgrading (%s)",
			kind, namespace, name, role.Name, workloadType,
			constants.RoleInstanceSetWorkloadType, migrationDoc,
		))
	}
	return findings
}
