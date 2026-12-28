# Kubernetes Deployment

Install CubeSandbox (control plane + compute plane) with a Helm Chart on an existing Kubernetes cluster.

::: tip Difference from the “one-click script” deployment
This is the **native K8s path**: components run in the cluster and are managed by Helm. If you only have a single physical machine and do not plan to use K8s, see [Bare-Metal Deployment](../bare-metal-deploy.md) or [Quick Start](../quickstart.md) instead.
:::

::: tip Selection and upgrade notes
Kubernetes deployment is generally available. See the [Production Deployment Selection Guide](../deployment-selection.md) to compare full Kubernetes with hybrid deployment.

- **Upgrade impact**: Updating compute-node runtime images, the Big Pod template, or storage Pods defaults to `pause-resume` (active connections reset and clients must reconnect). Batched canary upgrades are recommended; see [Upgrade](./upgrade.md).
- **Networking mode**: Pod networking (`cubeNode.hostNetwork: false`) is the default and recommended mode. Before enabling `hostNetwork: true`, validate compatibility with your CNI / PSA in a test cluster; see [cube-node networking](./install.md#_8-3-cube-node-networking-and-pod-recreation).
:::

## Docs navigation

| Doc | Contents |
| --- | --- |
| [Helm Install](./install.md) | Full steps from cluster readiness to verification (recommended main path) |
| [Architecture](./architecture.md) | Chart component layers, per-node StatefulSets, startup order, and data flows |
| [Upgrade](./upgrade.md) | Rolling upgrades for control plane; batched blue-green / canary rolling upgrades recommended for compute nodes |
| [FAQ](./faq.md) | Troubleshooting for install, scheduling, PVM, Proxy, Egress, and upgrades |

## Install order (required reading)

```text
① Cluster ready
    ↓
② Label nodes (and role taints)
    ↓
③ Prepare values
    ↓
④ helm upgrade --install
    ↓
⑤ Verify
```

The control plane uses native Deployments. The Operator manages the Big Pod and enabled node preparation, storage, and telemetry workloads as per-node StatefulSets. Install needs only standard Kubernetes and Helm.


## Tested environments

CubeSandbox has been verified on Tencent Cloud TKE, Kubernetes, and K3s. Tencent Cloud TKE uses VPC-CNI as the CNI plugin; the other two environments use Flannel.

| Environment | CNI plugin |
| --- | --- |
| Tencent Cloud TKE | VPC-CNI |
| Kubernetes | Flannel |
| K3s | Flannel |


Next → [Helm Install](./install.md)
