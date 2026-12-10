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

package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/utils/ptr"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	hcpsdk20270201 "github.com/Azure/ARO-HCP/test/sdk/v20270201/resourcemanager/redhatopenshifthcp/armredhatopenshifthcp"
	"github.com/Azure/ARO-HCP/test/util/framework"
)

func TestAutoNodeInfrastructureAndRequest(t *testing.T) {
	t.Setenv("CPO_IMAGE_OVERRIDE", "")
	s := &state{Cluster: framework.ClusterParams20270201{ClusterName: "manual", AutoNodeMode: to.Ptr(hcpsdk20270201.AutoNodeModeEnabled)}, ResourceGroup: "customer", Location: "westus3"}
	p, err := infrastructureParams(s, options{})
	if err != nil {
		t.Fatal(err)
	}
	if p.OpenshiftVersionId != "4.22" || ptr.Deref(p.Tags[metadataapi.TagClusterCPOImageOverride], "") != defaultAutoNodeCPOImage {
		t.Fatal("AutoNode must select the tested 4.22 release line and CPO image")
	}
	if identityParameters(p)["enableAutoNode"] != true {
		t.Fatal("AutoNode identity deployment must enable the additional role assignments")
	}
	s.Cluster, s.InfrastructureReady = p, true
	if _, _, err := clusterRequest(s, options{}); err == nil || !strings.Contains(err.Error(), "identity is missing") {
		t.Fatalf("expected a missing AutoNode identity error, got %v", err)
	}
	s.Cluster.UserAssignedIdentitiesProfile = &hcpsdk20270201.UserAssignedIdentitiesProfile{DataPlaneOperators: map[string]*string{"autonode": to.Ptr("/subscriptions/sub/resourceGroups/customer/providers/Microsoft.ManagedIdentity/userAssignedIdentities/autonode")}}
	_, body, err := clusterRequest(s, options{})
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		Properties struct {
			AutoNode struct{ Mode string } `json:"autoNode"`
			Platform struct {
				OperatorsAuthentication struct {
					UserAssignedIdentities struct{ DataPlaneOperators map[string]string }
				}
			}
		}
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		t.Fatal(err)
	}
	if wire.Properties.AutoNode.Mode != "Enabled" || wire.Properties.Platform.OperatorsAuthentication.UserAssignedIdentities.DataPlaneOperators["autonode"] == "" {
		t.Fatalf("request must serialize typed AutoNode enablement and its identity: %s", data)
	}
	// Edited JSON cannot silently turn enablement off after preparing its identities.
	body.Properties.AutoNode.Mode = to.Ptr(hcpsdk20270201.AutoNodeModeDisabled)
	data, err = json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	input := filepath.Join(t.TempDir(), "cluster.json")
	if err := os.WriteFile(input, data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := clusterRequest(s, options{input: input}); err == nil || !strings.Contains(err.Error(), "mode must match") {
		t.Fatalf("expected mode mismatch rejection, got %v", err)
	}
}

func TestAutoNodeVersionAndOrdinaryInfrastructure(t *testing.T) {
	t.Setenv("CPO_IMAGE_OVERRIDE", "")
	s := &state{Cluster: framework.ClusterParams20270201{ClusterName: "ordinary"}, ResourceGroup: "customer"}
	p, err := infrastructureParams(s, options{})
	if err != nil {
		t.Fatal(err)
	}
	if autoNodeEnabled(p) || identityParameters(p)["enableAutoNode"] != false {
		t.Fatal("ordinary infrastructure must not enable AutoNode")
	}
	for _, tc := range []struct {
		version, image string
		valid          bool
	}{
		{"4.21", defaultAutoNodeCPOImage, false},
		{"4.22", defaultAutoNodeCPOImage, true},
		{"4.22.23", defaultAutoNodeCPOImage, true},
		{"4.23", defaultAutoNodeCPOImage, false},
		{"4.23", "custom-cpo", true},
		{"4.22", "", false},
	} {
		if err := validateAutoNodeVersion(tc.version, tc.image); (err == nil) != tc.valid {
			t.Errorf("version=%q image=%q: got %v, valid=%v", tc.version, tc.image, err, tc.valid)
		}
	}
}

func TestLegacyStateAndOfflineDryRun(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	// Existing schema-1 files use 2025 API params. Preserve their identities and
	// defaults when reading the same JSON into the newer API-specific params.
	legacy := struct {
		Schema                                                                     int
		SubscriptionID, SubscriptionName, ResourceGroup, Owner, Frontend, Location string
		InfrastructureReady                                                        bool
		Cluster                                                                    framework.ClusterParams20251223
	}{1, "sub", "subscription", "customer", "owner", "http://localhost:8443", "westus3", true, framework.NewDefaultClusterParams20251223()}
	legacy.Cluster.ClusterName = "existing"
	data, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	s, err := loadState(context.Background(), options{stateFile: path}, false)
	if err != nil {
		t.Fatal(err)
	}
	if s.Cluster.ClusterName != "existing" || autoNodeEnabled(s.Cluster) {
		t.Fatal("legacy state must retain the original cluster without enabling AutoNode")
	}
	if _, err := loadState(context.Background(), options{stateFile: path, autoNode: true}, true); err == nil {
		t.Fatal("enabling AutoNode on previously prepared ordinary infrastructure must be rejected")
	}
	t.Setenv("PATH", "/no-programs")
	if err := run(context.Background(), []string{"create-cluster", "--state", path, "--dry-run"}); err != nil {
		t.Fatalf("saved request dry run must not need Azure CLI or credentials: %v", err)
	}
}
