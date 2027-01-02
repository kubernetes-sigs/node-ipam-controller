/*
Copyright 2022 The Kubernetes Authors.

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

package ipam

import (
	"container/heap"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	informers "k8s.io/client-go/informers/core/v1"
	clientset "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	v1core "k8s.io/client-go/kubernetes/typed/core/v1"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/workqueue"
	nodeutil "k8s.io/component-helpers/node/util"
	"k8s.io/klog/v2"
	netutil "k8s.io/utils/net"

	v1 "sigs.k8s.io/node-ipam-controller/pkg/apis/clustercidr/v1"
	clustercidrscheme "sigs.k8s.io/node-ipam-controller/pkg/client/clientset/versioned/scheme"
	clustercidrclient "sigs.k8s.io/node-ipam-controller/pkg/client/clientset/versioned/typed/clustercidr/v1"
	clustercidrinformers "sigs.k8s.io/node-ipam-controller/pkg/client/informers/externalversions/clustercidr/v1"
	clustercidrlisters "sigs.k8s.io/node-ipam-controller/pkg/client/listers/clustercidr/v1"
	cidrset "sigs.k8s.io/node-ipam-controller/pkg/controller/ipam/multicidrset"
	controllerutil "sigs.k8s.io/node-ipam-controller/pkg/util/node"
)

const (
	defaultClusterCIDRName       = "default-cluster-cidr"
	defaultClusterCIDRAPIVersion = "networking.x-k8s.io/v1"
	clusterCIDRFinalizer         = "networking.x-k8s.io/cluster-cidr-finalizer"
	ipv4MaxCIDRMask              = 32
	ipv6MaxCIDRMask              = 128
	minPerNodeHostBits           = 4
)

const (
	// The amount of time the nodecontroller polls on the list nodes endpoint.
	apiserverStartupGracePeriod = 10 * time.Minute

	// The no. of NodeSpec updates NC can process concurrently.
	cidrUpdateWorkers = 30

	// cidrUpdateRetries is the no. of times a NodeSpec update will be retried before dropping it.
	cidrUpdateRetries = 3
)

// +kubebuilder:rbac:groups=networking.x-k8s.io,resources=clustercidrs,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=core,resources=nodes,verbs=get;list;watch;patch;update
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch

// CIDRAllocator is an interface implemented by things that know how
// to allocate/occupy/recycle CIDR for nodes.
type CIDRAllocator interface {
	// AllocateOrOccupyCIDR looks at the given node, assigns it a valid
	// CIDR if it doesn't currently have one or mark the CIDR as used if
	// the node already have one.
	AllocateOrOccupyCIDR(logger klog.Logger, node *corev1.Node) error
	// ReleaseCIDR releases the CIDR of the removed node.
	ReleaseCIDR(logger klog.Logger, node *corev1.Node) error
	// Run starts all the working logic of the allocator.
	Run(ctx context.Context)
}

// CIDRAllocatorParams is parameters that's required for creating new
// cidr range allocator.
type CIDRAllocatorParams struct {
	// ClusterCIDRs is list of cluster cidrs.
	ClusterCIDRs []*net.IPNet
	// ServiceCIDR is primary service cidr for cluster.
	ServiceCIDR *net.IPNet
	// SecondaryServiceCIDR is secondary service cidr for cluster.
	SecondaryServiceCIDR *net.IPNet
	// NodeCIDRMaskSizes is list of node cidr mask sizes.
	NodeCIDRMaskSizes []int
}

// CIDRs are reserved, then node resource is patched with them.
// nodeReservedCIDRs holds the reservation info for a node.
type nodeReservedCIDRs struct {
	allocatedCIDRs []*net.IPNet
	nodeName       string
}

// CIDRs are reserved, then node resource is patched with them.
// multiCIDRNodeReservedCIDRs holds the reservation info for a node.
type multiCIDRNodeReservedCIDRs struct {
	nodeReservedCIDRs
	clusterCIDR *cidrset.ClusterCIDR
}

func init() {
	// The event recorder builds the reference to the object of an event from
	// scheme.Scheme. Objects from the informer cache carry no kind, so without
	// the ClusterCIDR types the recorder drops the events on ClusterCIDRs.
	utilruntime.Must(clustercidrscheme.AddToScheme(scheme.Scheme))
}

type multiCIDRRangeAllocator struct {
	client        clientset.Interface
	networkClient clustercidrclient.ClusterCIDRInterface
	// nodeLister is able to list/get nodes and is populated by the shared informer passed to controller.
	nodeLister corelisters.NodeLister
	// nodesSynced returns true if the node shared informer has been synced at least once.
	nodesSynced cache.InformerSynced
	// clusterCIDRLister is able to list/get clustercidrs and is populated by the shared informer passed to controller.
	clusterCIDRLister clustercidrlisters.ClusterCIDRLister
	// clusterCIDRSynced returns true if the clustercidr shared informer has been synced at least once.
	clusterCIDRSynced cache.InformerSynced
	broadcaster       record.EventBroadcaster
	recorder          record.EventRecorder
	// queues are where incoming work is placed to de-dup and to allow "easy"
	// rate limited requeues on errors
	cidrQueue workqueue.TypedRateLimitingInterface[string]
	nodeQueue workqueue.TypedRateLimitingInterface[string]

	// lock guards cidrMap to avoid races in CIDR allocation.
	lock *sync.Mutex
	// cidrMap maps ClusterCIDR names to the allocator state of the ClusterCIDR.
	cidrMap map[string]*clusterCIDREntry
	// eventsStarted is whether Run started sending events to the API server.
	// Until then, recordWarning keeps the events in pendingEvents, which Run
	// records once it has started, so that the events recorded at startup are
	// not dropped. Both are guarded by lock.
	eventsStarted bool
	pendingEvents []func()
}

// clusterCIDREntry is the allocator state of a single ClusterCIDR.
type clusterCIDREntry struct {
	clusterCIDR *cidrset.ClusterCIDR
	// selector is the parsed node selector of the ClusterCIDR. It is nil for a
	// ClusterCIDR without a node selector, which is the catch all config.
	selector *nodeSelector
}

// NewMultiCIDRRangeAllocator returns a CIDRAllocator to allocate CIDRs for node (one for each ip family).
// Caller must always pass in a list of existing nodes to the new allocator.
// NodeList is only nil in testing.
func NewMultiCIDRRangeAllocator(
	ctx context.Context,
	client clientset.Interface,
	networkClient clustercidrclient.ClusterCIDRInterface,
	nodeInformer informers.NodeInformer,
	clusterCIDRInformer clustercidrinformers.ClusterCIDRInformer,
	allocatorParams CIDRAllocatorParams,
	nodeList *corev1.NodeList,
	testCIDRMap map[string]*clusterCIDREntry,
) (CIDRAllocator, error) {
	logger := klog.FromContext(ctx)
	if client == nil {
		logger.Error(nil, "kubeClient is nil when starting multi CIDRRangeAllocator")
		klog.FlushAndExit(klog.ExitFlushTimeout, 1)
	}
	if networkClient == nil {
		logger.Error(nil, "networkClient is nil when starting multi CIDRRangeAllocator")
		klog.FlushAndExit(klog.ExitFlushTimeout, 1)
	}

	eventBroadcaster := record.NewBroadcaster()
	eventSource := corev1.EventSource{
		Component: "multiCIDRRangeAllocator",
	}
	recorder := eventBroadcaster.NewRecorder(scheme.Scheme, eventSource)

	ra := &multiCIDRRangeAllocator{
		client:            client,
		networkClient:     networkClient,
		nodeLister:        nodeInformer.Lister(),
		nodesSynced:       nodeInformer.Informer().HasSynced,
		clusterCIDRLister: clusterCIDRInformer.Lister(),
		clusterCIDRSynced: clusterCIDRInformer.Informer().HasSynced,
		broadcaster:       eventBroadcaster,
		recorder:          recorder,
		cidrQueue: workqueue.NewTypedRateLimitingQueueWithConfig(
			workqueue.DefaultTypedControllerRateLimiter[string](),
			workqueue.TypedRateLimitingQueueConfig[string]{Name: "multi_cidr_range_allocator_cidr"},
		),
		nodeQueue: workqueue.NewTypedRateLimitingQueueWithConfig(
			workqueue.DefaultTypedControllerRateLimiter[string](),
			workqueue.TypedRateLimitingQueueConfig[string]{Name: "multi_cidr_range_allocator_node"},
		),
		lock:    &sync.Mutex{},
		cidrMap: make(map[string]*clusterCIDREntry, 0),
	}

	// testCIDRMap is only set for testing purposes.
	if len(testCIDRMap) > 0 {
		ra.lock.Lock()
		ra.cidrMap = testCIDRMap
		ra.lock.Unlock()
		logger.Info("TestCIDRMap should only be set for testing purposes, if this is seen in production logs, it might be a misconfiguration or a bug")
	}

	ccList, err := listClusterCIDRs(ctx, networkClient)
	if err != nil {
		return nil, err
	}

	if ccList == nil {
		ccList = &v1.ClusterCIDRList{}
	}
	createDefaultClusterCIDR(logger, ccList, allocatorParams)

	// Regenerate the cidrMaps from the existing ClusterCIDRs.
	for _, clusterCIDR := range ccList.Items {
		logger.Info("Regenerating existing ClusterCIDR", "clusterCIDR", clusterCIDR)
		clusterCIDR := clusterCIDR
		// Create an event for invalid ClusterCIDRs, do not crash on failures.
		if err := ra.reconcileBootstrap(ctx, &clusterCIDR); err != nil {
			logger.Error(err, "Error while regenerating existing ClusterCIDR")
			ra.recorder.Event(&clusterCIDR, "Warning", "InvalidClusterCIDR encountered while regenerating ClusterCIDR during bootstrap.", err.Error())
		}
	}

	_, err = clusterCIDRInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) {
			key, err := cache.MetaNamespaceKeyFunc(obj)
			if err == nil {
				ra.cidrQueue.Add(key)
			}
		},
		UpdateFunc: func(old, new any) {
			if apiequality.Semantic.DeepEqual(old, new) {
				return
			}

			key, err := cache.MetaNamespaceKeyFunc(new)
			if err == nil {
				ra.cidrQueue.Add(key)
			}
		},
		DeleteFunc: func(obj any) {
			// IndexerInformer uses a delta cidrQueue, therefore for deletes we have to use this
			// key function.
			key, err := cache.DeletionHandlingMetaNamespaceKeyFunc(obj)
			if err != nil {
				utilruntime.HandleError(fmt.Errorf("couldn't get key for cidr %+v: %w", obj, err))
				return
			}
			ra.cidrQueue.Add(key)
		},
	})
	if err != nil {
		logger.Info("failed to add event handler to clusterCIDRInformer", "err", err)
	}

	ra.lock.Lock()
	if allocatorParams.ServiceCIDR != nil {
		ra.filterOutServiceRange(logger, allocatorParams.ServiceCIDR, ra.cidrMap)
	} else {
		logger.Info("No Service CIDR provided. Skipping filtering out service addresses")
	}

	if allocatorParams.SecondaryServiceCIDR != nil {
		ra.filterOutServiceRange(logger, allocatorParams.SecondaryServiceCIDR, ra.cidrMap)
	} else {
		logger.Info("No Secondary Service CIDR provided. Skipping filtering out secondary service addresses")
	}
	ra.lock.Unlock()

	if nodeList != nil {
		ra.lock.Lock()
		for _, node := range nodeList.Items {
			if len(node.Spec.PodCIDRs) == 0 {
				logger.V(4).Info("Node has no CIDR, ignoring", "node", klog.KObj(&node))
				continue
			}
			logger.Info("Node has CIDR, occupying it in CIDR map", "node", klog.KObj(&node), "podCIDRs", node.Spec.PodCIDRs)
			if err := ra.occupyCIDRs(logger, &node, ra.cidrMap); err != nil {
				// This will happen if:
				// 1. We find garbage in the podCIDRs field. Retrying is useless.
				// 2. CIDR out of range: This means ClusterCIDR is not yet created
				//    or the node is not managed by this IPAM controller
				// This error will be information only, see https://github.com/kubernetes-sigs/node-ipam-controller/issues/27
				logger.Info("Node CIDR has no associated ClusterCIDR, skipping", "node", klog.KObj(&node), "error", err)
			}
		}
		ra.lock.Unlock()
	}

	_, err = nodeInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) {
			key, err := cache.MetaNamespaceKeyFunc(obj)
			if err == nil {
				ra.nodeQueue.Add(key)
			}
		},
		UpdateFunc: func(old, new any) {
			key, err := cache.MetaNamespaceKeyFunc(new)
			if err == nil {
				ra.nodeQueue.Add(key)
			}
		},
		DeleteFunc: func(obj any) {
			ra.handleNodeDelete(logger, obj)
		},
	})
	if err != nil {
		logger.Info("failed to add event handler to nodeInformer", "err", err)
	}

	return ra, nil
}

func (r *multiCIDRRangeAllocator) handleNodeDelete(logger klog.Logger, obj any) {
	node, ok := obj.(*corev1.Node)
	if !ok {
		tombstone, ok := obj.(cache.DeletedFinalStateUnknown)
		if !ok {
			utilruntime.HandleError(fmt.Errorf("couldn't get object from tombstone %+v", obj))
			return
		}
		node, ok = tombstone.Obj.(*corev1.Node)
		if !ok {
			utilruntime.HandleError(fmt.Errorf("tombstone contained object that is not a Node %+v", obj))
			return
		}
	}

	if err := r.ReleaseCIDR(logger, node); err != nil {
		logger.Error(err, "failed to release CIDR")
	}
}

func (r *multiCIDRRangeAllocator) Run(ctx context.Context) {
	defer utilruntime.HandleCrash()

	// Start event processing pipeline.
	logger := klog.FromContext(ctx)
	r.broadcaster.StartStructuredLogging(0)
	logger.Info("Started sending events to API Server")
	r.broadcaster.StartRecordingToSink(&v1core.EventSinkImpl{Interface: r.client.CoreV1().Events("")})
	defer r.broadcaster.Shutdown()
	r.startEvents()

	defer r.cidrQueue.ShutDown()
	defer r.nodeQueue.ShutDown()

	logger.Info("Starting Multi CIDR Range allocator")
	defer logger.Info("Shutting down Multi CIDR Range allocator")

	if !cache.WaitForNamedCacheSync("multi_cidr_range_allocator", ctx.Done(), r.nodesSynced, r.clusterCIDRSynced) {
		return
	}

	for i := 0; i < cidrUpdateWorkers; i++ {
		go wait.UntilWithContext(ctx, r.runCIDRWorker, time.Second)
		go wait.UntilWithContext(ctx, r.runNodeWorker, time.Second)
	}

	<-ctx.Done()
}

// runWorker is a long-running function that will continually call the
// processNextWorkItem function in order to read and process a message on the
// cidrQueue.
func (r *multiCIDRRangeAllocator) runCIDRWorker(ctx context.Context) {
	for r.processNextCIDRWorkItem(ctx) {
	}
}

// processNextWorkItem will read a single work item off the cidrQueue and
// attempt to process it, by calling the syncHandler.
func (r *multiCIDRRangeAllocator) processNextCIDRWorkItem(ctx context.Context) bool {
	logger := klog.FromContext(ctx)
	key, shutdown := r.cidrQueue.Get()
	if shutdown {
		return false
	}

	// We wrap this block in a func so we can defer c.cidrQueue.Done.
	err := func(ctx context.Context, key string) error {
		// We call Done here so the cidrQueue knows we have finished
		// processing this item. We also must remember to call Forget if we
		// do not want this work item being re-queued. For example, we do
		// not call Forget if a transient error occurs, instead the item is
		// put back on the cidrQueue and attempted again after a back-off
		// period.
		defer r.cidrQueue.Done(key)
		// We expect strings to come off the cidrQueue. These are of the
		// form namespace/name. We do this as the delayed nature of the
		// cidrQueue means the items in the informer cache may actually be
		// more up to date that when the item was initially put onto the
		// cidrQueue.
		// Run the syncHandler, passing it the namespace/name string of the
		// Foo resource to be synced.
		if err := r.syncClusterCIDR(ctx, key); err != nil {
			// Put the item back on the cidrQueue to handle any transient errors.
			r.cidrQueue.AddRateLimited(key)
			return fmt.Errorf("error syncing '%s': %s, requeuing", key, err.Error())
		}
		// Finally, if no error occurs we Forget this item so it does not
		// get cidrQueued again until another change happens.
		r.cidrQueue.Forget(key)
		logger.Info("Successfully synced cidr", "key", key)
		return nil
	}(ctx, key)
	if err != nil {
		utilruntime.HandleError(err)
		return true
	}

	return true
}

func (r *multiCIDRRangeAllocator) runNodeWorker(ctx context.Context) {
	for r.processNextNodeWorkItem(ctx) {
	}
}

// processNextWorkItem will read a single work item off the cidrQueue and
// attempt to process it, by calling the syncHandler.
func (r *multiCIDRRangeAllocator) processNextNodeWorkItem(ctx context.Context) bool {
	key, shutdown := r.nodeQueue.Get()
	if shutdown {
		return false
	}

	// We wrap this block in a func so we can defer c.cidrQueue.Done.
	err := func(logger klog.Logger, key string) error {
		// We call Done here so the workNodeQueue knows we have finished
		// processing this item. We also must remember to call Forget if we
		// do not want this work item being re-queued. For example, we do
		// not call Forget if a transient error occurs, instead the item is
		// put back on the nodeQueue and attempted again after a back-off
		// period.
		defer r.nodeQueue.Done(key)
		// We expect strings to come off the workNodeQueue. These are of the
		// form namespace/name. We do this as the delayed nature of the
		// workNodeQueue means the items in the informer cache may actually be
		// more up to date that when the item was initially put onto the
		// workNodeQueue.
		// Run the syncHandler, passing it the namespace/name string of the
		// Foo resource to be synced.
		if err := r.syncNode(logger, key); err != nil {
			// Put the item back on the cidrQueue to handle any transient errors.
			r.nodeQueue.AddRateLimited(key)
			return fmt.Errorf("error syncing '%s': %s, requeuing", key, err.Error())
		}
		// Finally, if no error occurs we Forget this item so it does not
		// get nodeQueue again until another change happens.
		r.nodeQueue.Forget(key)
		logger.Info("Successfully synced node", "key", key)
		return nil
	}(klog.FromContext(ctx), key)
	if err != nil {
		utilruntime.HandleError(err)
		return true
	}

	return true
}

func (r *multiCIDRRangeAllocator) syncNode(logger klog.Logger, key string) error {
	startTime := time.Now()
	defer func() {
		logger.V(4).Info("Finished syncing Node request", "node", key, "elapsed", time.Since(startTime))
	}()

	node, err := r.nodeLister.Get(key)
	if apierrors.IsNotFound(err) {
		logger.V(3).Info("node has been deleted", "node", key)
		return nil
	}
	if err != nil {
		return err
	}
	// Check the DeletionTimestamp to determine if object is under deletion.
	if !node.DeletionTimestamp.IsZero() {
		logger.V(3).Info("node is being deleted", "node", key)
		return r.ReleaseCIDR(logger, node)
	}
	return r.AllocateOrOccupyCIDR(logger, node)
}

// needToAddFinalizer checks if a finalizer should be added to the object.
func needToAddFinalizer(obj metav1.Object, finalizer string) bool {
	return obj.GetDeletionTimestamp() == nil && !slices.Contains(obj.GetFinalizers(), finalizer)
}

func (r *multiCIDRRangeAllocator) syncClusterCIDR(ctx context.Context, key string) error {
	startTime := time.Now()
	logger := klog.FromContext(ctx)
	defer func() {
		logger.V(4).Info("Finished syncing clusterCIDR request", "key", key, "latency", time.Since(startTime))
	}()

	clusterCIDR, err := r.clusterCIDRLister.Get(key)
	if apierrors.IsNotFound(err) {
		logger.V(3).Info("clusterCIDR has been deleted", "key", key)
		return nil
	}

	if err != nil {
		return err
	}

	// Check the DeletionTimestamp to determine if object is under deletion.
	if !clusterCIDR.DeletionTimestamp.IsZero() {
		return r.reconcileDelete(ctx, clusterCIDR)
	}
	return r.reconcileCreate(ctx, clusterCIDR)
}

// occupyCIDRs marks node.PodCIDRs[...] as used in allocator's tracked cidrSet.
// Requires the caller to hold r.lock.
func (r *multiCIDRRangeAllocator) occupyCIDRs(logger klog.Logger, node *corev1.Node, cidrMap map[string]*clusterCIDREntry) error {
	if len(node.Spec.PodCIDRs) == 0 {
		return nil
	}

	podCIDRs := make([]*net.IPNet, 0, len(node.Spec.PodCIDRs))
	for _, cidr := range node.Spec.PodCIDRs {
		_, podCIDR, err := netutil.ParseCIDRSloppy(cidr)
		if err != nil {
			return fmt.Errorf("failed to parse CIDR %s on Node %v: %w", cidr, node.Name, err)
		}
		podCIDRs = append(podCIDRs, podCIDR)
	}

	// A node that is already associated with a ClusterCIDR keeps it, whatever
	// the node labels, the ClusterCIDRs and their ranking are now. Looking for
	// the first candidate again would associate the node with a second
	// ClusterCIDR after its labels changed or a ClusterCIDR ranking higher for
	// it was created, and that one would count the node and its CIDRs.
	if clusterCIDR := associatedClusterCIDR(node.Name, podCIDRs, cidrMap); clusterCIDR != nil {
		for _, podCIDR := range podCIDRs {
			// The CIDRs are already occupied, unless the association is left over
			// from a deleted node with the same name; occupying is idempotent.
			if err := r.Occupy(clusterCIDR, podCIDR); err != nil {
				return fmt.Errorf("failed to occupy cidr %v in clusterCIDR %q associated with node %q: %w", podCIDR, clusterCIDR.Name, node.Name, err)
			}
		}
		return nil
	}

	// The candidates are first the ClusterCIDRs that apply to the node, then the
	// others. Include terminating ClusterCIDRs: the node already uses these
	// CIDRs, and the ClusterCIDR holding them must keep the node associated, so
	// that it is not deleted while the node exists.
	//
	// Node selectors decide where new CIDRs come from, not where existing ones
	// are. CIDRs allocated before the node labels changed, or before an upgrade
	// changed which nodes a node selector selects, can be in a ClusterCIDR that
	// doesn't select the node anymore. Left untracked, that ClusterCIDR could
	// hand them to another node, and be deleted while the node uses them.
	candidates := r.orderedMatchingClusterCIDRs(node, false, cidrMap)
	selecting := len(candidates)
	candidates = append(candidates, nonMatchingClusterCIDRs(node, cidrMap)...)

	// Occupy the CIDRs in the first candidate that holds them whole. If none
	// does, e.g. for CIDRs from another IPAM controller, occupy them in the first
	// candidate that can: reserving them in part still keeps that part from
	// other nodes.
	for _, whole := range []bool{true, false} {
		for i, clusterCIDR := range candidates {
			if whole && !holdsWhole(clusterCIDR, podCIDRs) {
				continue
			}
			if !r.occupyNodeCIDRs(logger, node, clusterCIDR, podCIDRs) {
				continue
			}

			if i >= selecting {
				logger.Info("Node Pod CIDRs are in a ClusterCIDR that doesn't select the node, keeping them there",
					"node", klog.KObj(node), "podCIDRs", node.Spec.PodCIDRs, "clusterCIDR", clusterCIDR.Name)
				r.recordWarning(node, "ClusterCIDRNotSelectingNode",
					"Pod CIDRs %v are in ClusterCIDR %s, whose node selector doesn't select the node",
					node.Spec.PodCIDRs, clusterCIDR.Name)
			}
			if !whole {
				logger.Info("No ClusterCIDR holds the node Pod CIDRs whole, keeping them in one that overlaps them",
					"node", klog.KObj(node), "podCIDRs", node.Spec.PodCIDRs, "clusterCIDR", clusterCIDR.Name)
				r.recordWarning(node, "ClusterCIDRNotHoldingPodCIDRs",
					"Pod CIDRs %v are in ClusterCIDR %s, whose range doesn't contain them or whose per-node blocks are larger: "+
						"they may be reserved only in part, and another node can get an overlapping Pod CIDR",
					node.Spec.PodCIDRs, clusterCIDR.Name)
			}
			return nil
		}
	}

	// There can be clusters with nodes that were handled by a different IPAM controller, in order to allow
	// migrations to the new IPAM controller users can create a ClusterCIDR matching their values, but they may
	// not want to do that because they just want to get rid of that specific range. In the other hand, users
	// may not be aware of this problem and they may want to add a new CIDR, so letting the reconcile loop
	// fail and retry a couple of time can provide information to these users.
	// https://github.com/kubernetes-sigs/node-ipam-controller/issues/27
	return fmt.Errorf("could not occupy cidrs: %v, no ClusterCIDR can hold them (%d tried)", node.Spec.PodCIDRs, len(candidates))
}

// occupyNodeCIDRs occupies the node's Pod CIDRs in the ClusterCIDR and
// associates the node with it, if the ClusterCIDR can hold all of them. It
// returns whether it did.
func (r *multiCIDRRangeAllocator) occupyNodeCIDRs(logger klog.Logger, node *corev1.Node, clusterCIDR *cidrset.ClusterCIDR, podCIDRs []*net.IPNet) bool {
	// Check every Pod CIDR before occupying any: a CIDR occupied before a later
	// one fails would stay allocated in a ClusterCIDR that doesn't have the node
	// associated, and nothing would release it.
	if !canOccupy(clusterCIDR, podCIDRs) {
		logger.V(3).Info("ClusterCIDR can't hold every node CIDR, trying next range",
			"clusterCIDR", clusterCIDR.Name, "podCIDRs", node.Spec.PodCIDRs)
		return false
	}

	for _, podCIDR := range podCIDRs {
		logger.Info("occupy CIDR for node", "CIDR", podCIDR, "node", klog.KObj(node), "clusterCIDR", clusterCIDR.Name)

		if err := r.Occupy(clusterCIDR, podCIDR); err != nil {
			logger.V(3).Info("Could not occupy cidr, trying next range", "podCIDRs", node.Spec.PodCIDRs, "err", err)
			return false
		}
	}

	clusterCIDR.AssociatedNodes[node.Name] = true
	return true
}

// recordWarning records a Warning event on the object, or keeps it until Run started
// sending events. Requires the caller to hold r.lock.
func (r *multiCIDRRangeAllocator) recordWarning(obj runtime.Object, reason, messageFmt string, args ...any) {
	record := func() { r.recorder.Eventf(obj, corev1.EventTypeWarning, reason, messageFmt, args...) }
	if !r.eventsStarted {
		r.pendingEvents = append(r.pendingEvents, record)
		return
	}
	record()
}

// startEvents records the events kept by recordWarning, and makes it record the
// later ones at once. Run calls it once the event sink has started.
func (r *multiCIDRRangeAllocator) startEvents() {
	r.lock.Lock()
	defer r.lock.Unlock()

	r.eventsStarted = true
	for _, record := range r.pendingEvents {
		record()
	}
	r.pendingEvents = nil
}

// associatedClusterCIDR returns a ClusterCIDR that has the node associated and
// whose ranges hold all of its Pod CIDRs, or nil if there is none. A node is
// associated with a ClusterCIDR only after its Pod CIDRs were occupied in it or
// allocated from it, and spec.podCIDRs is immutable once set, so the
// association names where the CIDRs are. The range check leaves out an
// association left over from a deleted node with the same name whose Pod CIDRs
// were elsewhere. If several ClusterCIDRs qualify, any of them will do.
func associatedClusterCIDR(nodeName string, podCIDRs []*net.IPNet, cidrMap map[string]*clusterCIDREntry) *cidrset.ClusterCIDR {
	for _, entry := range cidrMap {
		if entry.clusterCIDR.AssociatedNodes[nodeName] && canOccupy(entry.clusterCIDR, podCIDRs) {
			return entry.clusterCIDR
		}
	}
	return nil
}

// canOccupy returns whether the ClusterCIDR has a CIDRSet for the IP family of
// every CIDR, and every CIDR overlaps the range of that CIDRSet, the condition
// under which MultiCIDRSet.Occupy accepts it.
func canOccupy(clusterCIDR *cidrset.ClusterCIDR, cidrs []*net.IPNet) bool {
	for _, cidr := range cidrs {
		cidrSet, err := associatedCIDRSet(clusterCIDR, cidr)
		if err != nil || cidrSet == nil {
			return false
		}
		// CIDRs either nest or are disjoint, so they overlap if one contains the
		// other's first address.
		if !cidrSet.ClusterCIDR.Contains(cidr.IP) && !cidr.Contains(cidrSet.ClusterCIDR.IP) {
			return false
		}
	}
	return true
}

// holdsWhole returns whether, for every CIDR, the ClusterCIDR has a CIDRSet of
// its IP family whose range contains the CIDR and whose per-node blocks are no
// larger than it. MultiCIDRSet.Occupy accepts any CIDR that overlaps the range,
// and reserves the wrong amount for the others.
func holdsWhole(clusterCIDR *cidrset.ClusterCIDR, cidrs []*net.IPNet) bool {
	for _, cidr := range cidrs {
		cidrSet, err := associatedCIDRSet(clusterCIDR, cidr)
		if err != nil || cidrSet == nil {
			return false
		}
		maskSize, _ := cidr.Mask.Size()
		rangeMaskSize, _ := cidrSet.ClusterCIDR.Mask.Size()
		// A range smaller than the CIDR, e.g. 10.0.0.0/25 for 10.0.0.0/24: only
		// the range is reserved, and the rest of the CIDR can go to another node.
		if rangeMaskSize > maskSize || !cidrSet.ClusterCIDR.Contains(cidr.IP) {
			return false
		}
		// A per-node block larger than the CIDR, e.g. 10.0.0.0/23 for
		// 10.0.0.0/24: the block is shared with the other CIDRs in it, e.g.
		// 10.0.1.0/24, so ReleaseCIDR has to occupy the other CIDRs again.
		if cidrSet.NodeMaskSize < maskSize {
			return false
		}
	}
	return true
}

// associatedCIDRSet returns the CIDRSet, based on the ip family of the CIDR.
// The CIDRSet is nil if the ClusterCIDR has none for that family.
func associatedCIDRSet(clusterCIDR *cidrset.ClusterCIDR, cidr *net.IPNet) (*cidrset.MultiCIDRSet, error) {
	switch {
	case netutil.IsIPv4CIDR(cidr):
		return clusterCIDR.IPv4CIDRSet, nil
	case netutil.IsIPv6CIDR(cidr):
		return clusterCIDR.IPv6CIDRSet, nil
	default:
		return nil, fmt.Errorf("invalid cidr: %v", cidr)
	}
}

// Occupy marks the CIDR as occupied in the allocatedCIDRMap of the cidrSet.
func (r *multiCIDRRangeAllocator) Occupy(clusterCIDR *cidrset.ClusterCIDR, cidr *net.IPNet) error {
	currCIDRSet, err := associatedCIDRSet(clusterCIDR, cidr)
	if err != nil {
		return err
	}
	if currCIDRSet == nil {
		return fmt.Errorf("clusterCIDR %q has no CIDR of the IP family of %v", clusterCIDR.Name, cidr)
	}

	if err := currCIDRSet.Occupy(cidr); err != nil {
		return fmt.Errorf("unable to occupy cidr %v in cidrSet: %w", cidr, err)
	}

	return nil
}

// Release marks the CIDR as free in the cidrSet used bitmap,
// Also removes the CIDR from the allocatedCIDRSet.
func (r *multiCIDRRangeAllocator) Release(logger klog.Logger, clusterCIDR *cidrset.ClusterCIDR, cidr *net.IPNet) error {
	currCIDRSet, err := associatedCIDRSet(clusterCIDR, cidr)
	if err != nil {
		return err
	}
	if currCIDRSet == nil {
		return fmt.Errorf("clusterCIDR %q has no CIDR of the IP family of %v", clusterCIDR.Name, cidr)
	}

	if err := currCIDRSet.Release(cidr); err != nil {
		logger.Info("Unable to release cidr in cidrSet", "CIDR", cidr)
		return err
	}

	return nil
}

// AllocateOrOccupyCIDR allocates a CIDR to the node if the node doesn't have a
// CIDR already allocated, occupies the CIDR and marks as used if the node
// already has a PodCIDR assigned.
// WARNING: If you're adding any return calls or defer any more work from this
// function you have to make sure to update nodesInProcessing properly with the
// disposition of the node when the work is done.
func (r *multiCIDRRangeAllocator) AllocateOrOccupyCIDR(logger klog.Logger, node *corev1.Node) error {
	r.lock.Lock()
	defer r.lock.Unlock()

	if node == nil {
		return nil
	}

	// The node may have been deleted, and released by handleNodeDelete, since the
	// caller read it. The informer removes a node from its store before it calls
	// the delete handler, so reading the node again under the lock tells.
	current, err := r.nodeLister.Get(node.Name)
	if apierrors.IsNotFound(err) {
		logger.V(3).Info("node has been deleted", "node", klog.KObj(node))
		return nil
	}
	if err != nil {
		return err
	}
	node = current

	if len(node.Spec.PodCIDRs) > 0 {
		return r.occupyCIDRs(logger, node, r.cidrMap)
	}

	cidrs, clusterCIDR, err := r.prioritizedCIDRs(logger, node, r.cidrMap)
	if err != nil {
		r.recordWarning(node, "CIDRNotAvailable", "Cannot allocate a Pod CIDR: %v", err)
		return fmt.Errorf("failed to get cidrs for node %s: %w", node.Name, err)
	}

	if len(cidrs) == 0 {
		err := fmt.Errorf("ClusterCIDR %s has no IPv4 or IPv6 range", clusterCIDR.Name)
		r.recordWarning(node, "CIDRNotAvailable", "Cannot allocate a Pod CIDR: %v", err)
		return fmt.Errorf("failed to get cidrs for node %s: %w", node.Name, err)
	}

	// allocate and queue the assignment.
	allocated := multiCIDRNodeReservedCIDRs{
		nodeReservedCIDRs: nodeReservedCIDRs{
			nodeName:       node.Name,
			allocatedCIDRs: cidrs,
		},
		clusterCIDR: clusterCIDR,
	}

	return r.updateCIDRsAllocation(logger, allocated)
}

// ReleaseCIDR marks node.podCIDRs[...] as unused in every ClusterCIDR the node
// is associated with. Per-node blocks shared with other associated nodes stay
// reserved.
func (r *multiCIDRRangeAllocator) ReleaseCIDR(logger klog.Logger, node *corev1.Node) error {
	r.lock.Lock()
	defer r.lock.Unlock()

	if node == nil || len(node.Spec.PodCIDRs) == 0 {
		return nil
	}

	podCIDRs := make([]*net.IPNet, 0, len(node.Spec.PodCIDRs))
	for _, cidr := range node.Spec.PodCIDRs {
		_, podCIDR, err := netutil.ParseCIDRSloppy(cidr)
		if err != nil {
			return fmt.Errorf("failed to parse CIDR %q on Node %q: %w", cidr, node.Name, err)
		}
		podCIDRs = append(podCIDRs, podCIDR)
	}

	// Look the ClusterCIDRs up by association, not by node selector and rank:
	// the node labels, the ClusterCIDRs and their ranking may have changed
	// since the node CIDRs were occupied, and a node synced after such a change
	// may be associated with more than one ClusterCIDR.
	var errs []error
	associated := false
	for _, entry := range r.cidrMap {
		clusterCIDR := entry.clusterCIDR
		if !clusterCIDR.AssociatedNodes[node.Name] {
			continue
		}
		associated = true

		for _, podCIDR := range podCIDRs {
			logger.Info("release CIDR for node", "CIDR", podCIDR, "node", klog.KObj(node), "clusterCIDR", clusterCIDR.Name)
			if err := r.Release(logger, clusterCIDR, podCIDR); err != nil {
				errs = append(errs, fmt.Errorf("failed to release cidr %q from clusterCIDR %q for node %q: %w", podCIDR, clusterCIDR.Name, node.Name, err))
			}
		}

		// Remove the association even if a release failed, so that the
		// ClusterCIDR can be deleted.
		delete(clusterCIDR.AssociatedNodes, node.Name)

		// Released per-node blocks can be shared with other nodes: occupy theirs again.
		if !holdsWhole(clusterCIDR, podCIDRs) {
			r.occupySharedBlocks(logger, clusterCIDR, podCIDRs)
		}

		// A terminating ClusterCIDR is deleted once its last node is released. Sync
		// it now, rather than on its next retry, which backs off up to 1000s.
		if clusterCIDR.Terminating && len(clusterCIDR.AssociatedNodes) == 0 {
			r.cidrQueue.Add(clusterCIDR.Name)
		}
	}

	if !associated {
		return fmt.Errorf("no clusterCIDR found associated with node: %s", node.Name)
	}
	return errors.Join(errs...)
}

// occupySharedBlocks occupies the Pod CIDRs of the associated nodes that are in
// a per-node block released with released.
func (r *multiCIDRRangeAllocator) occupySharedBlocks(logger klog.Logger, clusterCIDR *cidrset.ClusterCIDR, released []*net.IPNet) {
	for name := range clusterCIDR.AssociatedNodes {
		node, err := r.nodeLister.Get(name)
		if apierrors.IsNotFound(err) {
			continue
		}
		var cidrs []*net.IPNet
		if err == nil {
			cidrs, err = netutil.ParseCIDRs(node.Spec.PodCIDRs)
		}
		if err != nil {
			logger.Error(err, "Unable to reserve the pod CIDRs of node again", "node", klog.KRef("", name))
			continue
		}

		for _, cidr := range cidrs {
			if !sharesBlock(clusterCIDR, cidr, released) {
				continue
			}
			if err := r.Occupy(clusterCIDR, cidr); err != nil {
				logger.Error(err, "Unable to reserve the pod CIDR of node again", "node", klog.KRef("", name), "CIDR", cidr)
			}
		}
	}
}

// sharesBlock tells whether cidr is in a per-node block of one of the released CIDRs.
func sharesBlock(clusterCIDR *cidrset.ClusterCIDR, cidr *net.IPNet, released []*net.IPNet) bool {
	for _, other := range released {
		cidrSet, err := associatedCIDRSet(clusterCIDR, other)
		if err != nil || cidrSet == nil {
			continue
		}
		maskSize, bits := other.Mask.Size()
		mask := net.CIDRMask(min(maskSize, cidrSet.NodeMaskSize), bits)
		blocks := &net.IPNet{IP: other.IP.Mask(mask), Mask: mask}
		if blocks.Contains(cidr.IP) || cidr.Contains(blocks.IP) {
			return true
		}
	}
	return false
}

// Marks all CIDRs with subNetMaskSize that belongs to serviceCIDR as used across all cidrs
// so that they won't be assignable.
// filterOutServiceRange requires the caller to hold r.lock.
func (r *multiCIDRRangeAllocator) filterOutServiceRange(logger klog.Logger, serviceCIDR *net.IPNet, cidrMap map[string]*clusterCIDREntry) {
	// Checks if service CIDR has a nonempty intersection with cluster
	// CIDR. It is the case if either clusterCIDR contains serviceCIDR with
	// clusterCIDR's Mask applied (this means that clusterCIDR contains
	// serviceCIDR) or vice versa (which means that serviceCIDR contains
	// clusterCIDR).
	for _, entry := range cidrMap {
		if err := r.occupyServiceCIDR(entry.clusterCIDR, serviceCIDR); err != nil {
			logger.Error(err, "Unable to occupy service CIDR")
		}
	}
}

func (r *multiCIDRRangeAllocator) occupyServiceCIDR(clusterCIDR *cidrset.ClusterCIDR, serviceCIDR *net.IPNet) error {
	cidrSet, err := associatedCIDRSet(clusterCIDR, serviceCIDR)
	if err != nil {
		return err
	}

	cidr := cidrSet.ClusterCIDR

	// No need to occupy as Service CIDR doesn't intersect with the current ClusterCIDR.
	if !cidr.Contains(serviceCIDR.IP.Mask(cidr.Mask)) && !serviceCIDR.Contains(cidr.IP.Mask(serviceCIDR.Mask)) {
		return nil
	}

	if err := r.Occupy(clusterCIDR, serviceCIDR); err != nil {
		return fmt.Errorf("error filtering out service cidr %v from cluster cidr %v: %w", cidr, serviceCIDR, err)
	}

	return nil
}

// updateCIDRsAllocation assigns CIDR to Node and sends an update to the API server.
func (r *multiCIDRRangeAllocator) updateCIDRsAllocation(logger klog.Logger, data multiCIDRNodeReservedCIDRs) error {
	cidrsString := ipnetToStringList(data.allocatedCIDRs)
	node, err := r.nodeLister.Get(data.nodeName)
	if err != nil {
		logger.Error(err, "Failed while getting node for updating Node.Spec.PodCIDRs", "node", klog.KRef("", data.nodeName))
		// Release the reserved CIDRs on any error: nothing refers to them yet,
		// and the next sync reserves new ones if the node still exists.
		for _, cidr := range data.allocatedCIDRs {
			if err := r.Release(logger, data.clusterCIDR, cidr); err != nil {
				return fmt.Errorf("failed to release cidr %q from clusterCIDR %q for node: %q: %w", cidr, data.clusterCIDR.Name, data.nodeName, err)
			}
		}
		return err
	}

	// if cidr list matches the proposed,
	// then we possibly updated this node
	// and just failed to ack the success.
	if len(node.Spec.PodCIDRs) == len(data.allocatedCIDRs) {
		match := true
		for idx, cidr := range cidrsString {
			if node.Spec.PodCIDRs[idx] != cidr {
				match = false
				break
			}
		}
		if match {
			logger.V(4).Info("Node already has allocated CIDR. It matches the proposed one.", "node", klog.KObj(node), "CIDRs", data.allocatedCIDRs)
			return nil
		}
	}

	// node has cidrs allocated, release the reserved.
	if len(node.Spec.PodCIDRs) != 0 {
		logger.Error(nil, "Node already has a CIDR allocated. Releasing the new one", "node", klog.KObj(node), "podCIDRs", node.Spec.PodCIDRs)
		for _, cidr := range data.allocatedCIDRs {
			if err := r.Release(logger, data.clusterCIDR, cidr); err != nil {
				return fmt.Errorf("failed to release cidr %s from clusterCIDR %s for node: %s: %w", cidr, data.clusterCIDR.Name, node.Name, err)
			}
		}
		return nil
	}

	// If we reached here, it means that the node has no CIDR currently assigned. So we set it.
	for i := 0; i < cidrUpdateRetries; i++ {
		if err = nodeutil.PatchNodeCIDRs(context.Background(), r.client, types.NodeName(node.Name), cidrsString); err == nil {
			data.clusterCIDR.AssociatedNodes[node.Name] = true
			logger.Info("Set node PodCIDR", "node", klog.KObj(node), "podCIDR", cidrsString)
			return nil
		}
	}

	// failed release back to the pool.
	logger.Error(err, "Failed to update node PodCIDR after attempts", "node", klog.KObj(node), "podCIDR", cidrsString, "retries", cidrUpdateRetries)
	controllerutil.RecordNodeStatusChange(logger, r.recorder, node, "CIDRAssignmentFailed")
	// We accept the fact that we may leak CIDRs here. This is safer than releasing
	// them in case when we don't know if request went through.
	// NodeController restart will return all falsely allocated CIDRs to the pool.
	if !apierrors.IsServerTimeout(err) {
		logger.Error(err, "CIDR assignment for node failed. Releasing allocated CIDR", "node", klog.KObj(node))
		for _, cidr := range data.allocatedCIDRs {
			if err := r.Release(logger, data.clusterCIDR, cidr); err != nil {
				return fmt.Errorf("failed to release cidr %q from clusterCIDR %q for node: %q: %w", cidr, data.clusterCIDR.Name, node.Name, err)
			}
		}
	}

	return err
}

type candidateCIDR struct {
	cidrSet   *cidrset.MultiCIDRSet
	cidr      *net.IPNet
	evaluated int
}

// prioritizedCIDRs requires the caller to hold r.lock.
// prioritizedCIDRs returns a list of CIDRs to be allocated to the node.
// Returns 1 CIDR  if single stack.
// Returns 2 CIDRs , 1 from each ip family if dual stack.
func (r *multiCIDRRangeAllocator) prioritizedCIDRs(
	logger klog.Logger, node *corev1.Node, cidrMap map[string]*clusterCIDREntry,
) ([]*net.IPNet, *cidrset.ClusterCIDR, error) {
	clusterCIDRList := r.orderedMatchingClusterCIDRs(node, true, cidrMap)
	if len(clusterCIDRList) == 0 {
		return nil, nil, r.noPodCIDRError(node, cidrMap,
			errors.New("no ClusterCIDR that hands out Pod CIDRs selects the node"))
	}

	var clusterCIDRErrs []error
	for _, clusterCIDR := range clusterCIDRList {
		candidates := make([]candidateCIDR, 0, 2)
		var full bool
		if clusterCIDR.IPv4CIDRSet != nil {
			cidr, evaluated, err := r.nextCandidateCIDR(logger, clusterCIDR.IPv4CIDRSet, cidrMap)
			if err != nil {
				logger.V(3).Info("Unable to allocate IPv4 CIDR, trying next range", "err", err)
				clusterCIDRErrs = append(clusterCIDRErrs, fmt.Errorf("ClusterCIDR %s: %w", clusterCIDR.Name, err))
				full = true
			}
			candidates = append(candidates, candidateCIDR{
				cidrSet:   clusterCIDR.IPv4CIDRSet,
				cidr:      cidr,
				evaluated: evaluated,
			})
		}

		if clusterCIDR.IPv6CIDRSet != nil {
			cidr, evaluated, err := r.nextCandidateCIDR(logger, clusterCIDR.IPv6CIDRSet, cidrMap)
			if err != nil {
				logger.V(3).Info("Unable to allocate IPv6 CIDR, trying next range", "err", err)
				clusterCIDRErrs = append(clusterCIDRErrs, fmt.Errorf("ClusterCIDR %s: %w", clusterCIDR.Name, err))
				full = true
			}
			candidates = append(candidates, candidateCIDR{
				cidrSet:   clusterCIDR.IPv6CIDRSet,
				cidr:      cidr,
				evaluated: evaluated,
			})
		}

		if full {
			continue
		}

		cidrs := make([]*net.IPNet, 0, len(candidates))
		for _, candidate := range candidates {
			// Mark the CIDR as occupied only after all configured families have a candidate,
			// so a failure in one family does not leak a block reserved in another.
			if err := r.Occupy(clusterCIDR, candidate.cidr); err != nil {
				for _, occupied := range cidrs {
					if releaseErr := r.Release(logger, clusterCIDR, occupied); releaseErr != nil {
						logger.Error(releaseErr, "Failed to release CIDR after occupy failure", "CIDR", occupied)
					}
				}
				return nil, nil, err
			}
			// Increment the evaluated count metric.
			candidate.cidrSet.UpdateEvaluatedCount(candidate.evaluated)
			cidrs = append(cidrs, candidate.cidr)
		}

		return cidrs, clusterCIDR, nil
	}

	return nil, nil, r.noPodCIDRError(node, cidrMap,
		fmt.Errorf("no ClusterCIDR that selects the node and hands out Pod CIDRs has a free Pod CIDR: %w",
			utilerrors.NewAggregate(clusterCIDRErrs)))
}

// noPodCIDRError adds to err the ClusterCIDRs that select the node but hand out
// no Pod CIDRs, because they are terminating.
// noPodCIDRError requires the caller to hold r.lock.
func (r *multiCIDRRangeAllocator) noPodCIDRError(node *corev1.Node, cidrMap map[string]*clusterCIDREntry, err error) error {
	var terminating []string
	for _, clusterCIDR := range r.orderedMatchingClusterCIDRs(node, false, cidrMap) {
		if clusterCIDR.Terminating {
			terminating = append(terminating, clusterCIDR.Name)
		}
	}
	if len(terminating) == 0 {
		return err
	}

	return fmt.Errorf("%w; ClusterCIDRs that select the node but hand out no Pod CIDRs, "+
		"because they are being deleted or were modified after creation: %s", err, strings.Join(terminating, ", "))
}

// nextCandidateCIDR requires the caller to hold r.lock.
func (r *multiCIDRRangeAllocator) nextCandidateCIDR(
	logger klog.Logger, cidrSet *cidrset.MultiCIDRSet, cidrMap map[string]*clusterCIDREntry,
) (*net.IPNet, int, error) {
	for evaluated := 0; evaluated < cidrSet.MaxCIDRs; evaluated++ {
		candidate, lastEvaluated, err := cidrSet.NextCandidate()
		if err != nil {
			return nil, 0, err
		}

		evaluated += lastEvaluated

		if r.cidrInAllocatedList(logger, candidate, cidrMap) {
			continue
		}

		// Deep Check.
		if r.cidrOverlapWithAllocatedList(logger, candidate, cidrMap) {
			continue
		}

		return candidate, evaluated, nil
	}
	return nil, 0, &cidrset.CIDRRangeNoCIDRsRemainingErr{
		CIDR: cidrSet.Label,
	}
}

// cidrInAllocatedList requires the caller to hold r.lock.
func (r *multiCIDRRangeAllocator) cidrInAllocatedList(logger klog.Logger, cidr *net.IPNet, cidrMap map[string]*clusterCIDREntry) bool {
	for _, entry := range cidrMap {
		cidrSet, err := associatedCIDRSet(entry.clusterCIDR, cidr)
		if err != nil {
			logger.Error(err, "failed to associate CIDR set")
			continue
		}

		if cidrSet != nil && cidrSet.CIDRAllocated(cidr) {
			return true
		}
	}

	return false
}

// cidrOverlapWithAllocatedList requires the caller to hold r.lock.
func (r *multiCIDRRangeAllocator) cidrOverlapWithAllocatedList(logger klog.Logger, cidr *net.IPNet, cidrMap map[string]*clusterCIDREntry) bool {
	for _, entry := range cidrMap {
		cidrSet, err := associatedCIDRSet(entry.clusterCIDR, cidr)
		if err != nil {
			logger.Error(err, "failed to associate CIDR set")
			continue
		}

		if cidrSet != nil && cidrSet.CIDROverlaps(cidr) {
			return true
		}
	}

	return false
}

// nonMatchingClusterCIDRs returns the ClusterCIDRs whose node selector doesn't
// select the node, terminating ones included, in priority order. Together with
// orderedMatchingClusterCIDRs(node, false, cidrMap), it lists every ClusterCIDR.
func nonMatchingClusterCIDRs(node *corev1.Node, cidrMap map[string]*clusterCIDREntry) []*cidrset.ClusterCIDR {
	pq := make(PriorityQueue, 0)
	for _, entry := range cidrMap {
		// A catch all ClusterCIDR applies to every node.
		if entry.selector == nil {
			continue
		}
		if matches, _ := entry.selector.match(node); matches {
			continue
		}
		heap.Push(&pq, &PriorityQueueItem{clusterCIDR: entry.clusterCIDR})
	}

	clusterCIDRs := make([]*cidrset.ClusterCIDR, 0, pq.Len())
	for pq.Len() > 0 {
		clusterCIDRs = append(clusterCIDRs, heap.Pop(&pq).(*PriorityQueueItem).clusterCIDR)
	}
	return clusterCIDRs
}

// orderedMatchingClusterCIDRs requires the caller to hold r.lock.
// orderedMatchingClusterCIDRs returns a list of all the ClusterCIDRs whose node
// selector matches the node, followed by the catch all ClusterCIDRs, the ones
// without a node selector.
// Both parts of the list are ordered with the following priority, which act as
// tie-breakers.
// P0: ClusterCIDR with higher number of matching requirements has the highest priority.
// P1: ClusterCIDR having cidrSet with fewer allocatable Pod CIDRs has higher priority.
// P2: ClusterCIDR with a PerNodeMaskSize having fewer IPs has higher priority.
// P3: ClusterCIDR with a cidrSet having a smaller IP address value has a higher priority.
// P4: ClusterCIDR with the lower alphanumeric name has a higher priority.
//
// forAllocation leaves out terminating ClusterCIDRs, so that they hand out no new
// CIDRs. Occupying CIDRs a node already has includes terminating ClusterCIDRs.
func (r *multiCIDRRangeAllocator) orderedMatchingClusterCIDRs(node *corev1.Node, forAllocation bool, cidrMap map[string]*clusterCIDREntry) []*cidrset.ClusterCIDR {
	selected := make(PriorityQueue, 0)
	catchAll := make(PriorityQueue, 0)

	for _, entry := range cidrMap {
		if forAllocation && entry.clusterCIDR.Terminating {
			continue
		}

		if entry.selector == nil {
			heap.Push(&catchAll, &PriorityQueueItem{clusterCIDR: entry.clusterCIDR})
			continue
		}

		if selectorMatches, matchCnt := entry.selector.match(node); selectorMatches {
			heap.Push(&selected, &PriorityQueueItem{clusterCIDR: entry.clusterCIDR, matchCount: matchCnt})
		}
	}

	// Remove the ClusterCIDRs from the PriorityQueues, they arrive in priority order.
	matchingCIDRs := make([]*cidrset.ClusterCIDR, 0, selected.Len()+catchAll.Len())
	for _, pq := range []*PriorityQueue{&selected, &catchAll} {
		for pq.Len() > 0 {
			pqItem := heap.Pop(pq).(*PriorityQueueItem)
			matchingCIDRs = append(matchingCIDRs, pqItem.clusterCIDR)
		}
	}
	return matchingCIDRs
}

// Methods for handling ClusterCIDRs.

// createDefaultClusterCIDR creates a default ClusterCIDR if --cluster-cidr has
// been configured. It converts the --cluster-cidr and --per-node-mask-size* flags
// to appropriate ClusterCIDR fields.
func createDefaultClusterCIDR(logger klog.Logger, existingConfigList *v1.ClusterCIDRList,
	allocatorParams CIDRAllocatorParams,
) {
	// Create default ClusterCIDR only if --cluster-cidr has been configured
	if len(allocatorParams.ClusterCIDRs) == 0 {
		return
	}

	for _, clusterCIDR := range existingConfigList.Items {
		if clusterCIDR.Name == defaultClusterCIDRName {
			// Default ClusterCIDR already exists, no further action required.
			logger.V(3).Info("Default ClusterCIDR already exists", "defaultClusterCIDRName", defaultClusterCIDRName)
			return
		}
	}

	// Create a default ClusterCIDR as it is not already created.
	defaultCIDRConfig := &v1.ClusterCIDR{
		TypeMeta: metav1.TypeMeta{
			APIVersion: defaultClusterCIDRAPIVersion,
			Kind:       "ClusterCIDR",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: defaultClusterCIDRName,
		},
		Spec: v1.ClusterCIDRSpec{
			PerNodeHostBits: minPerNodeHostBits,
		},
	}

	ipv4PerNodeHostBits := int32(math.MinInt32)
	ipv6PerNodeHostBits := int32(math.MinInt32)
	isDualstack := len(allocatorParams.ClusterCIDRs) == 2

	for i, cidr := range allocatorParams.ClusterCIDRs {
		if netutil.IsIPv4CIDR(cidr) {
			defaultCIDRConfig.Spec.IPv4 = cidr.String()
			ipv4PerNodeHostBits = ipv4MaxCIDRMask - int32(allocatorParams.NodeCIDRMaskSizes[i])
			if !isDualstack && ipv4PerNodeHostBits > minPerNodeHostBits {
				defaultCIDRConfig.Spec.PerNodeHostBits = ipv4PerNodeHostBits
			}
		} else if netutil.IsIPv6CIDR(cidr) {
			defaultCIDRConfig.Spec.IPv6 = cidr.String()
			ipv6PerNodeHostBits = ipv6MaxCIDRMask - int32(allocatorParams.NodeCIDRMaskSizes[i])
			if !isDualstack && ipv6PerNodeHostBits > minPerNodeHostBits {
				defaultCIDRConfig.Spec.PerNodeHostBits = ipv6PerNodeHostBits
			}
		}
	}

	if isDualstack {
		// In case of dualstack CIDRs, currently the default values for PerNodeMaskSize are
		// 24 for IPv4 (PerNodeHostBits=8) and 64 for IPv6(PerNodeHostBits=64), there is no
		// requirement for the PerNodeHostBits to be equal for IPv4 and IPv6, However with
		// the introduction of ClusterCIDRs, we enforce the requirement for a single
		// PerNodeHostBits field, thus we choose the minimum PerNodeHostBits value, to avoid
		// overflow for IPv4 CIDRs.
		if ipv4PerNodeHostBits >= minPerNodeHostBits && ipv4PerNodeHostBits <= ipv6PerNodeHostBits {
			defaultCIDRConfig.Spec.PerNodeHostBits = ipv4PerNodeHostBits
		} else if ipv6PerNodeHostBits >= minPerNodeHostBits && ipv6PerNodeHostBits <= ipv4MaxCIDRMask {
			defaultCIDRConfig.Spec.PerNodeHostBits = ipv6PerNodeHostBits
		}
	}

	existingConfigList.Items = append(existingConfigList.Items, *defaultCIDRConfig)
}

// reconcileCreate handles create ClusterCIDR events.
func (r *multiCIDRRangeAllocator) reconcileCreate(ctx context.Context, clusterCIDR *v1.ClusterCIDR) error {
	r.lock.Lock()
	defer r.lock.Unlock()

	logger := klog.FromContext(ctx)
	logger.V(3).Info("Reconciling ClusterCIDR", "clusterCIDR", clusterCIDR.Name)
	if err := r.createClusterCIDR(ctx, clusterCIDR, false, r.cidrMap); err != nil {
		logger.Error(err, "failed to reconcile ClusterCIDR", "clusterCIDR", clusterCIDR.Name)
		return err
	}
	return nil
}

// reconcileBootstrap handles creation of existing ClusterCIDRs.
// adds a finalizer if not already present.
func (r *multiCIDRRangeAllocator) reconcileBootstrap(ctx context.Context, clusterCIDR *v1.ClusterCIDR) error {
	r.lock.Lock()
	defer r.lock.Unlock()

	logger := klog.FromContext(ctx)
	// A terminating ClusterCIDR hands out no new CIDRs. Node workers start
	// together with the ClusterCIDR workers, so a ClusterCIDR being deleted must
	// be terminating before reconcileDelete runs for it.
	var terminating bool
	switch {
	case !clusterCIDR.DeletionTimestamp.IsZero():
		// The API server also bumps the generation when it sets the deletion
		// timestamp, so check the deletion first.
		terminating = true
		logger.Info("CIDRs from ClusterCIDR will not be used for allocation as it is being deleted", "clusterCIDR", klog.KObj(clusterCIDR))
	case clusterCIDR.Generation > 1:
		// The spec changed after creation: adding or removing an optional field
		// passes the per-field immutability rules. Spec updates are not applied
		// at runtime, so the CIDRs nodes hold may not match the current spec;
		// hand out no new CIDRs from it.
		terminating = true
		err := fmt.Errorf("CIDRs from ClusterCIDR %s will not be used for allocation as it was modified", clusterCIDR.Name)
		logger.Error(err, "ClusterCIDR Modified")
	default:
		terminating = false
	}

	logger.V(2).Info("Creating ClusterCIDR during bootstrap", "clusterCIDR", clusterCIDR.Name)
	if err := r.createClusterCIDR(ctx, clusterCIDR, terminating, r.cidrMap); err != nil {
		logger.Error(err, "Unable to create ClusterCIDR", "clusterCIDR", clusterCIDR.Name)
		return err
	}

	return nil
}

// createClusterCIDR requires the caller to hold r.lock.
// createClusterCIDR creates and maps the cidrSets in the cidrMap.
func (r *multiCIDRRangeAllocator) createClusterCIDR(ctx context.Context, clusterCIDR *v1.ClusterCIDR, terminating bool, cidrMap map[string]*clusterCIDREntry) error {
	logger := klog.FromContext(ctx)
	selector, err := r.clusterCIDRNodeSelector(clusterCIDR)
	if err != nil {
		// The node selector is immutable, so retrying can't help, and a node
		// selector accepted before node selectors followed the core v1 semantics
		// can be rejected now while nodes use the ClusterCIDR's CIDRs. Map the
		// ClusterCIDR with a node selector that selects no node: it hands out no
		// new CIDRs, the CIDRs its nodes have are still occupied in it, and it
		// is not deleted while nodes use them.
		if _, mapped := cidrMap[clusterCIDR.Name]; !mapped {
			logger.Error(err, "Invalid node selector, the ClusterCIDR selects no node", "clusterCIDR", klog.KObj(clusterCIDR))
			r.recordWarning(clusterCIDR, "InvalidNodeSelector",
				"Invalid node selector, the ClusterCIDR selects no node: %v", err)
		}
		selector = selectsNoNode()
	}

	clusterCIDRSet, err := r.createClusterCIDRSet(clusterCIDR, terminating)
	if err != nil {
		return fmt.Errorf("invalid ClusterCIDR: %w", err)
	}

	if clusterCIDRSet.IPv4CIDRSet == nil && clusterCIDRSet.IPv6CIDRSet == nil {
		return errors.New("invalid ClusterCIDR: must provide IPv4 and/or IPv6 config")
	}

	if err := r.mapClusterCIDRSet(cidrMap, selector, clusterCIDRSet); err != nil {
		return fmt.Errorf("unable to map clusterCIDRSet: %w", err)
	}

	// Make a copy so we don't mutate the shared informer cache.
	updatedClusterCIDR := clusterCIDR.DeepCopy()
	if needToAddFinalizer(clusterCIDR, clusterCIDRFinalizer) {
		updatedClusterCIDR.Finalizers = append(updatedClusterCIDR.Finalizers, clusterCIDRFinalizer)
	}

	if updatedClusterCIDR.ResourceVersion == "" {
		// Create is only used for creating default ClusterCIDR.
		if _, err := r.networkClient.Create(ctx, updatedClusterCIDR, metav1.CreateOptions{}); err != nil {
			logger.V(2).Info("failed to create ClusterCIDR", "clusterCIDR", klog.KObj(clusterCIDR), "err", err)
			return err
		}
	} else if needToAddFinalizer(clusterCIDR, clusterCIDRFinalizer) {
		if err := r.patchClusterCIDRFinalizers(ctx, clusterCIDR, updatedClusterCIDR.Finalizers); err != nil {
			logger.V(2).Info("failed to update ClusterCIDR", "clusterCIDR", clusterCIDR.Name, "err", err)
			return err
		}
	}

	return nil
}

func (r *multiCIDRRangeAllocator) patchClusterCIDRFinalizers(ctx context.Context, clusterCIDR *v1.ClusterCIDR, finalizers []string) error {
	patch, err := json.Marshal(map[string]any{
		"metadata": map[string]any{
			"resourceVersion": clusterCIDR.ResourceVersion,
			"finalizers":      finalizers,
		},
	})
	if err != nil {
		return fmt.Errorf("failed to build the finalizer patch: %w", err)
	}
	if _, err := r.networkClient.Patch(ctx, clusterCIDR.Name, types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
		return err
	}
	return nil
}

// createClusterCIDRSet creates and returns new cidrset.ClusterCIDR based on ClusterCIDR API object.
func (r *multiCIDRRangeAllocator) createClusterCIDRSet(clusterCIDR *v1.ClusterCIDR, terminating bool) (*cidrset.ClusterCIDR, error) {
	clusterCIDRSet := &cidrset.ClusterCIDR{
		Name:            clusterCIDR.Name,
		AssociatedNodes: make(map[string]bool, 0),
		Terminating:     terminating,
	}

	if clusterCIDR.Spec.IPv4 != "" {
		_, ipv4CIDR, err := netutil.ParseCIDRSloppy(clusterCIDR.Spec.IPv4)
		if err != nil {
			return nil, fmt.Errorf("unable to parse provided IPv4 CIDR: %w", err)
		}
		clusterCIDRSet.IPv4CIDRSet, err = cidrset.NewMultiCIDRSet(
			clusterCIDR.Name, ipv4CIDR, int(clusterCIDR.Spec.PerNodeHostBits),
		)
		if err != nil {
			return nil, fmt.Errorf("unable to create IPv4 cidrSet: %w", err)
		}
	}

	if clusterCIDR.Spec.IPv6 != "" {
		_, ipv6CIDR, err := netutil.ParseCIDRSloppy(clusterCIDR.Spec.IPv6)
		if err != nil {
			return nil, fmt.Errorf("unable to parse provided IPv6 CIDR: %w", err)
		}
		clusterCIDRSet.IPv6CIDRSet, err = cidrset.NewMultiCIDRSet(
			clusterCIDR.Name, ipv6CIDR, int(clusterCIDR.Spec.PerNodeHostBits),
		)
		if err != nil {
			return nil, fmt.Errorf("unable to create IPv6 cidrSet: %w", err)
		}
	}

	return clusterCIDRSet, nil
}

// mapClusterCIDRSet maps the ClusterCIDRSet and its node selector in the cidrMap,
// unless a ClusterCIDR with the same name is mapped already.
func (r *multiCIDRRangeAllocator) mapClusterCIDRSet(cidrMap map[string]*clusterCIDREntry, selector *nodeSelector, clusterCIDRSet *cidrset.ClusterCIDR) error {
	if clusterCIDRSet == nil {
		return errors.New("invalid clusterCIDRSet, clusterCIDRSet cannot be nil")
	}

	if _, ok := cidrMap[clusterCIDRSet.Name]; !ok {
		cidrMap[clusterCIDRSet.Name] = &clusterCIDREntry{clusterCIDR: clusterCIDRSet, selector: selector}
	}
	return nil
}

// reconcileDelete releases the assigned ClusterCIDR and removes the finalizer
// if the deletion timestamp is set.
func (r *multiCIDRRangeAllocator) reconcileDelete(ctx context.Context, clusterCIDR *v1.ClusterCIDR) error {
	r.lock.Lock()
	defer r.lock.Unlock()

	logger := klog.FromContext(ctx)
	if slices.Contains(clusterCIDR.GetFinalizers(), clusterCIDRFinalizer) {
		logger.V(2).Info("Releasing ClusterCIDR", "clusterCIDR", clusterCIDR.Name)
		if err := r.deleteClusterCIDR(logger, clusterCIDR, r.cidrMap); err != nil {
			logger.V(2).Info("Error while deleting ClusterCIDR", "err", err)
			return err
		}
		// Remove the finalizer as delete is successful.
		cccCopy := clusterCIDR.DeepCopy()
		cccCopy.Finalizers = slices.DeleteFunc(cccCopy.Finalizers, func(s string) bool {
			return clusterCIDRFinalizer == s
		})

		if err := r.patchClusterCIDRFinalizers(ctx, clusterCIDR, cccCopy.Finalizers); err != nil {
			logger.V(2).Info("Error removing finalizer for ClusterCIDR", "clusterCIDR", clusterCIDR.Name, "err", err)
			return err
		}
		logger.V(2).Info("Removed finalizer for ClusterCIDR", "clusterCIDR", clusterCIDR.Name)
	}
	return nil
}

// deleteClusterCIDR requires the caller to hold r.lock.
// deleteClusterCIDR Deletes and unmaps the ClusterCIDRs from the cidrMap.
func (r *multiCIDRRangeAllocator) deleteClusterCIDR(logger klog.Logger, clusterCIDR *v1.ClusterCIDR, cidrMap map[string]*clusterCIDREntry) error {
	entry, ok := cidrMap[clusterCIDR.Name]
	if !ok {
		logger.V(2).Info("clusterCIDR not found, proceeding with delete", "clusterCIDR", clusterCIDR.Name)
		return nil
	}

	// Mark clusterCIDRSet as terminating.
	entry.clusterCIDR.Terminating = true

	// Allow deletion only if no nodes are associated with the ClusterCIDR.
	if len(entry.clusterCIDR.AssociatedNodes) > 0 {
		return fmt.Errorf("ClusterCIDRSet %s marked as terminating, won't be deleted until all associated nodes are deleted", clusterCIDR.Name)
	}

	delete(cidrMap, clusterCIDR.Name)
	return nil
}

// clusterCIDRNodeSelector returns the parsed node selector of the ClusterCIDR,
// or nil if the ClusterCIDR has a nil or empty node selector, which makes it a
// catch all config.
func (r *multiCIDRRangeAllocator) clusterCIDRNodeSelector(clusterCIDR *v1.ClusterCIDR) (*nodeSelector, error) {
	ns := clusterCIDR.Spec.NodeSelector
	// The ClusterCIDR API makes a nil node selector, and one without terms, as
	// in nodeSelectorTerms: [], select every node, unlike the core v1
	// NodeSelector.
	if ns == nil || len(ns.NodeSelectorTerms) == 0 {
		return nil, nil
	}
	return parseNodeSelector(ns)
}

func listClusterCIDRs(ctx context.Context, networkClient clustercidrclient.ClusterCIDRInterface) (*v1.ClusterCIDRList, error) {
	var clusterCIDRList *v1.ClusterCIDRList
	// We must poll because apiserver might not be up. This error causes
	// controller manager to restart.
	startTimestamp := time.Now()

	// start with 2s, multiply the duration by 1.6 each step, 11 steps = 9.7 minutes
	backoff := wait.Backoff{
		Duration: 2 * time.Second,
		Factor:   1.6,
		Steps:    11,
	}

	logger := klog.FromContext(ctx)
	if pollErr := wait.ExponentialBackoff(backoff, func() (bool, error) {
		var err error
		clusterCIDRList, err = networkClient.List(ctx, metav1.ListOptions{
			FieldSelector: fields.Everything().String(),
			LabelSelector: labels.Everything().String(),
		})
		if err != nil {
			logger.Error(err, "Failed to list all clusterCIDRs")
			return false, nil
		}
		return true, nil
	}); pollErr != nil {
		logger.Error(nil, "Failed to list clusterCIDRs", "latency", time.Since(startTimestamp))
		return nil, fmt.Errorf("failed to list all clusterCIDRs in %v, cannot proceed without updating CIDR map",
			apiserverStartupGracePeriod)
	}
	return clusterCIDRList, nil
}

// ipnetToStringList converts a slice of net.IPNet into a list of CIDR in string format.
func ipnetToStringList(inCIDRs []*net.IPNet) []string {
	outCIDRs := make([]string, len(inCIDRs))
	for idx, inCIDR := range inCIDRs {
		outCIDRs[idx] = inCIDR.String()
	}
	return outCIDRs
}
