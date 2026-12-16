/*
Copyright 2023 The Kubernetes Authors.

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
	"context"
	"net"
	"time"

	v1 "sigs.k8s.io/node-ipam-controller/pkg/apis/clustercidr/v1"
	clustercidrclient "sigs.k8s.io/node-ipam-controller/pkg/client/clientset/versioned/typed/clustercidr/v1"
	clustercidrinformers "sigs.k8s.io/node-ipam-controller/pkg/client/informers/externalversions"
	clustercidrinformersv1 "sigs.k8s.io/node-ipam-controller/pkg/client/informers/externalversions/clustercidr/v1"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	gomegatypes "github.com/onsi/gomega/types"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kubeinformers "k8s.io/client-go/informers"
	informers "k8s.io/client-go/informers/core/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest/komega"
)

const (
	timeout  = 2 * time.Second
	interval = 100 * time.Millisecond
	resync   = 1 * time.Hour
)

var _ = ginkgo.Describe("Pod CIDRs", ginkgo.Ordered, func() {
	ginkgo.BeforeAll(func() {
		ctx, cancel = context.WithTimeout(context.Background(), 42*time.Second)

		gomega.SetDefaultConsistentlyDuration(timeout)
		gomega.SetDefaultConsistentlyPollingInterval(interval)
		gomega.SetDefaultEventuallyTimeout(timeout)
		gomega.SetDefaultEventuallyPollingInterval(interval)

		kubeInformerFactory := kubeinformers.NewSharedInformerFactory(kubeClient, resync)
		sharedInformerFactory := clustercidrinformers.NewSharedInformerFactory(cidrClient, resync)

		ipamController := booststrapMultiCIDRRangeAllocator(
			ctx,
			kubeClient,
			cidrClient.NetworkingV1().ClusterCIDRs(),
			kubeInformerFactory.Core().V1().Nodes(),
			sharedInformerFactory.Networking().V1().ClusterCIDRs(),
		)

		go ipamController.Run(ctx)
		sharedInformerFactory.Start(ctx.Done())
		kubeInformerFactory.Start(ctx.Done())

		ginkgo.DeferCleanup(ginkgo.GinkgoRecover)
		komega.SetClient(k8sClient)
		komega.SetContext(ctx)
	})
	ginkgo.AfterAll(func() { cancel() })

	ginkgo.AfterEach(func() {
		allButBootstrapObjectsSelector := metav1.ListOptions{LabelSelector: "retain!=true"}

		gomega.Expect(
			kubeClient.CoreV1().Nodes().DeleteCollection(ctx, metav1.DeleteOptions{}, allButBootstrapObjectsSelector),
		).To(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			nodes := &corev1.NodeList{}
			g.Expect(komega.List(nodes)()).To(gomega.Succeed())
			// expect one bootstrap node
			g.Expect(nodes.Items).To(gomega.HaveLen(1))
		}).Should(gomega.Succeed())

		gomega.Expect(
			cidrClient.NetworkingV1().ClusterCIDRs().DeleteCollection(ctx, metav1.DeleteOptions{}, allButBootstrapObjectsSelector),
		).To(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			cidrs := &v1.ClusterCIDRList{}
			g.Expect(komega.List(cidrs)()).To(gomega.Succeed())
			// expect one bootstrap cluster CIDR
			g.Expect(cidrs.Items).To(gomega.HaveLen(1))
		}).Should(gomega.Succeed())
	})

	ginkgo.DescribeTable("should allocate Pod CIDRs",
		func(clusterCIDR *v1.ClusterCIDR, node *corev1.Node, expectedPodCIDRs []string) {
			if clusterCIDR != nil {
				ginkgo.By("creating a clusterCIDR")
				_, err := cidrClient.NetworkingV1().ClusterCIDRs().Create(ctx, clusterCIDR, metav1.CreateOptions{})
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
			}

			ginkgo.By("creating a node")
			_, err := kubeClient.CoreV1().Nodes().Create(ctx, node, metav1.CreateOptions{})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Eventually(komega.Object(node)).Should(gomega.WithTransform(func(n *corev1.Node) []string {
				return n.Spec.PodCIDRs
			}, gomega.Equal(expectedPodCIDRs)))
		},
		ginkgo.Entry("Default dualstack Pod CIDRs assigned to a node, node labels matching no ClusterCIDR nodeSelectors",
			nil,
			makeNode("default-node", map[string]string{"label": "unmatched"}),
			[]string{"10.96.0.0/24", "fd00:10:96::/120"},
		),
		ginkgo.Entry("Dualstack Pod CIDRs assigned to a node from a CC created during bootstrap",
			nil,
			makeNode("bootstrap-node", map[string]string{"bootstrap": "true"}),
			[]string{"10.2.1.0/24", "fd00:20:96::100/120"},
		),
		ginkgo.Entry("Single stack IPv4 Pod CIDR assigned to a node",
			makeClusterCIDR("ipv4-cc", "10.0.0.0/16", "", 8, nodeSelectorFromLabels(map[string][]string{"ipv4": {"true"}, "singlestack": {"true"}})),
			makeNode("ipv4-node", map[string]string{"ipv4": "true", "singlestack": "true"}),
			[]string{"10.0.0.0/24"},
		),
		ginkgo.Entry("Single stack IPv6 Pod CIDR assigned to a node",
			makeClusterCIDR("ipv6-cc", "", "fd00:20:100::/112", 8, nodeSelectorFromLabels(map[string][]string{"ipv6": {"true"}})),
			makeNode("ipv6-node", map[string]string{"ipv6": "true"}),
			[]string{"fd00:20:100::/120"},
		),
		ginkgo.Entry("DualStack Pod CIDRs assigned to a node",
			makeClusterCIDR("dualstack-allocate-cc", "192.168.0.0/16", "fd00:30:100::/112", 8, nodeSelectorFromLabels(map[string][]string{"ipv4": {"true"}, "ipv6": {"true"}})),
			makeNode("dualstack-allocate-node", map[string]string{"ipv4": "true", "ipv6": "true"}),
			[]string{"192.168.0.0/24", "fd00:30:100::/120"},
		),
	)

	ginkgo.It("should release Pod CIDR after node is deleted", func() {
		// Create the test ClusterCIDR.
		clusterCIDR := makeClusterCIDR("dualstack-release-cc", "192.168.0.0/23", "fd00:30:100::/119", 8, nodeSelectorFromLabels(map[string][]string{"ipv4": {"true"}, "ipv6": {"true"}}))
		_, err := cidrClient.NetworkingV1().ClusterCIDRs().Create(ctx, clusterCIDR, metav1.CreateOptions{})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		// Create 1st node and validate that Pod CIDRs are correctly assigned.
		node1 := makeNode("dualstack-release-node", map[string]string{"ipv4": "true", "ipv6": "true"})
		expectedPodCIDRs1 := []string{"192.168.0.0/24", "fd00:30:100::/120"}
		_, err = kubeClient.CoreV1().Nodes().Create(ctx, node1, metav1.CreateOptions{})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		gomega.Eventually(komega.Object(node1)).Should(gomega.WithTransform(func(n *corev1.Node) []string {
			return n.Spec.PodCIDRs
		}, gomega.Equal(expectedPodCIDRs1)))

		// Create 2nd node and validate that Pod CIDRs are correctly assigned.
		node2 := makeNode("dualstack-release-node-2", map[string]string{"ipv4": "true", "ipv6": "true"})
		expectedPodCIDRs2 := []string{"192.168.1.0/24", "fd00:30:100::100/120"}
		_, err = kubeClient.CoreV1().Nodes().Create(ctx, node2, metav1.CreateOptions{})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		gomega.Eventually(komega.Object(node2)).Should(gomega.WithTransform(func(n *corev1.Node) []string {
			return n.Spec.PodCIDRs
		}, gomega.Equal(expectedPodCIDRs2)))

		// Delete the 1st node, to validate that the PodCIDRs are released.
		gomega.Expect(kubeClient.CoreV1().Nodes().Delete(ctx, node1.Name, metav1.DeleteOptions{})).To(gomega.Succeed())

		// Sleep for one second to make sure the controller process the new created ClusterCIDR.
		time.Sleep(1 * time.Second)

		// Create 3rd node, validate that it has Pod CIDRs assigned from the released CIDR.
		node3 := makeNode("dualstack-release-node-3", map[string]string{"ipv4": "true", "ipv6": "true"})
		expectedPodCIDRs3 := []string{"192.168.0.0/24", "fd00:30:100::/120"}
		_, err = kubeClient.CoreV1().Nodes().Create(ctx, node3, metav1.CreateOptions{})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		gomega.Eventually(komega.Object(node3)).Should(gomega.WithTransform(func(n *corev1.Node) []string {
			return n.Spec.PodCIDRs
		}, gomega.Equal(expectedPodCIDRs3)))
	})

	ginkgo.It("should fail to update immutable fields", func() {
		// Create the test ClusterCIDR.
		originalClusterCIDR := makeClusterCIDR("validate-immutable", "192.168.0.0/23", "fd00:30:100::/119", 8, nodeSelectorFromLabels(map[string][]string{"ipv4": {"true"}, "ipv6": {"true"}}))
		clusterCIDR, err := cidrClient.NetworkingV1().ClusterCIDRs().Create(ctx, originalClusterCIDR, metav1.CreateOptions{})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		// wait until creation is done and the finalizer is set.
		gomega.Eventually(komega.Object(clusterCIDR)).Should(gomega.WithTransform(func(c *v1.ClusterCIDR) []string {
			return c.GetFinalizers()
		}, gomega.ContainElement(clusterCIDRFinalizer)))

		updated := clusterCIDR.DeepCopy()

		updated.Spec.NodeSelector = nodeSelectorFromLabels(map[string][]string{"ipv4": {"false"}, "ipv6": {"false"}})
		updated.Spec.PerNodeHostBits = int32(9)
		updated.Spec.IPv4 = "10.10.0.0/23"
		updated.Spec.IPv6 = "fd00:30:101::/119"

		_, err = cidrClient.NetworkingV1().ClusterCIDRs().Update(ctx, updated, metav1.UpdateOptions{})

		gomega.Expect(err).Should(gomega.MatchError(gomega.ContainSubstring("NodeSelector cannot be changed.")))
		gomega.Expect(err).Should(gomega.MatchError(gomega.ContainSubstring("PerNodeHostBits cannot be changed.")))
		gomega.Expect(err).Should(gomega.MatchError(gomega.ContainSubstring("IPv4 cannot be changed.")))
		gomega.Expect(err).Should(gomega.MatchError(gomega.ContainSubstring("IPv6 cannot be changed.")))
	})

	ginkgo.It("should fail when provided invalid CIDR(s)", func() {
		originalClusterCIDR := makeClusterCIDR("invalid-cidrs-supplied", "", "", 8, nodeSelectorFromLabels(map[string][]string{"ipv4": {"true"}, "ipv6": {"true"}}))
		_, err := cidrClient.NetworkingV1().ClusterCIDRs().Create(ctx, originalClusterCIDR, metav1.CreateOptions{})
		gomega.Expect(err).Should(gomega.MatchError(gomega.ContainSubstring("A CIDR must be specified for ipv4 or ipv6.")))

		originalClusterCIDR = makeClusterCIDR("invalid-ipv4-cidr-supplied", "256.256.256.256/33", "", 8, nodeSelectorFromLabels(map[string][]string{"ipv4": {"true"}, "ipv6": {"true"}}))
		_, err = cidrClient.NetworkingV1().ClusterCIDRs().Create(ctx, originalClusterCIDR, metav1.CreateOptions{})
		gomega.Expect(err).Should(gomega.MatchError(gomega.ContainSubstring("IPv4 must be a valid IPv4 CIDR.")))

		originalClusterCIDR = makeClusterCIDR("invalid-ipv6-cidr-supplied", "", "::/129", 8, nodeSelectorFromLabels(map[string][]string{"ipv4": {"true"}, "ipv6": {"true"}}))
		_, err = cidrClient.NetworkingV1().ClusterCIDRs().Create(ctx, originalClusterCIDR, metav1.CreateOptions{})
		gomega.Expect(err).Should(gomega.MatchError(gomega.ContainSubstring("IPv6 must be a valid IPv6 CIDR.")))
	})

	ginkgo.It("should delete ClusterCIDR only after associated node is deleted", func() {
		// Create a ClusterCIDR.
		clusterCIDR := makeClusterCIDR("dualstack-cc-del", "192.168.0.0/23", "fd00:30:100::/119", 8, nodeSelectorFromLabels(map[string][]string{"ipv4": {"true"}, "ipv6": {"true"}}))
		_, err := cidrClient.NetworkingV1().ClusterCIDRs().Create(ctx, clusterCIDR, metav1.CreateOptions{})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		// Create a node, which gets pod CIDR from the clusterCIDR created above.
		node := makeNode("dualstack-node", map[string]string{"ipv4": "true", "ipv6": "true"})
		expectedPodCIDRs := []string{"192.168.0.0/24", "fd00:30:100::/120"}
		_, err = kubeClient.CoreV1().Nodes().Create(ctx, node, metav1.CreateOptions{})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		gomega.Eventually(komega.Object(node)).Should(gomega.WithTransform(func(n *corev1.Node) []string {
			return n.Spec.PodCIDRs
		}, gomega.Equal(expectedPodCIDRs)))

		// Delete the ClusterCIDR.
		gomega.Expect(
			cidrClient.NetworkingV1().ClusterCIDRs().Delete(ctx, clusterCIDR.Name, metav1.DeleteOptions{}),
		).To(gomega.Succeed())

		// Make sure that the ClusterCIDR is not deleted, as there is a node associated with it.
		gomega.Consistently(komega.Object(clusterCIDR)).WithTimeout(5 * time.Second).
			Should(gomega.WithTransform(func(obj client.Object) *metav1.Time {
				return obj.GetDeletionTimestamp()
			}, gomega.Not(gomega.BeZero())))

		// Delete the node.
		gomega.Expect(kubeClient.CoreV1().Nodes().Delete(ctx, node.Name, metav1.DeleteOptions{})).To(gomega.Succeed())

		// Poll to make sure that the Node is deleted.
		gomega.Eventually(komega.Get(node)).Should(gomega.WithTransform(apierrors.IsNotFound, gomega.BeTrue()))

		// Poll to make sure that the ClusterCIDR is now deleted, as there is no node associated with it.
		gomega.Eventually(komega.Get(clusterCIDR)).Should(gomega.WithTransform(apierrors.IsNotFound, gomega.BeTrue()))
	})

	ginkgo.It("should not allocate Pod CIDR from a terminating CC", func() {
		// Create a ClusterCIDR which is the best match based on number of matching labels.
		clusterCIDR := makeClusterCIDR("dualstack-cc-del", "192.168.0.0/23", "fd00:30:100::/119", 8, nodeSelectorFromLabels(map[string][]string{"ipv4": {"true"}, "ipv6": {"true"}}))
		_, err := cidrClient.NetworkingV1().ClusterCIDRs().Create(ctx, clusterCIDR, metav1.CreateOptions{})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		// Create a ClusterCIDR which has fewer matching labels than the previous ClusterCIDR.
		clusterCIDR2 := makeClusterCIDR("few-label-match-cc-del", "10.1.0.0/23", "fd12:30:100::/119", 8, nodeSelectorFromLabels(map[string][]string{"ipv4": {"true"}}))
		_, err = cidrClient.NetworkingV1().ClusterCIDRs().Create(ctx, clusterCIDR2, metav1.CreateOptions{})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		// Create a node, which gets pod CIDR from the clusterCIDR created above.
		node := makeNode("dualstack-node", map[string]string{"ipv4": "true", "ipv6": "true"})
		expectedPodCIDRs := []string{"192.168.0.0/24", "fd00:30:100::/120"}
		_, err = kubeClient.CoreV1().Nodes().Create(ctx, node, metav1.CreateOptions{})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		gomega.Eventually(komega.Object(node)).Should(gomega.WithTransform(func(n *corev1.Node) []string {
			return n.Spec.PodCIDRs
		}, gomega.Equal(expectedPodCIDRs)))

		// Delete the ClusterCIDR
		gomega.Expect(
			cidrClient.NetworkingV1().ClusterCIDRs().Delete(ctx, clusterCIDR.Name, metav1.DeleteOptions{}),
		).To(gomega.Succeed())

		// Make sure that the ClusterCIDR is not deleted, as there is a node associated with it.
		gomega.Consistently(komega.Object(clusterCIDR)).WithTimeout(5 * time.Second).
			Should(gomega.WithTransform(func(obj client.Object) *metav1.Time {
				return obj.GetDeletionTimestamp()
			}, gomega.Not(gomega.BeZero())))

		// Create a node, which should get Pod CIDRs from the ClusterCIDR with fewer matching label Count,
		// as the best match ClusterCIDR is marked as terminating.
		node2 := makeNode("dualstack-node-2", map[string]string{"ipv4": "true", "ipv6": "true"})
		expectedPodCIDRs2 := []string{"10.1.0.0/24", "fd12:30:100::/120"}
		_, err = kubeClient.CoreV1().Nodes().Create(ctx, node2, metav1.CreateOptions{})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		gomega.Eventually(komega.Object(node2)).Should(gomega.WithTransform(func(n *corev1.Node) []string {
			return n.Spec.PodCIDRs
		}, gomega.Equal(expectedPodCIDRs2)))
	})

	// createMappedClusterCIDR creates the ClusterCIDR and waits for the controller
	// to use it, which it signals by adding its finalizer.
	createMappedClusterCIDR := func(clusterCIDR *v1.ClusterCIDR) {
		_, err := cidrClient.NetworkingV1().ClusterCIDRs().Create(ctx, clusterCIDR, metav1.CreateOptions{})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Eventually(komega.Object(clusterCIDR)).Should(gomega.WithTransform(func(obj client.Object) []string {
			return obj.GetFinalizers()
		}, gomega.ContainElement(clusterCIDRFinalizer)))
	}

	// expectPodCIDRs creates the node and waits for its Pod CIDRs to match.
	expectPodCIDRs := func(node *corev1.Node, matcher gomegatypes.GomegaMatcher) {
		_, err := kubeClient.CoreV1().Nodes().Create(ctx, node, metav1.CreateOptions{})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Eventually(komega.Object(node)).Should(gomega.WithTransform(func(n *corev1.Node) []string {
			return n.Spec.PodCIDRs
		}, matcher))
	}

	// The ClusterCIDRs of the following specs are tried before a catch all
	// ClusterCIDR, so a node getting Pod CIDRs from the catch all one proves they
	// do not select it. The specs create their own as the default one is deleted
	// after the first spec.
	ginkgo.It("should allocate Pod CIDRs from a ClusterCIDR selecting the node through ORed node selector terms", func() {
		createMappedClusterCIDR(makeClusterCIDR("ored-terms-catch-all-cc", "10.100.0.0/16", "fd00:60:100::/112", 8, nil))
		createMappedClusterCIDR(makeClusterCIDR("ored-terms-cc", "192.168.0.0/23", "fd00:30:100::/119", 8, &corev1.NodeSelector{
			NodeSelectorTerms: []corev1.NodeSelectorTerm{
				{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "zone", Operator: corev1.NodeSelectorOpIn, Values: []string{"a"}}}},
				{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "zone", Operator: corev1.NodeSelectorOpIn, Values: []string{"b"}}}},
			},
		}))

		// The node matches the second term only.
		expectPodCIDRs(makeNode("zone-b-node", map[string]string{"zone": "b"}),
			gomega.Equal([]string{"192.168.0.0/24", "fd00:30:100::/120"}))

		// A node matching no term gets its Pod CIDRs from the catch all ClusterCIDR.
		expectPodCIDRs(makeNode("zone-c-node", map[string]string{"zone": "c"}),
			gomega.Equal([]string{"10.100.0.0/24", "fd00:60:100::/120"}))
	})

	ginkgo.It("should allocate Pod CIDRs from a ClusterCIDR selecting the node by its name", func() {
		createMappedClusterCIDR(makeClusterCIDR("by-name-catch-all-cc", "10.110.0.0/16", "fd00:70:100::/112", 8, nil))
		createMappedClusterCIDR(makeClusterCIDR("by-name-cc", "172.20.0.0/23", "fd00:50:100::/119", 8, &corev1.NodeSelector{
			NodeSelectorTerms: []corev1.NodeSelectorTerm{
				{MatchFields: []corev1.NodeSelectorRequirement{{Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{"by-name-node"}}}},
			},
		}))

		expectPodCIDRs(makeNode("by-name-node", nil),
			gomega.Equal([]string{"172.20.0.0/24", "fd00:50:100::/120"}))

		// A node with another name gets its Pod CIDRs from the catch all ClusterCIDR.
		expectPodCIDRs(makeNode("other-name-node", nil),
			gomega.Equal([]string{"10.110.0.0/24", "fd00:70:100::/120"}))
	})

	// The CRD requires nodeSelectorTerms, so an empty list is the only node
	// selector without terms the API accepts.
	ginkgo.It("should allocate Pod CIDRs from a ClusterCIDR whose node selector has no terms to any node", func() {
		createMappedClusterCIDR(makeClusterCIDR("no-terms-cc", "10.120.0.0/16", "fd00:80:100::/112", 8, &corev1.NodeSelector{
			NodeSelectorTerms: []corev1.NodeSelectorTerm{},
		}))

		expectPodCIDRs(makeNode("no-terms-node", map[string]string{"zone": "a"}),
			gomega.Equal([]string{"10.120.0.0/24", "fd00:80:100::/120"}))
	})

	ginkgo.DescribeTable("Tie Break",
		func(clusterCIDRs []*v1.ClusterCIDR, node *corev1.Node, expectedPodCIDRs []string) {
			for _, clusterCIDR := range clusterCIDRs {
				// Create the test ClusterCIDR
				_, err := cidrClient.NetworkingV1().ClusterCIDRs().Create(ctx, clusterCIDR, metav1.CreateOptions{})
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
			}
			// Sleep for one second to make sure the controller process the new created ClusterCIDR.
			time.Sleep(1 * time.Second)

			// Create a node and validate that Pod CIDRs are correctly assigned.
			_, err := kubeClient.CoreV1().Nodes().Create(ctx, node, metav1.CreateOptions{})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Eventually(komega.Object(node)).Should(gomega.WithTransform(func(n *corev1.Node) []string {
				return n.Spec.PodCIDRs
			}, gomega.Equal(expectedPodCIDRs)))
		},
		ginkgo.Entry("ClusterCIDR with highest matching labels",
			[]*v1.ClusterCIDR{
				makeClusterCIDR("single-label-match-cc", "192.168.0.0/23", "fd00:30:100::/119", 8, nodeSelectorFromLabels(map[string][]string{"match": {"single"}})),
				makeClusterCIDR("double-label-match-cc", "10.0.0.0/23", "fd12:30:200::/119", 8, nodeSelectorFromLabels(map[string][]string{"ipv4": {"true"}, "ipv6": {"true"}})),
			},
			makeNode("dualstack-node", map[string]string{"ipv4": "true", "ipv6": "true", "match": "single"}),
			[]string{"10.0.0.0/24", "fd12:30:200::/120"},
		),
		ginkgo.Entry("ClusterCIDR with fewer allocatable Pod CIDRs",
			[]*v1.ClusterCIDR{
				makeClusterCIDR("single-label-match-cc", "192.168.0.0/23", "fd00:30:100::/119", 8, nodeSelectorFromLabels(map[string][]string{"match": {"single"}})),
				makeClusterCIDR("double-label-match-cc", "10.0.0.0/20", "fd12:30:200::/116", 8, nodeSelectorFromLabels(map[string][]string{"ipv4": {"true"}, "ipv6": {"true"}})),
				makeClusterCIDR("few-alloc-cc", "172.16.0.0/23", "fd34:30:100::/119", 8, nodeSelectorFromLabels(map[string][]string{"ipv4": {"true"}, "ipv6": {"true"}})),
			},
			makeNode("dualstack-node", map[string]string{"ipv4": "true", "ipv6": "true", "match": "single"}),
			[]string{"172.16.0.0/24", "fd34:30:100::/120"},
		),
		ginkgo.Entry("ClusterCIDR with lower perNodeHostBits",
			[]*v1.ClusterCIDR{
				makeClusterCIDR("single-label-match-cc", "192.168.0.0/23", "fd00:30:100::/119", 8, nodeSelectorFromLabels(map[string][]string{"match": {"single"}})),
				makeClusterCIDR("double-label-match-cc", "10.0.0.0/20", "fd12:30:200::/116", 8, nodeSelectorFromLabels(map[string][]string{"ipv4": {"true"}, "ipv6": {"true"}})),
				makeClusterCIDR("few-alloc-cc", "172.16.0.0/23", "fd34:30:100::/119", 8, nodeSelectorFromLabels(map[string][]string{"ipv4": {"true"}, "ipv6": {"true"}})),
				makeClusterCIDR("low-pernodehostbits-cc", "172.31.0.0/24", "fd35:30:100::/120", 7, nodeSelectorFromLabels(map[string][]string{"ipv4": {"true"}, "ipv6": {"true"}})),
			},
			makeNode("dualstack-node", map[string]string{"ipv4": "true", "ipv6": "true", "match": "single"}),
			[]string{"172.31.0.0/25", "fd35:30:100::/121"},
		),
		ginkgo.Entry("ClusterCIDR with smaller IP address",
			[]*v1.ClusterCIDR{
				makeClusterCIDR("single-label-match-cc", "192.168.0.0/23", "fd00:30:100::/119", 8, nodeSelectorFromLabels(map[string][]string{"match": {"single"}})),
				makeClusterCIDR("double-label-match-cc", "10.0.0.0/20", "fd12:30:200::/116", 8, nodeSelectorFromLabels(map[string][]string{"ipv4": {"true"}, "ipv6": {"true"}})),
				makeClusterCIDR("few-alloc-cc", "172.16.0.0/23", "fd34:30:100::/119", 8, nodeSelectorFromLabels(map[string][]string{"ipv4": {"true"}, "ipv6": {"true"}})),
				makeClusterCIDR("low-pernodehostbits-cc", "172.31.0.0/24", "fd35:30:100::/120", 7, nodeSelectorFromLabels(map[string][]string{"ipv4": {"true"}, "ipv6": {"true"}})),
				makeClusterCIDR("low-alpha-cc", "192.169.0.0/24", "fd12:40:100::/120", 7, nodeSelectorFromLabels(map[string][]string{"apv4": {"true"}, "bpv6": {"true"}})),
				makeClusterCIDR("low-ip-cc", "10.1.0.0/24", "fd00:10:100::/120", 7, nodeSelectorFromLabels(map[string][]string{"apv4": {"true"}, "bpv6": {"true"}})),
			},
			makeNode("dualstack-node", map[string]string{"apv4": "true", "bpv6": "true", "ipv4": "true", "ipv6": "true", "match": "single"}),
			[]string{"10.1.0.0/25", "fd00:10:100::/121"},
		),
		ginkgo.Entry("ClusterCIDR with alphanumerically lower name",
			[]*v1.ClusterCIDR{
				makeClusterCIDR("single-label-match-cc", "192.168.0.0/23", "fd00:30:100::/119", 8, nodeSelectorFromLabels(map[string][]string{"match": {"single"}})),
				makeClusterCIDR("double-label-match-cc", "10.0.0.0/20", "fd12:30:200::/116", 8, nodeSelectorFromLabels(map[string][]string{"ipv4": {"true"}, "ipv6": {"true"}})),
				makeClusterCIDR("few-alloc-cc", "172.16.0.0/23", "fd34:30:100::/119", 8, nodeSelectorFromLabels(map[string][]string{"ipv4": {"true"}, "ipv6": {"true"}})),
				makeClusterCIDR("low-pernodehostbits-cc", "172.31.0.0/24", "fd35:30:100::/120", 7, nodeSelectorFromLabels(map[string][]string{"ipv4": {"true"}, "ipv6": {"true"}})),
				makeClusterCIDR("a-low-name-cc", "172.31.0.0/24", "fd36:30:100::/120", 7, nodeSelectorFromLabels(map[string][]string{"apv4": {"true"}, "bpv6": {"true"}})),
			},
			makeNode("dualstack-node", map[string]string{"apv4": "true", "bpv6": "true", "ipv4": "true", "ipv6": "true", "match": "single"}),
			[]string{"172.31.0.0/25", "fd36:30:100::/121"},
		),
	)

	// The per-field rules do not run when an optional field is added or
	// removed, so only the rule on the whole spec rejects those updates.
	const specImmutableMsg = "ClusterCIDR spec is immutable. To change it, create a new ClusterCIDR and delete the old one."
	ginkgo.DescribeTable("ClusterCIDR spec updates",
		func(clusterCIDR *v1.ClusterCIDR, mutate func(*v1.ClusterCIDR), expectedMessages []string) {
			// Waiting for the finalizer also shows that the controller's own
			// update of the ClusterCIDR passes the validation.
			createMappedClusterCIDR(clusterCIDR)

			err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
				current, err := cidrClient.NetworkingV1().ClusterCIDRs().Get(ctx, clusterCIDR.Name, metav1.GetOptions{})
				if err != nil {
					return err
				}
				mutate(current)
				_, err = cidrClient.NetworkingV1().ClusterCIDRs().Update(ctx, current, metav1.UpdateOptions{})
				return err
			})

			if expectedMessages == nil {
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				return
			}
			gomega.Expect(apierrors.IsInvalid(err)).To(gomega.BeTrue(), "expected an Invalid error, got %v", err)
			for _, msg := range expectedMessages {
				gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring(msg)))
			}
		},
		ginkgo.Entry("rejects adding ipv6 to an IPv4 only spec",
			makeClusterCIDR("spec-update-cc", "10.130.0.0/16", "", 8, nil),
			func(c *v1.ClusterCIDR) { c.Spec.IPv6 = "fd00:90:100::/112" },
			[]string{specImmutableMsg},
		),
		ginkgo.Entry("rejects adding ipv4 to an IPv6 only spec",
			makeClusterCIDR("spec-update-cc", "", "fd00:90:100::/112", 8, nil),
			func(c *v1.ClusterCIDR) { c.Spec.IPv4 = "10.130.0.0/16" },
			[]string{specImmutableMsg},
		),
		ginkgo.Entry("rejects removing ipv4 from a dual-stack spec",
			makeClusterCIDR("spec-update-cc", "10.130.0.0/16", "fd00:90:100::/112", 8, nil),
			func(c *v1.ClusterCIDR) { c.Spec.IPv4 = "" },
			[]string{specImmutableMsg},
		),
		ginkgo.Entry("rejects removing ipv6 from a dual-stack spec",
			makeClusterCIDR("spec-update-cc", "10.130.0.0/16", "fd00:90:100::/112", 8, nil),
			func(c *v1.ClusterCIDR) { c.Spec.IPv6 = "" },
			[]string{specImmutableMsg},
		),
		ginkgo.Entry("rejects adding a nodeSelector",
			makeClusterCIDR("spec-update-cc", "10.130.0.0/16", "fd00:90:100::/112", 8, nil),
			func(c *v1.ClusterCIDR) {
				c.Spec.NodeSelector = nodeSelectorFromLabels(map[string][]string{"zone": {"a"}})
			},
			[]string{specImmutableMsg},
		),
		ginkgo.Entry("rejects removing the nodeSelector",
			makeClusterCIDR("spec-update-cc", "10.130.0.0/16", "fd00:90:100::/112", 8, nodeSelectorFromLabels(map[string][]string{"zone": {"a"}})),
			func(c *v1.ClusterCIDR) { c.Spec.NodeSelector = nil },
			[]string{specImmutableMsg},
		),
		ginkgo.Entry("rejects changing the nodeSelector",
			makeClusterCIDR("spec-update-cc", "10.130.0.0/16", "fd00:90:100::/112", 8, nodeSelectorFromLabels(map[string][]string{"zone": {"a"}})),
			func(c *v1.ClusterCIDR) {
				c.Spec.NodeSelector = nodeSelectorFromLabels(map[string][]string{"zone": {"b"}})
			},
			[]string{specImmutableMsg, "NodeSelector cannot be changed."},
		),
		ginkgo.Entry("rejects changing perNodeHostBits",
			makeClusterCIDR("spec-update-cc", "10.130.0.0/16", "fd00:90:100::/112", 8, nil),
			func(c *v1.ClusterCIDR) { c.Spec.PerNodeHostBits = 9 },
			[]string{specImmutableMsg, "PerNodeHostBits cannot be changed."},
		),
		ginkgo.Entry("rejects changing ipv4",
			makeClusterCIDR("spec-update-cc", "10.130.0.0/16", "fd00:90:100::/112", 8, nil),
			func(c *v1.ClusterCIDR) { c.Spec.IPv4 = "10.131.0.0/16" },
			[]string{specImmutableMsg, "IPv4 cannot be changed."},
		),
		ginkgo.Entry("rejects changing ipv6",
			makeClusterCIDR("spec-update-cc", "10.130.0.0/16", "fd00:90:100::/112", 8, nil),
			func(c *v1.ClusterCIDR) { c.Spec.IPv6 = "fd00:91:100::/112" },
			[]string{specImmutableMsg, "IPv6 cannot be changed."},
		),
		ginkgo.Entry("accepts a metadata only update",
			makeClusterCIDR("spec-update-cc", "10.130.0.0/16", "fd00:90:100::/112", 8, nodeSelectorFromLabels(map[string][]string{"zone": {"a"}})),
			func(c *v1.ClusterCIDR) { c.Labels = map[string]string{"team": "network"} },
			nil,
		),
	)

	// The controller removes its finalizer with an update, which must pass
	// the validation for the ClusterCIDR to go away.
	ginkgo.It("should delete a ClusterCIDR whose spec is immutable", func() {
		clusterCIDR := makeClusterCIDR("spec-delete-cc", "10.130.0.0/16", "fd00:90:100::/112", 8, nodeSelectorFromLabels(map[string][]string{"zone": {"a"}}))
		createMappedClusterCIDR(clusterCIDR)

		gomega.Expect(
			cidrClient.NetworkingV1().ClusterCIDRs().Delete(ctx, clusterCIDR.Name, metav1.DeleteOptions{}),
		).To(gomega.Succeed())
		gomega.Eventually(komega.Get(clusterCIDR)).Should(gomega.WithTransform(apierrors.IsNotFound, gomega.BeTrue()))
	})

	// The typed client drops an empty ipv4 or ipv6 on update because of
	// omitempty, so the API server must treat an empty CIDR as unset.
	// Otherwise the controller could not add its finalizer.
	ginkgo.It("should treat an empty CIDR in the spec as unset", func() {
		clusterCIDR := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": v1.SchemeGroupVersion.String(),
			"kind":       "ClusterCIDR",
			"metadata":   map[string]any{"name": "empty-cidr-cc"},
			"spec":       map[string]any{"perNodeHostBits": int64(8), "ipv4": "10.140.0.0/16", "ipv6": ""},
		}}
		gomega.Expect(k8sClient.Create(ctx, clusterCIDR)).To(gomega.Succeed())

		gomega.Eventually(komega.Object(clusterCIDR)).Should(gomega.WithTransform(func(obj client.Object) []string {
			return obj.GetFinalizers()
		}, gomega.ContainElement(clusterCIDRFinalizer)))

		// Setting the empty CIDR is still a spec change.
		err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			current, err := cidrClient.NetworkingV1().ClusterCIDRs().Get(ctx, "empty-cidr-cc", metav1.GetOptions{})
			if err != nil {
				return err
			}
			current.Spec.IPv6 = "fd00:90:100::/112"
			_, err = cidrClient.NetworkingV1().ClusterCIDRs().Update(ctx, current, metav1.UpdateOptions{})
			return err
		})
		gomega.Expect(apierrors.IsInvalid(err)).To(gomega.BeTrue(), "expected an Invalid error, got %v", err)
		gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring(specImmutableMsg)))
	})

	// The typed client drops an explicit empty values list from the node
	// selector, so updating the whole object to set the finalizer would change
	// the node selector and the API rejects that. The finalizer is written with
	// a metadata-only patch instead, which keeps the ClusterCIDR deletable.
	ginkgo.It("should add and remove the finalizer of a ClusterCIDR whose node selector has an empty values list", func() {
		clusterCIDR := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": v1.SchemeGroupVersion.String(),
			"kind":       "ClusterCIDR",
			"metadata":   map[string]any{"name": "empty-values-cc"},
			"spec": map[string]any{
				"perNodeHostBits": int64(8),
				"ipv4":            "10.141.0.0/16",
				"nodeSelector": map[string]any{
					"nodeSelectorTerms": []any{map[string]any{
						"matchExpressions": []any{map[string]any{
							"key":      "repro",
							"operator": "Exists",
							"values":   []any{},
						}},
					}},
				},
			},
		}}
		gomega.Expect(k8sClient.Create(ctx, clusterCIDR)).To(gomega.Succeed())

		gomega.Eventually(komega.Object(clusterCIDR)).Should(gomega.WithTransform(func(obj client.Object) []string {
			return obj.GetFinalizers()
		}, gomega.ContainElement(clusterCIDRFinalizer)))

		gomega.Expect(
			cidrClient.NetworkingV1().ClusterCIDRs().Delete(ctx, clusterCIDR.GetName(), metav1.DeleteOptions{}),
		).To(gomega.Succeed())
		gomega.Eventually(komega.Get(clusterCIDR)).Should(gomega.WithTransform(apierrors.IsNotFound, gomega.BeTrue()))
	})
})

func booststrapMultiCIDRRangeAllocator(
	ctx context.Context,
	client *kubernetes.Clientset,
	networkClient clustercidrclient.ClusterCIDRInterface,
	nodeInformer informers.NodeInformer,
	clusterCIDRInformer clustercidrinformersv1.ClusterCIDRInformer,
) CIDRAllocator {
	_, clusterCIDRv4, _ := net.ParseCIDR("10.96.0.0/12")     // allows up to 8K nodes
	_, clusterCIDRv6, _ := net.ParseCIDR("fd00:10:96::/112") // allows up to 8K nodes
	_, serviceCIDR, _ := net.ParseCIDR("10.94.0.0/24")       // does not matter for test - pick upto  250 services
	_, secServiceCIDR, _ := net.ParseCIDR("2001:db2::/120")  // does not matter for test - pick upto  250 services

	// order is ipv4 - ipv6 by convention for dual stack
	clusterCIDRs := []*net.IPNet{clusterCIDRv4, clusterCIDRv6}
	nodeMaskCIDRs := []int{24, 120}

	labels := map[string]string{"bootstrap": "true", "retain": "true"}
	// set the current state of the informer, we can pre-seed nodes and ClusterCIDRs, so that we
	// can simulate the bootstrap
	initialCC := makeClusterCIDR("initial-cc", "10.2.0.0/16", "fd00:20:96::/112", 8, nodeSelectorFromLabels(map[string][]string{"bootstrap": {"true"}}))
	initialCC.Labels = labels
	_, err := networkClient.Create(ctx, initialCC, metav1.CreateOptions{})
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	initialNode := makeNode("initial-node", labels)
	_, err = client.CoreV1().Nodes().Create(ctx, initialNode, metav1.CreateOptions{})
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	nodes, err := client.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	allocatorParams := CIDRAllocatorParams{
		ClusterCIDRs:         clusterCIDRs,
		ServiceCIDR:          serviceCIDR,
		SecondaryServiceCIDR: secServiceCIDR,
		NodeCIDRMaskSizes:    nodeMaskCIDRs,
	}

	ipamController, err := NewMultiCIDRRangeAllocator(
		ctx,
		client,
		networkClient,
		nodeInformer,
		clusterCIDRInformer,
		allocatorParams,
		nodes,
		nil,
	)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	return ipamController
}

func makeNode(name string, labels map[string]string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   name,
			Labels: labels,
		},
		Status: corev1.NodeStatus{
			Capacity: corev1.ResourceList{
				corev1.ResourcePods:   *resource.NewQuantity(10, resource.DecimalSI),
				corev1.ResourceCPU:    resource.MustParse("1"),
				corev1.ResourceMemory: resource.MustParse("1Gi"),
			},
			Phase: corev1.NodeRunning,
			Conditions: []corev1.NodeCondition{
				{Type: corev1.NodeReady, Status: corev1.ConditionTrue},
			},
		},
	}
}

// nodeSelectorFromLabels returns a NodeSelector requiring a node to carry all
// the given labels, i.e. a single term ANDing one requirement per label.
func nodeSelectorFromLabels(labels map[string][]string) *corev1.NodeSelector {
	matchExpressions := make([]corev1.NodeSelectorRequirement, 0, len(labels))
	for key, values := range labels {
		matchExpressions = append(matchExpressions, corev1.NodeSelectorRequirement{
			Key:      key,
			Operator: corev1.NodeSelectorOpIn,
			Values:   values,
		})
	}

	return &corev1.NodeSelector{
		NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchExpressions: matchExpressions}},
	}
}
