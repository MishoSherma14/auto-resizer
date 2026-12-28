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
	"os"
	"os/exec"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"example.io/auto-resize-controller/test/utils"
)

// managerImage is built and loaded into Kind, unless E2E_MANAGER_IMAGE names an image
// that is already there.
var managerImage = "example.com/auto-resize-controller:e2e"

// TestE2E needs a Kind cluster with metrics-server; see "make test-e2e".
func TestE2E(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "e2e suite")
}

var _ = BeforeSuite(func() {
	Expect(os.Setenv("KUBECTL_KUBERC", "false")).To(Succeed())
	if image := os.Getenv("E2E_MANAGER_IMAGE"); image != "" {
		managerImage = image
		return
	}
	_, err := utils.Run(exec.Command("make", "docker-build", "IMG="+managerImage))
	Expect(err).NotTo(HaveOccurred())
	Expect(utils.LoadImageToKindClusterWithName(managerImage)).To(Succeed())
})
