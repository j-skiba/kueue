//go:build !exclude_scheduler_library

/*
Copyright The Kubernetes Authors.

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

package deepintegration

import (
	"fmt"
	"strings"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"go.uber.org/zap/zapcore"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/component-base/metrics/testutil"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	kueuemetrics "sigs.k8s.io/kueue/pkg/metrics"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingnode "sigs.k8s.io/kueue/pkg/util/testingjobs/node"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/integration"
)

var _ = ginkgo.Describe("WAS Unsupported Workload Observability Repros", func() {
	const (
		reproTopoName  = "was-repro-topo"
		reproFlavor    = "was-repro-flavor"
		reproNodeName  = "was-repro-node"
		reproPoolLabel = "was-repro-pool"
	)

	var (
		ns       *corev1.Namespace
		topology *kueue.Topology
		node     *corev1.Node
		rf       *kueue.ResourceFlavor
		cq       *kueue.ClusterQueue
		lq       *kueue.LocalQueue
	)

	countInitialAssignmentErrors := func(nsName, wlName, substr string) int {
		count := 0
		for _, entry := range fwk.ObservedLogs.FilterMessage("Failed to compute the initial assignment").All() {
			if entry.Level != zapcore.ErrorLevel {
				continue
			}
			ctxMap := entry.ContextMap()
			if matchesWorkloadField(ctxMap["workload"], nsName, wlName) && strings.Contains(fmt.Sprint(ctxMap["error"]), substr) {
				count++
			}
		}
		return count
	}

	setupQueue := func(name string, strategy kueue.QueueingStrategy) {
		cq = utiltestingapi.MakeClusterQueue(name).
			QueueingStrategy(strategy).
			Annotation(kueue.PreferredAssignmentPlannerAnnotation, string(kueue.KubeSchedulerDeepIntegration)).
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas(reproFlavor).Resource(corev1.ResourceCPU, "4").Obj()).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, cq)

		lq = utiltestingapi.MakeLocalQueue(name, ns.Name).ClusterQueue(cq.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, lq)
	}

	ginkgo.BeforeEach(func() {
		cq = nil
		lq = nil
		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "was-unsupported-repro-")
		topology = utiltestingapi.MakeDefaultOneLevelTopology(reproTopoName)
		behavioral.MustCreate(ctx, k8sClient, topology)

		node = testingnode.MakeNode(reproNodeName).
			Label(reproPoolLabel, reproFlavor).
			Label(corev1.LabelHostname, reproNodeName).
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:  resource.MustParse("4"),
				corev1.ResourcePods: resource.MustParse("10"),
			}).
			Ready().
			Obj()
		integration.CreateNodesWithStatus(ctx, k8sClient, []corev1.Node{*node})

		rf = utiltestingapi.MakeResourceFlavor(reproFlavor).
			NodeLabel(reproPoolLabel, reproFlavor).
			TopologyName(topology.Name).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, rf)
		_ = fwk.ObservedLogs.TakeAll()
	})

	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		if cq != nil {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
		}
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, rf, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, node, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
	})

	ginkgo.It("unsupported WAS workload logs Error, emits AssignmentError, and gets overwritten to PendingEvaluation", func() {
		setupQueue("cq-was-best-effort-repro", kueue.BestEffortFIFO)

		wl := utiltestingapi.MakeWorkload("wl-preferred", ns.Name).
			Queue(kueue.LocalQueueName(lq.Name)).
			PodSets(*utiltestingapi.MakePodSet("main", 1).
				PreferredTopologyRequest(corev1.LabelHostname).
				Request(corev1.ResourceCPU, "1").
				Obj()).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, wl)

		// 1. Scheduler logs at Error level and emits a Warning AssignmentError event.
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(countInitialAssignmentErrors(ns.Name, wl.Name, "PreferredTopologyNotSupported")).To(gomega.BeNumerically(">=", 1))
			var events corev1.EventList
			g.Expect(k8sClient.List(ctx, &events, client.InNamespace(ns.Name))).To(gomega.Succeed())
			g.Expect(events.Items).To(gomega.ContainElement(gomega.And(
				gomega.HaveField("InvolvedObject.Name", wl.Name),
				gomega.HaveField("Reason", kueue.WorkloadQuotaReservedReasonAssignmentError),
			)))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		// 2. BestEffortFIFO moves it to inadmissible, but WorkloadReconciler overwrites
		// QuotaReserved=False and kueue_unadmitted_workloads back to PendingEvaluation.
		behavioral.ExpectPendingWorkloadsMetric(cq, 0, 1)
		gomega.Eventually(func(g gomega.Gomega) {
			var got kueue.Workload
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &got)).To(gomega.Succeed())
			cond := apimeta.FindStatusCondition(got.Status.Conditions, kueue.WorkloadQuotaReserved)
			g.Expect(cond).NotTo(gomega.BeNil())
			g.Expect(cond.Status).To(gomega.Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).To(gomega.Equal(kueue.WorkloadQuotaReservedReasonPendingEvaluation))

			metric := kueuemetrics.UnadmittedWorkloads.WithLabelValues(
				cq.Name,
				kueue.WorkloadAdmittedReasonNoReservation,
				kueue.WorkloadQuotaReservedReasonPendingEvaluation,
				roletracker.RoleStandalone,
			)
			v, err := testutil.GetGaugeMetricValue(metric)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(v).To(gomega.Equal(float64(1)))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("StrictFIFO continuously hot-retries unsupportable workload in active queue and blocks valid workload", func() {
		setupQueue("cq-was-strict-fifo-repro", kueue.StrictFIFO)

		wlHead := utiltestingapi.MakeWorkload("wl-strict-preferred", ns.Name).
			Queue(kueue.LocalQueueName(lq.Name)).
			Priority(100).
			PodSets(*utiltestingapi.MakePodSet("main", 1).
				PreferredTopologyRequest(corev1.LabelHostname).
				Request(corev1.ResourceCPU, "1").
				Obj()).
			Obj()
		wlValid := utiltestingapi.MakeWorkload("wl-strict-valid", ns.Name).
			Queue(kueue.LocalQueueName(lq.Name)).
			Priority(0).
			PodSets(*utiltestingapi.MakePodSet("main", 1).
				RequiredTopologyRequest(corev1.LabelHostname).
				Request(corev1.ResourceCPU, "1").
				Obj()).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, wlHead)
		behavioral.MustCreate(ctx, k8sClient, wlValid)

		// 1. StrictFIFO keeps requeuing wlHead straight back to active (~10ms backoff),
		// accumulating repeated scheduler Error logs.
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(countInitialAssignmentErrors(ns.Name, wlHead.Name, "PreferredTopologyNotSupported")).To(gomega.BeNumerically(">=", 10))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		// 2. Both workloads remain in active (inadmissible=0), and wlValid stays blocked.
		behavioral.ExpectPendingWorkloadsMetric(cq, 2, 0)
		gomega.Consistently(func(g gomega.Gomega) {
			var got kueue.Workload
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wlValid), &got)).To(gomega.Succeed())
			g.Expect(apimeta.IsStatusConditionTrue(got.Status.Conditions, kueue.WorkloadQuotaReserved)).To(gomega.BeFalse())
		}, behavioral.ConsistentDuration, behavioral.Interval).Should(gomega.Succeed())
	})
})
