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

// hcp-dev creates personal-frontend resources in separate, resumable steps.
// The lifecycle follows test/e2e/cluster_create_hypershift_presubmit.go;
// command handling and persistent state are specific to this helper.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/go-logr/logr"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"

	"github.com/Azure/ARO-HCP/test/util/framework"
)

type options struct {
	stateFile, cluster, location, frontend, version, name, vmSize, input string
	replicas                                                             int
	timeout                                                              time.Duration
	dryRun                                                               bool
	autoNode                                                             bool
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "hcp-dev:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: hcp-dev <create-infra|create-cluster|create-nodepool|show-cluster|show-nodepool|delete-nodepool|cleanup|state> [flags]; use <command> --help")
	}
	command := args[0]
	valid := map[string]bool{"create-infra": true, "create-cluster": true, "create-nodepool": true, "show-cluster": true, "show-nodepool": true, "delete-nodepool": true, "cleanup": true, "state": true}
	if !valid[command] {
		return fmt.Errorf("unknown command %q", command)
	}
	var o options
	f := flag.NewFlagSet(command, flag.ContinueOnError)
	f.StringVar(&o.stateFile, "state", "_artifacts/hcp-dev/state.json", "persistent state file; use a separate file per cluster")
	f.StringVar(&o.cluster, "cluster", "", "cluster name (create-infra)")
	f.StringVar(&o.location, "location", os.Getenv("LOCATION"), "personal deployment region (required for initialization)")
	f.StringVar(&o.frontend, "frontend", "http://localhost:8443", "port-forwarded personal frontend (initialization only)")
	f.StringVar(&o.version, "version", "", "control-plane release line or exact node-pool release")
	f.StringVar(&o.name, "name", "workers", "node-pool name")
	f.StringVar(&o.vmSize, "vm-size", "Standard_D8s_v3", "node-pool VM size; check regional availability/quota")
	f.IntVar(&o.replicas, "replicas", 2, "node-pool replicas")
	f.StringVar(&o.input, "file", "", "editable ARM resource JSON for create-cluster/create-nodepool")
	f.DurationVar(&o.timeout, "timeout", 90*time.Minute, "overall command timeout")
	f.BoolVar(&o.dryRun, "dry-run", false, "print a create-cluster/create-nodepool ARM request without submitting it")
	f.BoolVar(&o.autoNode, "autonode", false, "enable AutoNode when preparing new infrastructure (create-infra only; defaults OpenShift to 4.22)")
	if err := f.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if f.NArg() != 0 {
		return fmt.Errorf("unexpected arguments: %v", f.Args())
	}
	if o.timeout <= 0 {
		return fmt.Errorf("timeout must be positive")
	}
	if o.dryRun && command != "create-cluster" && command != "create-nodepool" {
		return fmt.Errorf("--dry-run applies only to create-cluster and create-nodepool")
	}
	if o.autoNode && command != "create-infra" {
		return fmt.Errorf("--autonode must be selected during create-infra so its identity and role assignments are provisioned")
	}

	ctx, cancel := context.WithTimeout(ctx, o.timeout)
	defer cancel()
	unlock, err := lockState(o.stateFile)
	if err != nil {
		return err
	}
	defer unlock()

	s, err := loadState(ctx, o, command == "create-infra")
	if err != nil {
		return err
	}
	if command == "state" {
		return printJSON(s)
	}
	if s.Owner == "" {
		return fmt.Errorf("state has no helper ownership marker; only helper-created infrastructure is supported")
	}
	if s.Cleaned {
		if command == "cleanup" {
			fmt.Fprintln(os.Stderr, "Already cleaned.")
			return nil
		}
		return fmt.Errorf("state is marked cleaned; use a new state file")
	}
	// Inspect saved cluster requests without Azure credentials or subscription mutation.
	if command == "create-cluster" && o.dryRun {
		_, body, err := clusterRequest(s, o)
		if err != nil {
			return err
		}
		return printJSON(body)
	}
	if command == "cleanup" {
		fmt.Fprintf(os.Stderr, "Target subscription: %s\nFrontend: %s\nCluster: %s/%s\n", s.SubscriptionID, s.Frontend, s.ResourceGroup, s.Cluster.ClusterName)
		fmt.Fprintln(os.Stderr, "Delete all RP clusters in this helper-owned customer group, then the customer group using standard framework cleanup.")
	}
	for key, value := range map[string]string{"AROHCP_ENV": "development", "LOCATION": s.Location, "CUSTOMER_SUBSCRIPTION": s.SubscriptionName, "AZURE_TENANT_ID": s.TenantID, "FRONTEND_ADDRESS": s.Frontend} {
		if err := os.Setenv(key, value); err != nil {
			return err
		}
	}
	tc, err := framework.NewDevelopmentContext()
	if err != nil {
		return err
	}
	subID, err := tc.SubscriptionID(ctx)
	if err != nil {
		return err
	}
	if !strings.EqualFold(subID, s.SubscriptionID) {
		return fmt.Errorf("resolved subscription differs from saved subscription")
	}
	if command == "create-infra" {
		return createInfrastructure(ctx, tc, o, s)
	}
	// All operations use the 2027 API, including reads of clusters created by
	// older helper versions. Only this API exposes the typed AutoNode field.
	if command == "create-cluster" {
		p, body, err := clusterRequest(s, o)
		if err != nil {
			return err
		}
		s.Cluster = p
		if err := saveState(o.stateFile, s); err != nil {
			return err
		}
		if err := registerSubscription(ctx, s); err != nil {
			return err
		}
		factory, err := tc.Get20270201ClientFactory(ctx)
		if err != nil {
			return err
		}
		created, err := framework.CreateHCPClusterAndWait20270201(ctx, logr.Discard(), factory.NewHcpOpenShiftClustersClient(), s.ResourceGroup, p.ClusterName, body, o.timeout)
		if err != nil {
			return err
		}
		if autoNodeEnabled(p) && (created == nil || created.Properties == nil || !autoNodeModeEnabled(created.Properties.AutoNode)) {
			return fmt.Errorf("cluster was created but AutoNode did not round-trip as Enabled; check ExperimentalReleaseFeatures registration and the deployed frontend")
		}
		fmt.Fprintln(os.Stderr, "Cluster created. No worker node pool was created; obtain the guest kubeconfig to continue manually.")
		return nil
	}
	factory, err := tc.Get20270201ClientFactory(ctx)
	if err != nil {
		return err
	}
	switch command {
	case "show-cluster":
		resp, err := factory.NewHcpOpenShiftClustersClient().Get(ctx, s.ResourceGroup, s.Cluster.ClusterName, nil)
		if err != nil {
			return err
		}
		return printJSON(resp.HcpOpenShiftCluster)
	case "show-nodepool":
		resp, err := factory.NewNodePoolsClient().Get(ctx, s.ResourceGroup, s.Cluster.ClusterName, o.name, nil)
		if err != nil {
			return err
		}
		return printJSON(resp.NodePool)
	case "create-nodepool":
		// Same builder and SDK poller used by CreateNodePoolFromParam20270201.
		if o.replicas < 0 || int64(o.replicas) > 2147483647 {
			return fmt.Errorf("replicas must be a nonnegative int32")
		}
		p := framework.NewDefaultNodePoolParams20270201()
		p.NodePoolName, p.ClusterName, p.VMSize, p.Replicas = o.name, s.Cluster.ClusterName, o.vmSize, int32(o.replicas)
		if o.version != "" {
			p.OpenshiftVersionId = o.version
		}
		body := framework.BuildNodePoolFromParams20270201(p, s.Location)
		if o.input != "" {
			if err := readJSON(o.input, &body); err != nil {
				return err
			}
		}
		if o.dryRun {
			return printJSON(body)
		}
		_, err := framework.CreateNodePoolAndWait20270201(ctx, factory.NewNodePoolsClient(), s.ResourceGroup, s.Cluster.ClusterName, o.name, body, o.timeout)
		return err
	case "delete-nodepool":
		poller, err := factory.NewNodePoolsClient().BeginDelete(ctx, s.ResourceGroup, s.Cluster.ClusterName, o.name, nil)
		if isNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
		_, err = poller.PollUntilDone(ctx, &runtime.PollUntilDoneOptions{Frequency: 10 * time.Second})
		return err
	case "cleanup":
		resources, err := tc.GetARMResourcesClientFactory(ctx)
		if err != nil {
			return err
		}
		rg, err := resources.NewResourceGroupsClient().Get(ctx, s.ResourceGroup, nil)
		if isNotFound(err) {
			return fmt.Errorf("customer Azure group is already absent; inspect remaining RP records before cleanup (the local SDK validates Azure group existence)")
		}
		if err != nil {
			return err
		}
		if err := checkOwner(s, rg.Tags); err != nil {
			return err
		}
		if err := registerSubscription(ctx, s); err != nil {
			return err
		}
		// Reuse the RP-first cleanup in test/util/framework/per_test_framework.go.
		if err := tc.CleanupResourceGroups(ctx, framework.CleanupResourceGroupsOptions{ResourceGroupNames: []string{s.ResourceGroup}, Timeout: o.timeout, CleanupWorkflow: framework.CleanupWorkflowStandard, Concurrency: 1}); err != nil {
			return err
		}
		s.Cleaned = true
		return saveState(o.stateFile, s)
	}
	return fmt.Errorf("unhandled command %q", command)
}
