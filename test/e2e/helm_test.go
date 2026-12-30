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
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"example.io/auto-resize-controller/test/utils"
)

// The Helm chart is what users install, and the only way to get the webhook.
var _ = Describe("Helm chart", Ordered, func() {
	const (
		system    = "auto-resizer"
		namespace = "startup-e2e"
		caBundle  = "jsonpath={.webhooks[0].clientConfig.caBundle}"
	)
	helm := func(args ...string) {
		GinkgoHelper()
		_, err := utils.Run(exec.Command("helm", args...))
		Expect(err).NotTo(HaveOccurred())
	}
	install := func() {
		GinkgoHelper()
		i := strings.LastIndex(managerImage, ":")
		helm("upgrade", "--install", "auto-resizer", "charts/auto-resizer", "-n", system, "--create-namespace",
			"--set", "image.repository="+managerImage[:i], "--set", "image.tag="+managerImage[i+1:],
			"--set", "policy.spec.includeNamespaces={"+namespace+"}", "--wait", "--timeout", "2m")
	}
	bundle := func() string {
		return kubectl("get", "mutatingwebhookconfiguration", "auto-resizer", "-o", caBundle)
	}
	controllerLogs := func() string {
		return kubectl("logs", "-n", system, "-l", "app.kubernetes.io/instance=auto-resizer", "--tail=-1")
	}
	pod := func(fields string) string {
		return kubectl("get", "pods", "-n", namespace, "-l", "app=startup", "-o", "jsonpath="+fields)
	}

	BeforeAll(func() {
		kubectl("create", "namespace", namespace)
		install()
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			GinkgoWriter.Println(controllerLogs())
			GinkgoWriter.Println(kubectl("get", "pods", "-n", namespace, "-o", "yaml"))
		}
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kubectl", "delete", "namespace", namespace, "--wait=false"))
		_, _ = utils.Run(exec.Command("helm", "uninstall", "auto-resizer", "-n", system, "--wait"))
		_, _ = utils.Run(exec.Command("kubectl", "delete", "crd", "clusterautoresizes.autoscale.example.io"))
	})

	It("keeps its webhook certificate when it is applied again", func() {
		Eventually(bundle).ShouldNot(BeEmpty())
		before := bundle()
		install()
		Consistently(bundle, "10s").Should(Equal(before))
	})

	It("replaces a pod that cannot be helped in place by one with the learned size", func() {
		kubectl("apply", "-n", namespace, "-f", "test/e2e/startup.yaml")
		var uid string
		Eventually(func() string { uid = pod("{.items[*].metadata.uid}"); return uid }).ShouldNot(BeEmpty())

		By("recording a size, which would otherwise take several pods to learn")
		rs := kubectl("get", "rs", "-n", namespace, "-l", "app=startup", "-o", "jsonpath={.items[0].metadata.name} {.items[0].metadata.uid}")
		name, rsUID, _ := strings.Cut(rs, " ")
		kubectl("patch", "clusterautoresize", "default", "--subresource=status", "--type=merge", "-p",
			`{"status":{"learned":[{"namespace":"`+namespace+`","replicaSet":"`+name+`","uid":"`+rsUID+
				`","container":"app","memoryRequest":"600Mi","memoryLimit":"600Mi","attempts":1}]}}`)

		By("evicting the pod once raising its memory in place has failed")
		Eventually(controllerLogs, "8m").Should(ContainSubstring("Evicted a Pod that cannot start"))
		Expect(controllerLogs()).To(ContainSubstring("GrowthDidNotHelp"))

		By("starting the new pod with the learned size")
		Eventually(func() string { return pod("{.items[*].metadata.uid}") }).ShouldNot(ContainSubstring(uid))
		Eventually(func() string { return pod("{.items[*].spec.containers[0].resources.limits.memory}") }).Should(Equal("600Mi"))
		Eventually(func(g Gomega) {
			at, err := time.Parse(time.RFC3339, pod("{.items[*].status.containerStatuses[0].state.running.startedAt}"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(time.Since(at)).To(BeNumerically(">", 20*time.Second))
		}).Should(Succeed())
		Expect(pod("{.items[*].status.containerStatuses[0].restartCount}")).To(Equal("0"))
		Expect(kubectl("get", "deploy", "startup", "-n", namespace, "-o",
			"jsonpath={.spec.template.spec.containers[0].resources.limits.memory}")).To(Equal("40Mi"))
	})
})
