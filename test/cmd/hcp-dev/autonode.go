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
	"fmt"

	"github.com/blang/semver/v4"

	"k8s.io/utils/ptr"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	hcpsdk20270201 "github.com/Azure/ARO-HCP/test/sdk/v20270201/resourcemanager/redhatopenshifthcp/armredhatopenshifthcp"
	"github.com/Azure/ARO-HCP/test/util/framework"
)

// Match the temporary OCP 4.22 pin in test/e2e/autonode_shared.go. Its cloud
// node manager fix allows Karpenter nodes to register. Other release lines
// require an explicit, compatible CPO_IMAGE_OVERRIDE during create-infra.
const defaultAutoNodeCPOImage = "arohcpocpdev.azurecr.io/asampaio/hypershift-cpo:aro-hcp-4.22.23-20261124-r3@sha256:309483b32a2cad839a80379f7affadc34a6313dedc4d7c9a2ab99e4953ee1b86"

func autoNodeEnabled(p framework.ClusterParams20270201) bool {
	return p.AutoNodeMode != nil && *p.AutoNodeMode == hcpsdk20270201.AutoNodeModeEnabled
}

func autoNodeModeEnabled(p *hcpsdk20270201.AutoNodeProfile) bool {
	return p != nil && p.Mode != nil && *p.Mode == hcpsdk20270201.AutoNodeModeEnabled
}

func infrastructureParams(s *state, o options) (framework.ClusterParams20270201, error) {
	p := framework.NewDefaultClusterParams20270201()
	p.ClusterName, p.ManagedResourceGroupName, p.DisableSwift = s.Cluster.ClusterName, s.ResourceGroup+"-managed", false
	p.AutoNodeMode = s.Cluster.AutoNodeMode
	if s.Cluster.OpenshiftVersionId != "" {
		p.OpenshiftVersionId = s.Cluster.OpenshiftVersionId
	} else if autoNodeEnabled(p) {
		p.OpenshiftVersionId = "4.22"
	}
	if o.version != "" {
		p.OpenshiftVersionId = o.version
	}
	if autoNodeEnabled(p) {
		if p.Tags == nil {
			p.Tags = map[string]*string{}
		}
		if image := ptr.Deref(s.Cluster.Tags[metadataapi.TagClusterCPOImageOverride], ""); image != "" {
			// Keep the selected pin across interrupted infrastructure preparation.
			p.Tags[metadataapi.TagClusterCPOImageOverride] = to.Ptr(image)
		}
		if ptr.Deref(p.Tags[metadataapi.TagClusterCPOImageOverride], "") == "" {
			p.Tags[metadataapi.TagClusterCPOImageOverride] = to.Ptr(defaultAutoNodeCPOImage)
		}
		if err := validateAutoNodeVersion(p.OpenshiftVersionId, ptr.Deref(p.Tags[metadataapi.TagClusterCPOImageOverride], "")); err != nil {
			return p, err
		}
	}
	return p, nil
}

func validateAutoNodeVersion(version, cpoImage string) error {
	v, err := semver.ParseTolerant(version)
	if err != nil || v.LT(semver.Version{Major: 4, Minor: 22}) {
		return fmt.Errorf("AutoNode requires OpenShift >= 4.22, got %q", version)
	}
	if cpoImage == "" {
		return fmt.Errorf("AutoNode requires a compatible CPO image; set CPO_IMAGE_OVERRIDE during create-infra")
	}
	if cpoImage == defaultAutoNodeCPOImage && (v.Major != 4 || v.Minor != 22) {
		return fmt.Errorf("the default AutoNode CPO image is for OpenShift 4.22; set a compatible CPO_IMAGE_OVERRIDE during create-infra for %q", version)
	}
	return nil
}

func identityParameters(p framework.ClusterParams20270201) map[string]interface{} {
	return map[string]interface{}{
		"nsgName": p.NsgName, "vnetName": p.VnetName,
		"subnetName": p.SubnetName, "keyVaultName": p.KeyVaultName,
		"enableAutoNode": autoNodeEnabled(p),
	}
}

func validateAutoNodeIdentity(p framework.ClusterParams20270201) error {
	if p.UserAssignedIdentitiesProfile == nil || ptr.Deref(p.UserAssignedIdentitiesProfile.DataPlaneOperators["autonode"], "") == "" {
		return fmt.Errorf("AutoNode identity is missing; prepare new infrastructure with create-infra --autonode")
	}
	return nil
}

func clusterRequest(s *state, o options) (framework.ClusterParams20270201, hcpsdk20270201.HcpOpenShiftCluster, error) {
	p := s.Cluster
	if o.version != "" {
		p.OpenshiftVersionId = o.version
	}
	var body hcpsdk20270201.HcpOpenShiftCluster
	if !s.InfrastructureReady {
		return p, body, fmt.Errorf("run create-infra first")
	}
	if autoNodeEnabled(p) {
		if err := validateAutoNodeIdentity(p); err != nil {
			return p, body, err
		}
		if err := validateAutoNodeVersion(p.OpenshiftVersionId, ptr.Deref(p.Tags[metadataapi.TagClusterCPOImageOverride], "")); err != nil {
			return p, body, err
		}
	}
	body, err := framework.BuildHCPClusterFromParams20270201(p, s.Location, nil)
	if err != nil {
		return p, body, err
	}
	if o.input != "" {
		// Generated request models can share pointers with the saved params.
		// Decode edited JSON into a fresh model to avoid mutating saved state.
		body = hcpsdk20270201.HcpOpenShiftCluster{}
		if err := readJSON(o.input, &body); err != nil {
			return p, body, err
		}
	}
	var enabled bool
	if body.Properties != nil {
		enabled = autoNodeModeEnabled(body.Properties.AutoNode)
	}
	if enabled != autoNodeEnabled(p) {
		return p, body, fmt.Errorf("request AutoNode mode must match the state initialized by create-infra; use a new state to change enablement")
	}
	if enabled {
		// An edited JSON body must not drop the identity or the compatible CPO pin.
		if body.Properties.Platform == nil || body.Properties.Platform.OperatorsAuthentication == nil {
			return p, body, fmt.Errorf("AutoNode request must include operator identities")
		}
		identity := p
		identity.UserAssignedIdentitiesProfile = body.Properties.Platform.OperatorsAuthentication.UserAssignedIdentities
		if err := validateAutoNodeIdentity(identity); err != nil {
			return p, body, err
		}
		if body.Properties.Version == nil {
			return p, body, fmt.Errorf("AutoNode request must include the OpenShift version")
		}
		if err := validateAutoNodeVersion(ptr.Deref(body.Properties.Version.ID, ""), ptr.Deref(body.Tags[metadataapi.TagClusterCPOImageOverride], "")); err != nil {
			return p, body, err
		}
	}
	return p, body, nil
}
