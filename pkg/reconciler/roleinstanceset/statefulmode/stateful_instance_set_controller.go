/*
Copyright 2026 The RBG Authors.
Copyright 2019 The Kruise Authors.
Copyright 2016 The Kubernetes Authors.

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

package statefulmode

import (
	"context"
	stderrors "errors"
	"flag"
	"fmt"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	toolscache "k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
	kubecontroller "k8s.io/kubernetes/pkg/controller"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"
	sigsclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/rbgs/pkg/reconciler/utils/revisionadapter"
	utilclient "sigs.k8s.io/rbgs/pkg/utils/client"
	"sigs.k8s.io/rbgs/pkg/utils/expectations"
	utilhistory "sigs.k8s.io/rbgs/pkg/utils/history"
	"sigs.k8s.io/rbgs/pkg/utils/requeueduration"

	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	instancelisters "sigs.k8s.io/rbgs/client-go/listers/workloads/v1alpha2"
	instanceinplace "sigs.k8s.io/rbgs/pkg/inplace/instance/inplaceupdate"
	instancelifecycle "sigs.k8s.io/rbgs/pkg/inplace/instance/lifecycle"
	setprogressing "sigs.k8s.io/rbgs/pkg/reconciler/roleinstanceset"
)

func init() {
	flag.IntVar(&concurrentReconciles, "stateful-instanceset-workers", concurrentReconciles, "Max concurrent workers for StatefulInstanceSet controller.")
}

const instanceHealthPruneInterval = time.Minute

var (
	// controllerKind contains the schema.GroupVersionKind for this controller type.
	controllerKind       = workloadsv1alpha2.GroupVersion.WithKind("RoleInstanceSet")
	concurrentReconciles = 3

	updateExpectations = expectations.NewUpdateExpectations(revisionadapter.NewDefaultImpl())
	// A replacement intent write must reach the set informer before another
	// reconcile can make scale-down decisions using a newer instance snapshot.
	rolloutStatusExpectations = expectations.NewResourceVersionExpectation()
	// this is a short cut for any sub-functions to notify the reconcile how long to wait to requeue
	durationStore = requeueduration.DurationStore{}

	// global client
	sigsruntimeClient sigsclient.Client

	// instanceUnhealthySince tracks, per set identity and RoleInstance UID, the timestamp at
	// which this controller first observed the instance in an unhealthy state.
	// Removed whenever the controller subsequently observes the same UID
	// as healthy, so the duration only accumulates over CONSECUTIVE unhealthy
	// observations. This is the input to the "stably unhealthy" gate (see
	// stableUnhealthyDuration / isStablyUnhealthy in stateful_instance_set_control.go),
	// which prevents a transient cache view that briefly mislabels a ready
	// instance as not-ready from accumulating enough continuous unhealthy
	// time to trigger a free-delete on an actually-ready base instance.
	//
	// The map is in-memory; on controller restart it resets, which is
	// acceptable — the worst case after a restart is that a genuinely-broken
	// instance takes one extra stableUnhealthyDuration window before it
	// becomes eligible for cleanup.
	instanceUnhealthySince sync.Map // map[types.NamespacedName]*instanceHealthState
)

// NewReconciler creates the Stateful backend.
// It returns an error instead of panicking when the manager cache cannot back
// the listers this controller needs (for example when the cache is configured
// with cache.Options.DefaultNamespaces).
func NewReconciler(mgr manager.Manager) (*ReconcileStatefulInstanceSet, error) {
	// newReconciler's errors already carry their own context; the caller
	// (internal/controller/workloads) adds the constructor layer once.
	return newReconciler(mgr)
}

// sharedIndexInformerForKind returns the SharedIndexInformer backing the
// manager cache for the given kind. The stateful-mode listers are built on a
// single informer indexer, so a cache.Informer that does not expose one is a
// setup error. This happens when these kinds are cached per namespace, through
// cache.Options.DefaultNamespaces or cache.Options.ByObject[...].Namespaces:
// controller-runtime then returns a multiNamespaceInformer, which aggregates one
// informer per namespace and has no single indexer.
//
// The remedy requires care: a cache.Options.ByObject entry with a nil
// Namespaces inherits cache.Options.DefaultNamespaces, so a per-type field
// selector alone does not opt out. The entry must also set Namespaces to an
// empty (non-nil) map, which caches all namespaces for that type and lets the
// field selector do the scoping.
//
// The opted-out informer needs only namespace-scoped RBAC for these kinds:
// for an exact metadata.namespace field selector, controller-runtime sends
// the informer's LIST/WATCH to that namespace. The remedy covers one
// namespace; caching several needs listers that work with a
// multiNamespaceInformer.
func sharedIndexInformerForKind(cacher ctrlcache.Cache, gvk schema.GroupVersionKind) (toolscache.SharedIndexInformer, error) {
	informer, err := cacher.GetInformerForKind(context.Background(), gvk)
	if err != nil {
		return nil, fmt.Errorf("get informer for %s: %w", gvk, err)
	}
	sharedInformer, ok := informer.(toolscache.SharedIndexInformer)
	if !ok {
		return nil, fmt.Errorf("informer for %s is a %T, which does not expose a single SharedIndexInformer; "+
			"the stateful-mode controller cannot cache RoleInstanceSet or RoleInstance per namespace "+
			"(cache.Options.DefaultNamespaces or cache.Options.ByObject[...].Namespaces). "+
			"To scope both kinds to one namespace, give each a cache.Options.ByObject entry with "+
			"Field: fields.OneTermEqualSelector(\"metadata.namespace\", ns) and, when DefaultNamespaces is set, "+
			"Namespaces: map[string]cache.Config{} so the entry does not inherit DefaultNamespaces", gvk, informer)
	}
	return sharedInformer, nil
}

// newReconciler returns the Stateful backend, or an error if the manager
// cache cannot provide the shared-index informers for its listers.
func newReconciler(mgr manager.Manager) (*ReconcileStatefulInstanceSet, error) {
	cacher := mgr.GetCache()
	instanceSetInformer, err := sharedIndexInformerForKind(cacher, controllerKind)
	if err != nil {
		return nil, err
	}
	if _, err := instanceSetInformer.AddEventHandler(toolscache.ResourceEventHandlerFuncs{
		DeleteFunc: forgetRolloutStatusExpectation,
	}); err != nil {
		return nil, fmt.Errorf("register RoleInstanceSet expectation cleanup: %w", err)
	}
	instanceInformer, err := sharedIndexInformerForKind(cacher, workloadsv1alpha2.GroupVersion.WithKind("RoleInstance"))
	if err != nil {
		return nil, err
	}

	roleInstanceSetLister := instancelisters.NewRoleInstanceSetLister(instanceSetInformer.GetIndexer())
	roleInstanceLister := instancelisters.NewRoleInstanceLister(instanceInformer.GetIndexer())

	// Use manager's event recorder
	recorder := mgr.GetEventRecorderFor("stateful-instanceset-controller")

	// new a client
	sigsruntimeClient = utilclient.NewClientFromManager(mgr, "stateful-instanceset-controller")
	statusUpdater := NewRealStatefulInstanceSetStatusUpdater(sigsruntimeClient, roleInstanceSetLister, recorder)

	return &ReconcileStatefulInstanceSet{
		control: NewDefaultStatefulInstanceSetControl(
			NewStatefulInstanceControl(
				sigsruntimeClient,
				roleInstanceLister,
				recorder),
			instanceinplace.New(utilclient.NewClientFromManager(mgr, "stateful-instanceset-controller"), revisionadapter.NewDefaultImpl()),
			instancelifecycle.New(utilclient.NewClientFromManager(mgr, "stateful-instanceset-controller")),
			statusUpdater,
			utilhistory.NewHistory(sigsruntimeClient),
			recorder,
		),
		statusUpdater:         statusUpdater,
		instanceControl:       &realInstanceControl{sigsruntimeClient, recorder},
		roleInstanceLister:    roleInstanceLister,
		roleInstanceSetLister: roleInstanceSetLister,
	}, nil
}

var _ reconcile.Reconciler = &ReconcileStatefulInstanceSet{}

// ReconcileStatefulInstanceSet reconciles a InstanceSet object managing Instance resources
type ReconcileStatefulInstanceSet struct {
	// control returns an interface capable of syncing a stateful set.
	// Abstracted out for testing.
	control       StatefulInstanceSetControlInterface
	statusUpdater StatusUpdaterInterface
	// instanceControl is used for managing instances.
	instanceControl InstanceControlInterface
	// roleInstanceLister is able to list/get role instances from a shared informer's store
	roleInstanceLister instancelisters.RoleInstanceLister
	// roleInstanceSetLister is able to list/get role instance sets from a shared informer's store
	roleInstanceSetLister instancelisters.RoleInstanceSetLister
	// healthPruneMutex protects lastHealthPrune and prevents overlapping sweeps.
	healthPruneMutex sync.Mutex
	lastHealthPrune  time.Time
}

// +kubebuilder:rbac:groups="",resources=events,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=apps,resources=controllerrevisions,verbs=get;list;watch;create;update;patch;delete

// Reconcile reads that state of the cluster for a InstanceSet object and makes changes based on the state read
// and what is in the InstanceSet.Spec
func (ssc *ReconcileStatefulInstanceSet) Reconcile(ctx context.Context, request reconcile.Request) (res reconcile.Result, retErr error) {
	key := request.String()
	namespace := request.Namespace
	name := request.Name

	set, err := ssc.roleInstanceSetLister.RoleInstanceSets(namespace).Get(name)
	if errors.IsNotFound(err) {
		klog.InfoS("InstanceSet deleted", "instanceSet", key)
		updateExpectations.DeleteExpectations(key)
		return reconcile.Result{}, nil
	}
	if err != nil {
		utilruntime.HandleError(fmt.Errorf("unable to retrieve InstanceSet %v from store: %v", key, err))
		return reconcile.Result{}, err
	}
	return ssc.ReconcileSet(ctx, set)
}

// ReconcileSet consumes the same snapshot that passed the shared preflight.
func (ssc *ReconcileStatefulInstanceSet) ReconcileSet(ctx context.Context, set *workloadsv1alpha2.RoleInstanceSet) (res reconcile.Result, retErr error) {
	request := sigsclient.ObjectKeyFromObject(set)
	startTime := time.Now()
	defer func() {
		if retErr == nil {
			if res.RequeueAfter > 0 {
				klog.InfoS("Finished syncing InstanceSet", "instanceSet", request, "elapsedTime", time.Since(startTime), "result", res)
			} else {
				klog.InfoS("Finished syncing InstanceSet", "instanceSet", request, "elapsedTime", time.Since(startTime))
			}
		} else {
			klog.ErrorS(retErr, "Finished syncing InstanceSet error", "instanceSet", request, "elapsedTime", time.Since(startTime))
		}
	}()

	ssc.pruneInstanceHealth(startTime)

	if set.DeletionTimestamp == nil {
		if err := workloadsv1alpha2.ValidateRoleInstanceSetLifecycle(set); err != nil {
			return reconcile.Result{}, err
		}
	}
	if satisfied, _ := rolloutStatusExpectations.IsSatisfied(set); !satisfied {
		// Never time out into destructive work: the informer event or this
		// bounded retry will resume once the successful write is visible.
		return reconcile.Result{RequeueAfter: time.Second}, nil
	}

	selector, err := metav1.LabelSelectorAsSelector(set.Spec.Selector)
	if err != nil {
		utilruntime.HandleError(fmt.Errorf("error converting InstanceSet %v selector: %v", request, err))
		// This is a non-transient error, so don't retry.
		return reconcile.Result{}, nil
	}

	if err := ssc.adoptOrphanRevisions(ctx, set); err != nil {
		// Observe existing owners without adopting or releasing instances on this error path.
		instances, listErr := ssc.roleInstanceLister.RoleInstances(set.Namespace).List(labels.Everything())
		if listErr != nil {
			return reconcile.Result{}, setprogressing.ReportSetDegradedObservationError(ctx, sigsruntimeClient, set, stderrors.Join(err, listErr))
		}
		var owned []*workloadsv1alpha2.RoleInstance
		for _, instance := range instances {
			if metav1.IsControlledBy(instance, set) {
				owned = append(owned, instance)
			}
		}
		return reconcile.Result{}, ssc.statusUpdater.ReportRevisionError(ctx, set, owned, err)
	}

	instances, err := ssc.getInstancesForInstanceSet(ctx, set, selector)
	if err != nil {
		return reconcile.Result{}, setprogressing.ReportSetDegradedObservationError(ctx, sigsruntimeClient, set, err)
	}

	err = ssc.syncStatefulInstanceSet(ctx, set, instances)
	return reconcile.Result{RequeueAfter: durationStore.Pop(getInstanceSetKey(set))}, err
}

// ReconcileBlocked skips revision selection, adoption and creation.
func (ssc *ReconcileStatefulInstanceSet) ReconcileBlocked(ctx context.Context, set *workloadsv1alpha2.RoleInstanceSet, active []*workloadsv1alpha2.RoleInstance, surplus int) error {
	if satisfied, _ := rolloutStatusExpectations.IsSatisfied(set); !satisfied || lifecycleSnapshotsPending(set, active) {
		return nil
	}
	defer durationStore.Pop(getInstanceSetKey(set))
	return ssc.control.ReconcileBlocked(ctx, set, active, surplus)
}

func forgetRolloutStatusExpectation(obj interface{}) {
	if tombstone, ok := obj.(toolscache.DeletedFinalStateUnknown); ok {
		obj = tombstone.Obj
	}
	if set, ok := obj.(*workloadsv1alpha2.RoleInstanceSet); ok {
		rolloutStatusExpectations.Delete(set)
	}
}

// pruneInstanceHealth removes health observations
// for deleted or replaced sets using the informer cache. The outer controller
// returns early for deleted sets, so reclaim their records when another set
// reconciles instead of relying on a NotFound request reaching this reconciler.
// Sweep at most once per minute; other workers skip cleanup while a sweep runs.
func (ssc *ReconcileStatefulInstanceSet) pruneInstanceHealth(now time.Time) {
	if !ssc.healthPruneMutex.TryLock() {
		return
	}
	defer ssc.healthPruneMutex.Unlock()
	if !ssc.lastHealthPrune.IsZero() && now.Sub(ssc.lastHealthPrune) < instanceHealthPruneInterval {
		return
	}
	ssc.lastHealthPrune = now

	instanceUnhealthySince.Range(func(key, value interface{}) bool {
		setKey := key.(types.NamespacedName)
		state := value.(*instanceHealthState)
		set, err := ssc.roleInstanceSetLister.RoleInstanceSets(setKey.Namespace).Get(setKey.Name)
		if errors.IsNotFound(err) || (err == nil && set.UID != state.setUID) {
			// An observation may have replaced this snapshot during the lookup.
			instanceUnhealthySince.CompareAndDelete(key, state)
		}
		return true
	})
}

// adoptOrphanRevisions adopts any orphaned ControllerRevisions matched by set's Selector.
func (ssc *ReconcileStatefulInstanceSet) adoptOrphanRevisions(ctx context.Context, set *workloadsv1alpha2.RoleInstanceSet) error {
	revisions, err := ssc.control.ListRevisions(set)
	if err != nil {
		return err
	}
	orphanRevisions := make([]*appsv1.ControllerRevision, 0)
	for i := range revisions {
		if metav1.GetControllerOf(revisions[i]) == nil {
			orphanRevisions = append(orphanRevisions, revisions[i])
		}
	}
	if len(orphanRevisions) > 0 {
		fresh := &workloadsv1alpha2.RoleInstanceSet{}
		err := sigsruntimeClient.Get(ctx, sigsclient.ObjectKey{Namespace: set.Namespace, Name: set.Name}, fresh)
		if err != nil {
			return err
		}
		if fresh.UID != set.UID {
			return fmt.Errorf("original InstanceSet %v/%v is gone: got uid %v, wanted %v", set.Namespace, set.Name, fresh.UID, set.UID)
		}
		return ssc.control.AdoptOrphanRevisions(set, orphanRevisions)
	}
	return nil
}

// getInstancesForInstanceSet returns the Instances that a given InstanceSet should manage.
// It also reconciles ControllerRef by adopting/orphaning.
//
// NOTE: Returned Instances are pointers to objects from the cache.
//
//	If you need to modify one, you need to copy it first.
func (ssc *ReconcileStatefulInstanceSet) getInstancesForInstanceSet(ctx context.Context, set *workloadsv1alpha2.RoleInstanceSet, selector labels.Selector) ([]*workloadsv1alpha2.RoleInstance, error) {
	// List all instances to include the instances that don't match the selector anymore but
	// has a ControllerRef pointing to this InstanceSet.
	instances, err := ssc.roleInstanceLister.RoleInstances(set.Namespace).List(labels.Everything())
	if err != nil {
		return nil, err
	}

	filter := func(instance *workloadsv1alpha2.RoleInstance) bool {
		// Only claim if it matches our InstanceSet name. Otherwise release/ignore.
		return isMemberOf(set, instance)
	}

	// If any adoptions are attempted, we should first recheck for deletion with
	// an uncached quorum read sometime after listing Instances (see #42639).
	canAdoptFunc := kubecontroller.RecheckDeletionTimestamp(func(ctx context.Context) (metav1.Object, error) {
		fresh := &workloadsv1alpha2.RoleInstanceSet{}
		err := sigsruntimeClient.Get(ctx, sigsclient.ObjectKey{Namespace: set.Namespace, Name: set.Name}, fresh)
		if err != nil {
			return nil, err
		}
		if fresh.UID != set.UID {
			return nil, fmt.Errorf("original InstanceSet %v/%v is gone: got uid %v, wanted %v", set.Namespace, set.Name, fresh.UID, set.UID)
		}
		return fresh, nil
	})

	cm := NewInstanceControllerRefManager(ssc.instanceControl, set, selector, controllerKind, canAdoptFunc)
	return cm.ClaimInstances(ctx, instances, filter)
}

// syncStatefulInstanceSet syncs a tuple of (instanceset, []*Instance).
func (ssc *ReconcileStatefulInstanceSet) syncStatefulInstanceSet(ctx context.Context, set *workloadsv1alpha2.RoleInstanceSet, instances []*workloadsv1alpha2.RoleInstance) error {
	klog.V(4).InfoS("Syncing InstanceSet with instances", "instanceSet", klog.KObj(set), "instanceCount", len(instances))
	// TODO: investigate where we mutate the set during the update as it is not obvious.
	if err := ssc.control.UpdateStatefulInstanceSet(ctx, set.DeepCopy(), instances); err != nil {
		return err
	}
	klog.V(4).InfoS("Successfully synced InstanceSet", "instanceSet", klog.KObj(set))
	return nil
}
