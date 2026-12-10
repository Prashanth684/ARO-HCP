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
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/google/uuid"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armresources"

	"github.com/Azure/ARO-HCP/test/pkg/filelock"
	hcpsdk20270201 "github.com/Azure/ARO-HCP/test/sdk/v20270201/resourcemanager/redhatopenshifthcp/armredhatopenshifthcp"
	"github.com/Azure/ARO-HCP/test/util/framework"
)

const ownerTag = "hcp-dev-owner"

type state struct {
	Schema              int
	SubscriptionID      string
	SubscriptionName    string
	TenantID            string
	Location            string
	Frontend            string
	ResourceGroup       string
	Owner               string
	InfrastructureReady bool
	Cleaned             bool
	Cluster             framework.ClusterParams20270201
}

func lockState(path string) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := filelock.Lock(f.Fd()); err != nil {
		_ = f.Close()
		return nil, err
	}
	return func() { _ = filelock.Unlock(f.Fd()); _ = f.Close() }, nil
}

func loadState(ctx context.Context, o options, initializing bool) (*state, error) {
	s := &state{}
	err := readJSON(o.stateFile, s)
	if errors.Is(err, os.ErrNotExist) && initializing {
		if !regexp.MustCompile(`^[a-z][a-z0-9-]{0,29}$`).MatchString(o.cluster) || o.location == "" {
			return nil, fmt.Errorf("provide --location and --cluster (lowercase, starts with a letter, up to 30 letters/digits/hyphens)")
		}
		if err := validateFrontend(o.frontend); err != nil {
			return nil, err
		}
		var account struct{ ID, Name, TenantID, HomeTenantID string }
		if err := azJSON(ctx, &account, "account", "show"); err != nil {
			return nil, err
		}
		if account.HomeTenantID != "" {
			account.TenantID = account.HomeTenantID
		}
		*s = state{Schema: 1, SubscriptionID: account.ID, SubscriptionName: account.Name, TenantID: account.TenantID, Location: o.location, Frontend: o.frontend, Cluster: framework.ClusterParams20270201{ClusterName: o.cluster}}
		if o.autoNode {
			s.Cluster.AutoNodeMode = to.Ptr(hcpsdk20270201.AutoNodeModeEnabled)
		}
		s.Owner = uuid.NewString()
		s.ResourceGroup = "hcp-dev-" + o.cluster + "-" + s.Owner[:8]
		if err := saveState(o.stateFile, s); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	} else if initializing && (o.cluster != "" && o.cluster != s.Cluster.ClusterName || o.location != "" && o.location != s.Location) {
		return nil, fmt.Errorf("state already targets a different cluster/location; use another --state file")
	}
	if s.Schema != 1 || s.SubscriptionID == "" || s.ResourceGroup == "" || s.Cluster.ClusterName == "" {
		return nil, fmt.Errorf("invalid state file")
	}
	if initializing && o.autoNode && !autoNodeEnabled(s.Cluster) {
		return nil, fmt.Errorf("this state was initialized without AutoNode; use a new --state file with create-infra --autonode")
	}
	if err := validateFrontend(s.Frontend); err != nil {
		return nil, err
	}
	return s, nil
}

// createInfrastructure adapts CreateClusterCustomerResources20270201 from
// test/util/framework/helpers_v20270201.go. It reuses that method's
// templates, deployment helpers and output converters, saving intermediate state
// so a later CLI invocation can resume without a Ginkgo test lifecycle.
func createInfrastructure(ctx context.Context, tc *framework.DevelopmentContext, o options, s *state) error {
	if s.InfrastructureReady {
		fmt.Fprintln(os.Stderr, "Infrastructure already prepared.")
		return nil
	}
	p, err := infrastructureParams(s, o)
	if err != nil {
		return err
	}
	resources, err := tc.GetARMResourcesClientFactory(ctx)
	if err != nil {
		return err
	}
	groups := resources.NewResourceGroupsClient()
	rg, err := groups.Get(ctx, s.ResourceGroup, nil)
	if err != nil && !isNotFound(err) {
		return err
	}
	if err == nil {
		if err := checkOwner(s, rg.Tags); err != nil {
			return err
		}
	} else {
		_, err = groups.CreateOrUpdate(ctx, s.ResourceGroup, armresources.ResourceGroup{Location: to.Ptr(s.Location), Tags: map[string]*string{ownerTag: to.Ptr(s.Owner)}}, nil)
		if err != nil {
			return err
		}
	}
	s.Cluster = p
	if err := saveState(o.stateFile, s); err != nil {
		return err
	}
	infra, err := compileBicep(ctx, "test/e2e-setup/bicep/modules/customer-infra.bicep")
	if err != nil {
		return err
	}
	fmt.Fprintln(os.Stderr, "Deploying customer networking and Key Vault into", s.ResourceGroup)
	dep, err := tc.CreateBicepTemplateAndWait(ctx, framework.WithTemplateFromBytes(infra), framework.WithDeploymentName("hcp-dev-infra"), framework.WithScope(framework.BicepDeploymentScopeResourceGroup), framework.WithClusterResourceGroup(s.ResourceGroup), framework.WithParameters(map[string]interface{}{"clusterName": p.ClusterName}))
	if err != nil {
		return err
	}
	p, err = framework.PopulateClusterParamsFromCustomerInfraDeployment20270201(p, dep)
	if err != nil {
		return err
	}
	s.Cluster = p
	if err := saveState(o.stateFile, s); err != nil {
		return err
	}
	identities, err := compileBicep(ctx, "test/e2e-setup/bicep/modules/managed-identities.bicep")
	if err != nil {
		return err
	}
	fmt.Fprintln(os.Stderr, "Deploying managed identities and role assignments")
	dep, err = tc.DeployManagedIdentities(ctx, p.ClusterName, framework.RBACScopeResourceGroup, framework.WithTemplateFromBytes(identities), framework.WithDeploymentName("hcp-dev-mi-"+s.Owner[:8]), framework.WithClusterResourceGroup(s.ResourceGroup), framework.WithParameters(identityParameters(p)))
	if err != nil {
		return err
	}
	s.Cluster, err = framework.PopulateClusterParamsFromManagedIdentitiesDeployment20270201(p, dep)
	if err != nil {
		return err
	}
	if autoNodeEnabled(s.Cluster) {
		if err := validateAutoNodeIdentity(s.Cluster); err != nil {
			return err
		}
	}
	s.InfrastructureReady = true
	return saveState(o.stateFile, s)
}

func validateFrontend(address string) error {
	u, err := url.Parse(address)
	if err != nil {
		return err
	}
	if u.Scheme != "http" || (u.Hostname() != "localhost" && u.Hostname() != "127.0.0.1" && u.Hostname() != "::1") || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path != "" {
		return fmt.Errorf("frontend must be a loopback HTTP port-forward URL, e.g. http://localhost:8443")
	}
	return nil
}

func checkOwner(s *state, tags map[string]*string) error {
	if s.Owner == "" || tags[ownerTag] == nil || *tags[ownerTag] != s.Owner {
		return fmt.Errorf("refusing infrastructure mutation/cleanup: resource group %q does not carry this state's ownership tag", s.ResourceGroup)
	}
	return nil
}

func isNotFound(err error) bool {
	var response *azcore.ResponseError
	return errors.As(err, &response) && response.StatusCode == 404
}

func azJSON(ctx context.Context, target any, args ...string) error {
	cmd := exec.CommandContext(ctx, "az", append(args, "--output", "json")...)
	cmd.Stderr = os.Stderr
	data, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("az %s: %w", strings.Join(args, " "), err)
	}
	return json.Unmarshal(data, target)
}

func compileBicep(ctx context.Context, path string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "az", "bicep", "build", "--file", path, "--stdout")
	cmd.Stderr = os.Stderr
	return cmd.Output()
}

// registerSubscription adapts .e2e-local/setup in test/E2ELocal.mk.
// Only the local frontend receives this development subscription registration.
func registerSubscription(ctx context.Context, s *state) error {
	body, _ := json.Marshal(map[string]any{"state": "Registered", "registrationDate": "now", "properties": map[string]any{"tenantId": s.TenantID, "registeredFeatures": []map[string]string{{"name": "Microsoft.RedHatOpenShift/ExperimentalReleaseFeatures", "state": "Registered"}}}})
	// curl deliberately targets the local development frontend, not Azure ARM.
	cmd := exec.CommandContext(ctx, "curl", "--fail-with-body", "--silent", "--show-error", "--request", "PUT", "--header", "Content-Type: application/json", "--data-binary", "@-", s.Frontend+"/subscriptions/"+s.SubscriptionID+"?api-version=2.0")
	cmd.Stdin = strings.NewReader(string(body))
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	return cmd.Run()
}

func readJSON(path string, target any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, target)
}

func printJSON(value any) error {
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	return encoder.Encode(value)
}

func saveState(path string, s *state) error {
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".hcp-dev-state-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(append(data, '\n')); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
