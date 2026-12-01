// Copyright 2026 Microsoft Corporation
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package framework

import (
	"fmt"
	"os"

	"k8s.io/client-go/rest"

	"github.com/Azure/ARO-HCP/test/util/timing"
)

// DevelopmentContext names the existing framework context for standalone helpers.
// Its provisioning and cleanup methods are reused without Ginkgo lifecycle hooks.
type DevelopmentContext = perItOrDescribeTestContext

// NewDevelopmentContext reuses the local SDK routing and provisioning helpers
// outside Ginkgo. It registers no hooks or automatic cleanup: callers must track
// ownership durably and invoke cleanup explicitly. Configure the development
// environment variables before the first framework call in the process.
// The allocation below is adapted from NewTestContext in per_test_framework.go;
// the BeforeEach/DeferCleanup setup there is deliberately not called.
func NewDevelopmentContext() (*DevelopmentContext, error) {
	if !IsDevelopmentEnvironment() || os.Getenv("LOCATION") == "" || os.Getenv("CUSTOMER_SUBSCRIPTION") == "" {
		return nil, fmt.Errorf("development context requires AROHCP_ENV=development, LOCATION, and CUSTOMER_SUBSCRIPTION")
	}
	if pooledIdentities() {
		return nil, fmt.Errorf("standalone development contexts do not lease pooled identities")
	}
	return &perItOrDescribeTestContext{
		perBinaryInvocationTestContext: invocationContext(),
		hcpAdminConfigs:                make(map[string]*rest.Config),
		timingMetadata: timing.SpecTimingMetadata{
			Steps:       make([]timing.StepTimingMetadata, 0),
			Deployments: make(map[string]map[string][]timing.Operation),
		},
	}, nil
}
