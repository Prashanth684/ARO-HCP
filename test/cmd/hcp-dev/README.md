# Staged personal-environment HCP creation

`demo/hcp-dev.sh` creates customer infrastructure, an HCP cluster, and optional
regular worker pools as separate steps. It calls the existing test framework
without registering Ginkgo cleanup hooks. Resources remain until you explicitly
clean them up.

The helper now uses the **2027-02-01 API** for cluster and node-pool operations.
The deployed personal frontend must serve that version. Existing schema-1 state
files can still be read; clusters created through an older API can be accessed
through the new version. An existing non-AutoNode state cannot be switched to
AutoNode because its infrastructure was prepared without the required role
assignments; start with a separate state file.

Run all commands below from the repository root. Each `demo/hcp-dev.sh` command
uses `go run`, so it rebuilds changed code automatically. It can take a while on
the first invocation. For repeated use, build the command once:

```bash
go build -o /tmp/hcp-dev ./test/cmd/hcp-dev
# Then substitute /tmp/hcp-dev for ./demo/hcp-dev.sh below.
```

## Before creating the HCP

First deploy the AutoNode implementation branch to your personal environment.
That is separate from creating the HCP. The PR #7542 branch has the Karpenter
operator/provider and supporting component image overrides for this experiment.
The environment must be able to pull those images.

Use the intended Azure account and subscription. The helper uses Azure ARM for
customer infrastructure and calls your local frontend for HCP operations.

Start a port-forward in another terminal and leave it running:

```bash
make infra.svc.aks.kubeconfig DEPLOY_ENV=pers
export KUBECONFIG="$(make infra.svc.aks.kubeconfigfile DEPLOY_ENV=pers)"
kubectl -n aro-hcp port-forward svc/aro-hcp-frontend 8443:8443
```

The helper does not start port-forwarding itself. It does register the
`ExperimentalReleaseFeatures` subscription feature with that personal frontend
before submitting the cluster request; it does not register an experimental
feature with public Azure ARM.

## 1. Prepare infrastructure with AutoNode enabled

In your working terminal:

```bash
state="$PWD/_artifacts/autonode-manual/state.json"

./demo/hcp-dev.sh create-infra \
  --state "$state" \
  --cluster autonode-manual \
  --location westus3 \
  --autonode
```

Replace the location with your personal environment's region. This creates
customer networking, Key Vault, and managed identities. The AutoNode identity
and its role assignments are included. It creates no HCP and no worker nodes.

AutoNode defaults to OpenShift **4.22** and the temporary compatible CPO image
used by this branch's AutoNode E2E tests. A different OpenShift release line
requires a compatible explicit override when preparing infrastructure:

```bash
CPO_IMAGE_OVERRIDE='<compatible-image-reference>' \
  ./demo/hcp-dev.sh create-infra \
    --state '<new-state-file>' --cluster '<new-cluster-name>' \
    --location '<region>' --autonode --version '<release-line>'
```

`--version` selects the OpenShift release, not the ARM API version. The selected
CPO override is saved in the cluster's request tags. The helper rejects an
OpenShift version below 4.22 and using its built-in 4.22 CPO pin for another
release line.

## 2. Inspect and create the workerless HCP

Preview the serialized request without calling Azure or the frontend:

```bash
./demo/hcp-dev.sh create-cluster --state "$state" --dry-run \
  > _artifacts/autonode-manual/cluster.json

jq '.properties.autoNode,
    .properties.platform.operatorsAuthentication.userAssignedIdentities.dataPlaneOperators' \
  _artifacts/autonode-manual/cluster.json
```

Expect `autoNode.mode` to be `Enabled` and an `autonode` identity entry.
The preview needs the state produced by `create-infra` but does not need Azure
credentials or a running port-forward.

Create the HCP and wait for the operation:

```bash
./demo/hcp-dev.sh create-cluster --state "$state"
./demo/hcp-dev.sh show-cluster --state "$state"
```

You can pass `--file <edited-request.json>` to `create-cluster`. The helper
checks that an edited AutoNode request retains enablement, its operator
identity, and a compatible CPO image. AutoNode cannot be enabled just by editing
a request from infrastructure prepared without `--autonode`.

This step creates **no regular worker pool**, no Karpenter NodePool, and no
test workload. It verifies the created cluster reports AutoNode as enabled.

## 3. Access the hosted cluster

Obtain the hosted cluster's admin kubeconfig using your usual access procedure.
The helper does not add a separate credential-management command. Use the
**guest** kubeconfig, not the service or management AKS kubeconfig:

```bash
export KUBECONFIG='<path-to-your-hosted-cluster-kubeconfig>'
oc get nodes
oc get crd openshiftazurenodeclasses.karpenter.hypershift.openshift.io
oc get crd nodepools.karpenter.sh nodeclaims.karpenter.sh
```

At this point there should be no guest worker nodes. Some guest operators or
workloads can be Pending until capacity is available. Keep the frontend
port-forward terminal using its service-cluster kubeconfig; the working
terminal now uses the hosted cluster's kubeconfig.

## 4. Configure Karpenter manually

Create the branch-specific NodeClass first:

```bash
oc apply -f - <<'YAML'
apiVersion: karpenter.hypershift.openshift.io/v1alpha1
kind: OpenShiftAzureNodeClass
metadata:
  name: manual
spec:
  osDiskSizeGiB: 128
YAML

oc wait --for=condition=Ready openshiftazurenodeclass/manual --timeout=5m
oc get aksnodeclass manual
```

The operator creates/populates the corresponding `AKSNodeClass` from the
OpenShift ignition configuration. Do not manually replace the operator-owned
`AKSNodeClass` with a generic upstream example.

Then create the Karpenter NodePool. Check Azure VM SKU availability and quota
for your region; change the instance types below if necessary.

```bash
oc apply -f - <<'YAML'
apiVersion: karpenter.sh/v1
kind: NodePool
metadata:
  name: manual
spec:
  limits:
    cpu: '16'
  disruption:
    consolidateAfter: Never
  template:
    metadata:
      labels:
        autonode: 'true'
        node-role.kubernetes.io/worker: ''
    spec:
      nodeClassRef:
        group: karpenter.azure.com
        kind: AKSNodeClass
        name: manual
      requirements:
        - key: kubernetes.io/arch
          operator: In
          values: [amd64]
        - key: kubernetes.io/os
          operator: In
          values: [linux]
        - key: karpenter.sh/capacity-type
          operator: In
          values: [on-demand]
        - key: node.kubernetes.io/instance-type
          operator: In
          values: [Standard_D4s_v3, Standard_D4s_v5]
YAML
```

This `karpenter.sh/v1` NodePool is a Kubernetes provisioning policy. It is not an
ARO ARM node-pool resource, and creating it does not specify a worker replica
count. Pending guest infrastructure pods may already create demand as soon as
the pool becomes usable, even before you deploy your own workload.

## 5. Create scheduling demand and watch workers appear

```bash
oc create namespace autonode-manual
oc apply -n autonode-manual -f - <<'YAML'
apiVersion: apps/v1
kind: Deployment
metadata:
  name: demand
spec:
  replicas: 1
  selector:
    matchLabels:
      app: demand
  template:
    metadata:
      labels:
        app: demand
    spec:
      nodeSelector:
        karpenter.sh/nodepool: manual
      containers:
        - name: pause
          image: quay.io/openshift/origin-pod:4.22.0
          resources:
            requests:
              cpu: 100m
              memory: 64Mi
YAML

oc get nodeclaims -w
# In another terminal using the hosted cluster kubeconfig:
oc get nodes -w
oc get pods -n autonode-manual -o wide
```

A NodeClaim should lead to an Azure VM and a Ready guest node, allowing the
workload to schedule. This small workload may fit a node already provisioned
for guest infrastructure; it does not guarantee an additional node each time.
Use workload resource requests or multiple replicas with placement constraints
if you later want to test further scale-out.

If provisioning fails, inspect `oc describe nodeclaim <name>`, the NodeClass
conditions, and guest events. Control-plane component pods run on the
management cluster and require that cluster's separate kubeconfig to inspect.

## Cleanup and optional regular workers

Nothing is automatically deleted at command exit. To delete everything owned
by this helper state, keep the frontend reachable and run:

```bash
./demo/hcp-dev.sh cleanup --state "$state"
```

This deletes HCP resources first and then the helper-owned customer resource
group. It does not delete the personal service/management environment.

You can still explicitly create a regular ARO worker pool with
`create-nodepool`. Pass `--version` with a full worker release compatible with
the installed control plane; the generic worker defaults need not match this
experiment's 4.22 control plane. Regular workers are optional for the initial
zero-worker experiment.
With only Karpenter workers, infrastructure pods may prevent draining the last
node; the branch's E2E test creates regular workers to make its later
deprovisioning check reliable. This manual NodePool disables consolidation to
keep the experiment stable; it is not a production autoscaling policy.
