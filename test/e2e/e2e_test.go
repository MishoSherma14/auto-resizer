//go:build e2e

/*
Copyright 2026.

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

package e2e

import (
	"os/exec"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"example.io/auto-resize-controller/test/utils"
)

const (
	controllerNamespace = "auto-resize-controller-system"
	testNamespace       = "resize-e2e"
	controllerLogs      = "-l=control-plane=controller-manager"
)

func kubectl(args ...string) string {
	GinkgoHelper()
	out, err := utils.Run(exec.Command("kubectl", args...))
	Expect(err).NotTo(HaveOccurred())
	return strings.TrimSpace(out)
}

func setMode(mode string) {
	GinkgoHelper()
	kubectl("patch", "clusterautoresize", "default", "--type=merge", "-p", `{"spec":{"mode":"`+mode+`"}}`)
}

// perPod returns one line per pod of the app, rendered with the jsonpath fields.
func perPod(app, fields string) []string {
	GinkgoHelper()
	out := kubectl("get", "pods", "-n", testNamespace, "-l", "app="+app, "--sort-by=.metadata.name",
		"-o", "jsonpath={range .items[*]}"+fields+"{\"\\n\"}{end}")
	return utils.GetNonEmptyLines(out)
}

func logs() string {
	GinkgoHelper()
	return kubectl("logs", "-n", controllerNamespace, controllerLogs, "--tail=-1")
}

func each(value string) OmegaMatcher {
	return And(Not(BeEmpty()), HaveEach(value))
}

const (
	specResources = "{.spec.containers[0].resources.requests}{.spec.containers[0].resources.limits}"
	// statusResources is what the kubelet has really applied.
	statusResources = "{.status.containerStatuses[0].resources.requests}{.status.containerStatuses[0].resources.limits}"
	identity        = "{.metadata.uid} {.status.containerStatuses[0].restartCount}"
)

var _ = Describe("auto-resize-controller", Ordered, func() {
	SetDefaultEventuallyTimeout(5 * time.Minute)
	SetDefaultEventuallyPollingInterval(2 * time.Second)

	BeforeAll(func() {
		kubectl("create", "namespace", testNamespace)
		_, err := utils.Run(exec.Command("make", "deploy", "IMG="+managerImage))
		Expect(err).NotTo(HaveOccurred())
		kubectl("rollout", "status", "-n", controllerNamespace, "--timeout=2m",
			"deployment/auto-resize-controller-controller-manager")
		kubectl("apply", "-f", "test/e2e/policy.yaml")
		kubectl("apply", "-n", testNamespace, "-f", "test/e2e/testdata")
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			GinkgoWriter.Println(logs())
			GinkgoWriter.Println(kubectl("get", "pods,hpa", "-A", "-o", "wide"))
		}
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "delete", "namespace", testNamespace, "--wait=false"))
		_, _ = utils.Run(exec.Command("make", "undeploy", "ignore-not-found=true"))
	})

	It("only logs in DryRun", func() {
		Eventually(logs).Should(And(
			MatchRegexp(`DryRun: would resize.*"pod":"cpu-`),
			MatchRegexp(`DryRun: would resize.*"pod":"memory-`),
		))
		Expect(perPod("cpu", specResources)).To(each(`{"cpu":"50m","memory":"32Mi"}{"cpu":"100m","memory":"64Mi"}`))
		Expect(perPod("memory", specResources)).To(each(`{"cpu":"10m","memory":"100Mi"}{"memory":"200Mi"}`))
	})

	It("resizes running pods in place", func() {
		Eventually(func() []string { return perPod("cpu", identity) }).Should(HaveLen(4))
		cpuBefore, memoryBefore := perPod("cpu", identity), perPod("memory", identity)
		template := kubectl("get", "rs", "-n", testNamespace, "-o", "jsonpath={.items[*].spec.template}")
		setMode("Resize")

		By("raising memory")
		Eventually(func() []string { return perPod("memory", statusResources) }).
			Should(each(`{"cpu":"10m","memory":"125Mi"}{"memory":"250Mi"}`))

		By("raising CPU up to maxGrowthFactor while the HPA stays at its maximum")
		Eventually(func() []string { return perPod("cpu", statusResources) }).
			Should(And(HaveLen(4), each(`{"cpu":"200m","memory":"32Mi"}{"cpu":"400m","memory":"64Mi"}`)))
		Eventually(logs).Should(MatchRegexp(`"reason":"AtCap","pod":"cpu-`))

		By("keeping the same pods without restarts and leaving the ReplicaSets alone")
		Expect(perPod("cpu", identity)).To(Equal(cpuBefore))
		Expect(perPod("memory", identity)).To(Equal(memoryBefore))
		Expect(kubectl("get", "rs", "-n", testNamespace, "-o", "jsonpath={.items[*].spec.template}")).To(Equal(template))
		Expect(logs()).NotTo(ContainSubstring("Resize rejected"))
	})

	It("rescues a container that is OOMKilled at startup", func() {
		Eventually(logs).Should(MatchRegexp(`"msg":"Resized".*"pod":"oom-.*"cause":"OOMKilled"`))
		// The container is briefly ready before each kill, so only a lasting run counts.
		Eventually(func(g Gomega) {
			started := perPod("oom", "{.status.containerStatuses[0].state.running.startedAt}")
			g.Expect(started).To(HaveLen(1))
			at, err := time.Parse(time.RFC3339, started[0])
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(time.Since(at)).To(BeNumerically(">", 20*time.Second))
		}, "8m").Should(Succeed())
		Expect(perPod("oom", specResources)).NotTo(each(`{"cpu":"50m","memory":"40Mi"}{"memory":"40Mi"}`))
	})

	It("raises maxReplicas once every pod is at its CPU cap", func() {
		hpaMax := func() string {
			return kubectl("get", "hpa", "cpu", "-n", testNamespace, "-o", "jsonpath={.spec.maxReplicas}")
		}
		Expect(hpaMax()).To(Equal("4"))
		kubectl("patch", "clusterautoresize", "default", "--type=merge", "-p", `{"spec":{"maxReplicasFactor":2}}`)
		Eventually(hpaMax).Should(Equal("5"))
		Eventually(func() []string { return perPod("cpu", identity) }).Should(HaveLen(5))
	})

	It("shrinks back to the manifest, not below, when the load is gone", func() {
		before := perPod("memory", identity)
		kubectl("exec", "-n", testNamespace, "deploy/memory", "--", "rm", "/data/fill")
		kubectl("patch", "clusterautoresize", "default", "--type=merge", "-p", `{"spec":{"scaleDownAfter":"15s"}}`)
		manifest := `{"cpu":"10m","memory":"100Mi"}{"memory":"200Mi"}`
		Eventually(func() []string { return perPod("memory", statusResources) }).Should(each(manifest))
		Consistently(func() []string { return perPod("memory", specResources) }, "40s").Should(each(manifest))
		Expect(perPod("memory", identity)).To(Equal(before))
	})

	It("lowers oversized requests below the manifest and keeps the limits", func() {
		before := perPod("oversized", identity)
		kubectl("patch", "clusterautoresize", "default", "--type=merge", "-p",
			`{"spec":{"mode":"Resize","scaleDownAfter":"15s","optimize":{"enabled":true,"window":"2m"}}}`)
		Eventually(func() []string { return perPod("oversized", statusResources) }).
			Should(each(`{"cpu":"64m","memory":"64Mi"}{"cpu":"200m","memory":"200Mi"}`))
		Expect(perPod("oversized", identity)).To(Equal(before))
		Expect(logs()).NotTo(ContainSubstring("Resize rejected"))
	})

	It("grows without fixed caps until the node is full, then adds replicas", func() {
		before, err := strconv.Atoi(kubectl("get", "hpa", "cpu", "-n", testNamespace, "-o", "jsonpath={.spec.maxReplicas}"))
		Expect(err).NotTo(HaveOccurred())
		// Kind has one node, so a replica added to a full node can only go into the reserve.
		kubectl("patch", "clusterautoresize", "default", "--type=merge", "-p",
			`{"spec":{"maxPerPod":null,"maxGrowthFactor":null,"maxReplicasFactor":null,"nodeReservePercent":0}}`)
		Eventually(logs).Should(MatchRegexp(`"reason":"NodeFull","pod":"cpu-`))
		Eventually(func() (int, error) {
			return strconv.Atoi(kubectl("get", "hpa", "cpu", "-n", testNamespace, "-o", "jsonpath={.spec.maxReplicas}"))
		}).Should(BeNumerically(">", before))
		By("never asking the node for more than it has")
		Expect(perPod("cpu", `{.status.conditions[?(@.type=="PodResizePending")].reason}`)).To(BeEmpty())
		Expect(logs()).NotTo(ContainSubstring("Resize rejected"))
	})

	It("shows in the profiles which manifests ask for too little", func() {
		profile := func(name, path string) func() (string, error) {
			return func() (string, error) {
				return utils.Run(exec.Command("kubectl", "get", "workloadprofile", name, "-n", testNamespace, "-o", "jsonpath="+path))
			}
		}
		Eventually(profile("oom", "{.status.verdict} {.status.containers[0].memory.message}")).
			Should(Equal("Risk OOMKilled at a limit of 40Mi"))
		// A CPU peak takes a full five-minute slice, so this spec comes last.
		Eventually(profile("cpu", "{.status.verdict} {.status.cpu.request}"), "11m").Should(Equal("Risk 50m"))
		Eventually(profile("memory", "{.status.memory.peak}")).ShouldNot(BeEmpty())
	})
})
