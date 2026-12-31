# auto-resizer

[![Tests](https://github.com/MishoSherma14/auto-resizer/actions/workflows/test.yml/badge.svg)](https://github.com/MishoSherma14/auto-resizer/actions/workflows/test.yml)
[![E2E Tests](https://github.com/MishoSherma14/auto-resizer/actions/workflows/test-e2e.yml/badge.svg)](https://github.com/MishoSherma14/auto-resizer/actions/workflows/test-e2e.yml)

A Kubernetes controller that changes the CPU and memory of running pods in place, without restarting them, through the `pods/resize` subresource. Deployments and ReplicaSets are never modified. It needs neither VPA nor Prometheus.

It works on its own and alongside your HPAs, in this order:

1. The HPA adds pods, up to its maximum.
2. At that maximum, the controller makes the pods larger.
3. When the nodes have no more room for them, it raises the HPA's maximum, one replica at a time, so that new pods can go to other nodes.
4. When a workload has more than it needs, it takes the surplus back.

There are no fixed size or replica limits: a workload gets what it needs, as long as the cluster has it. Growth never uses the last 10% of a node, and growth that does not help is stopped or taken back, so that one workload does not harm the others.

**Status: stage 1 (MVP).** The webhook and eviction exist only for [containers that cannot start](#containers-that-are-oomkilled-at-startup). Starting every pod at its learned size (stage 2), moving pods off full nodes and Slack notifications (stage 3) do not exist yet.

To see first which of your manifests ask for too little or too much, without changing anything, use [workload profiles](#workload-profiles) in `DryRun`.

## Requirements

- Kubernetes 1.33+ (in-place resize). On 1.33 the API rejects lowering a memory limit: growth works, while attempts to shrink show up as errors in the log.
- metrics-server.

## Installation

**The controller starts resizing pods as soon as it is installed.** Try it on a test cluster first, or limit it with `--set "policy.spec.includeNamespaces={my-namespace}"`. The image and chart are available once the first [release](https://github.com/MishoSherma14/auto-resizer/releases) is published.

```bash
helm install auto-resizer oci://ghcr.io/mishosherma14/charts/auto-resizer --namespace auto-resizer --create-namespace
```

Every change and its reason is logged:

```bash
kubectl logs -n auto-resizer -l app.kubernetes.io/instance=auto-resizer -f
```

To only log what it would do, without changing anything:

```bash
helm upgrade auto-resizer oci://ghcr.io/mishosherma14/charts/auto-resizer --namespace auto-resizer --reuse-values --set policy.spec.mode=DryRun
```

Pin a version with `--version`. To remove the controller:

```bash
helm uninstall auto-resizer --namespace auto-resizer
```

Uninstalling stops the controller. Pods keep their current size until they are recreated, and an HPA maximum that was raised stays raised: its previous value is in the annotation `autoscale.example.io/original-max-replicas`. Helm neither upgrades nor deletes the CRD.

### Upgrading from 0.2.0 or later

Helm neither upgrades CRDs nor adds new ones to an existing installation. Apply both first:

```bash
kubectl apply --server-side --force-conflicts -f https://raw.githubusercontent.com/MishoSherma14/auto-resizer/HEAD/charts/auto-resizer/crds/autoscale.example.io_clusterautoresizes.yaml
```

```bash
kubectl apply --server-side --force-conflicts -f https://raw.githubusercontent.com/MishoSherma14/auto-resizer/HEAD/charts/auto-resizer/crds/autoscale.example.io_workloadprofiles.yaml
```

Without the second one resizing works, but there are no workload profiles. Argo CD applies both by itself.

```bash
helm upgrade auto-resizer oci://ghcr.io/mishosherma14/charts/auto-resizer --namespace auto-resizer --reset-then-reuse-values
```

Use `--reset-then-reuse-values` rather than `--reuse-values`, which leaves out the settings that are new in this version.

### Upgrading from 0.1.0

0.1.0 had mandatory caps. Apply both CRDs as above, and do not reuse the old values, which contain the caps:

```bash
helm upgrade auto-resizer oci://ghcr.io/mishosherma14/charts/auto-resizer --namespace auto-resizer --reset-values
```

## Configuration

The chart creates one cluster-wide `ClusterAutoResize` object named `default` from `policy.spec`:

| Field | Default | Meaning |
|---|---|---|
| `mode` | `Resize` | `Resize` acts, `DryRun` only logs |
| `targetUtilization` | `80` | Percent of the request above which a pod grows (50 to 95) |
| `scaleUpAfter` | `30s` | How long CPU must stay above the target while the pods still cope. Urgent cases do not wait |
| `scaleDownAfter` | `30m` | How long usage must stay below 40% before each shrink step |
| `maxPerPod` | none | Optional cap on one pod, summed over its containers, for example `{cpu: "4", memory: 8Gi}` |
| `maxGrowthFactor` | none | Optional cap on a request, as a multiple of its manifest value |
| `maxReplicasFactor` | none | Optional cap on an HPA's `maxReplicas`, as a multiple of its original value. `1` leaves HPAs alone |
| `nodeReservePercent` | `10` | Share of each node that growth never takes (0 to 50). See [Protecting other workloads](#protecting-other-workloads) |
| `optimize.enabled` | `true` | Lower oversized requests below the manifest. Off if `optimize` is omitted from an object you create yourself |
| `optimize.window` | `24h` | Usage history needed first. Its highest usage decides the size |
| `optimize.minimum` | `cpu: 10m`, `memory: 32Mi` | The least a request may be lowered to |
| `profileDays` | `14` | Days of usage history in the [workload profiles](#workload-profiles) (0 to 60). `0` turns them off |
| `includeNamespaces` | `[]` | When not empty, only these namespaces are managed |
| `excludeNamespaces` | `[kube-system]` | Namespaces that are never touched |

The image, replicas, resources and scheduling settings are in [values.yaml](charts/auto-resizer/values.yaml).

## Workload profiles

For every Deployment it manages, the controller keeps a `WorkloadProfile` object with the same name. It compares what the manifest asks for with what the pods really used, also in `DryRun`:

```bash
kubectl get workloadprofiles -A
```

```text
NAMESPACE  NAME         STATUS     CPU REQ  CPU PEAK  CPU SUGGESTED  MEM REQ  MEM PEAK  MEM SUGGESTED  DAYS
shop       api-gateway  Risk       500m     1400m     2100m          512Mi    300Mi     512Mi          14
shop       billing      Oversized  2        150m      230m           1Gi      210Mi     315Mi          14
shop       auth         OK         300m     200m      300m           256Mi    160Mi     256Mi          14
```

| Status | Meaning |
|---|---|
| `Risk` | Usage was clearly above the request (more than 20m or 16Mi), reached 90% of a limit, or a container was OOMKilled. Shown without waiting for a week of history |
| `NoRequest` | The manifest has no request, so nothing is reserved for the workload |
| `Oversized` | The request is at least 1.5 times the suggestion, and lowering it frees at least 50m or 64Mi per pod |
| `Learning` | Less than 7 days of history. No risk so far, but it is too early to say that the request is too large |
| `OK` | The request fits |

The reason of a risk, suggested limits, each container and each day are in the object: `kubectl describe workloadprofile <name>`.

- The figures are per pod, for the busiest one, summed over its containers. CPU peaks are averages over five minutes, so that a moment's burst does not count; the first one takes 5 to 10 minutes. Memory peaks are single samples.
- The suggestion is `peak / target × 1.2`, like for [optimization](#optimization).
- A peak at a limit shows only that the need is at least that high. After raising the limit, look again.
- The history survives rollouts and controller restarts, except for up to the last 10 minutes. It is deleted together with the Deployment.
- Load that is rarer than `profileDays` is not seen.
- **Profiles only advise.** Resizing does not use them yet: optimization has its own, shorter history. Nothing changes your manifests.

## Rules

Utilization is a percentage of the pod's current request. The cluster is evaluated every 5 seconds. Decisions follow resources, not traffic: CPU and memory exist for every pod and show directly that it is short of something.

| Condition | Action |
|---|---|
| CPU > 80%, HPA below its maximum | Nothing, the HPA scales out |
| CPU > 80%, HPA at its maximum | At once: request = average usage / 0.8, on every pod of the workload |
| CPU > 80%, no CPU-based HPA | The same, after 30 seconds, or at once if usage reaches the request |
| No pod can get more CPU for 30 seconds, because its node is full or an optional cap is reached, and the HPA is at its maximum | `maxReplicas` + 1, once the previous replica is running |
| Replicas back at the original maximum or below for 30 minutes | `maxReplicas` returns to its original value |
| Memory > 80% | That pod only, immediately: usage / 0.8, but at least +25% |
| Container was OOMKilled | At once, even without metrics: request and limit +50%. Its memory does not shrink for 24 hours |
| Container was OOMKilled, but its limit cannot be raised by at least 10% | Nothing, until there is room (`NodeFull`) or a higher cap (`AtCap`). If it is killed at startup, [a new pod](#containers-that-are-oomkilled-at-startup) may find room on another node |
| Still OOMKilled after three raises, and no sign that they took effect | Memory goes back to its size before the first raise, and is left alone until the container has run for 10 minutes |
| A quarter more replicas, but the CPU usage per pod did not drop | `maxReplicas` is not raised further, unless the load grows |
| < 40% for 30 minutes | −20%, then another 30 minutes. Not below the manifest, unless optimization shows less is enough |
| Metrics missing or older than 2 minutes | Nothing, and the timer starts over. An OOM kill is still answered |

- A pod never asks for more than its node has free (allocatable minus the requests of all pods on it), and leaves the node's reserve alone. If less is free than needed, it takes what there is.
- Limits grow with requests in the manifest's proportion, up to `maxPerPod` if it is set. A limit that is already higher is not reduced.
- The QoS class never changes: a Burstable pod's requests stop just short of its limits.
- The 30 seconds and 30 minutes are measured in metric sample time, so reading one sample twice is not evidence.
- The reaction time is mostly metrics-server's: a new sample arrives every 15 seconds with its usual manifest, every 60 seconds with `--metric-resolution=60s`. The resize itself is applied by the kubelet within moments.
- Timers are kept in memory. A restart or a leader change starts them over.

Example: 4 pods with a 500m request each use 800m while the HPA is at its maximum of 4. Every pod gets a 1000m request, and the HPA stays at 4.

## Protecting other workloads

- **Reserve.** 10% of every node (`nodeReservePercent`) is never given to growing pods, and `maxReplicas` is not raised when a new replica would fit only into the reserve (`ClusterFull`). Other pods can still be started or moved there. With a node autoscaler, which adds nodes only for pods that do not fit, set it to `0`.
- **Memory limits.** A raised memory limit never lets a pod use more than its request plus what is free on the node outside the reserve.
- **Did it help?** Memory raised for OOM kills is taken back if the kills go on (`GrowthDidNotHelp`). More replicas are no longer added if they do not lower the usage per pod (`ReplicasDidNotHelp`).

## Containers that are OOMKilled at startup

A container that dies within 10 seconds of every start cannot always be helped in place. Seen on Kubernetes 1.35.5: when it is resized between two crashes, the kubelet reports the new limit, but the pod's cgroup keeps the old one if nothing in the pod is running at that moment. Next to a running sidecar, raising memory in place did work. Otherwise the pod has to be replaced by one that starts with more memory:

1. After three raises in place that did not help, the controller records a size with 50% more memory in the status of the `ClusterAutoResize` object.
2. It evicts the pod. PodDisruptionBudgets are respected.
3. The ReplicaSet creates a new pod, and the webhook gives it the learned size. The Deployment and the ReplicaSet are not changed.
4. If the new pod dies the same way, the next size is tried, up to four times (about five times the manifest's memory). After that new pods start at the manifest's size again.

**No active session is cut.** A pod is evicted only while it is not ready, none of its containers is running, sidecars included, and it waits in `CrashLoopBackOff`. The eviction names the exact version of the pod that was judged, so the API server refuses it if anything has changed since. A pod whose sidecar still runs is therefore never replaced. Only one pod per workload is replaced at a time, and only if a node has room outside its reserve.

The size belongs to the ReplicaSet: a new rollout starts from its own manifest. If the webhook cannot be reached, pods start with the manifest's size (`failurePolicy: Ignore`). A ResourceQuota that is too small for the learned size keeps the new pod from being created. `--set webhook.enabled=false` turns all of this off. The Kustomize manifests do not include it.

The controller makes the webhook's certificate itself and keeps it in the Secret `auto-resizer-webhook-cert`. The chart leaves that Secret and the `caBundle` empty, so nothing changes from one rendering to the next, for example with Argo CD.

## Optimization

When a manifest asks for too much, the controller lowers the request below it, based on what the workload really used:

1. It records the highest usage of the busiest pod over the last 24 hours (`optimize.window`).
2. The goal is `peak / target × 1.2`. With a target of 80% that is the peak plus 50%. If the HPA has a lower target, that one is used, so that a smaller request does not cause extra replicas.
3. While the request is more than 10% above the goal, it drops by 20% every 30 minutes.

Example: a 1000m request whose peak is 100m goes down in steps to about 150m.

- Only requests go below the manifest. They are what reserves node capacity. Limits stay, so this causes neither throttling nor OOM kills by itself.
- Under load the request grows again by the normal rules.
- The history must be uninterrupted and is kept in memory per ReplicaSet. A controller restart, a leader change, or a new rollout of the workload starts it over.
- Load that comes less often than the window, such as a weekly job, is not seen. Use a longer window, for example `168h`.
- Containers whose limit equals the request, including all Guaranteed pods, are not optimized (`LimitEqualsRequest`), because their limit would have to drop too.
- Changing `optimize.enabled` to `false` does not raise requests that were already lowered. Recreating the pods does.

## HPA maximum

A raised maximum is recorded in annotations on the HPA. If someone else then changes `maxReplicas`, for example Argo CD or Flux syncing from Git, the controller leaves that HPA alone for 30 minutes (`HPAChangedElsewhere`) and then takes the new value as the original. To let it work with Argo CD, add `/spec/maxReplicas` to `ignoreDifferences`. `minReplicas` is never changed.

More replicas also mean more connections to databases and other backends. Set `maxReplicasFactor: 1` where that matters.

## What is not managed

The reason is logged once:

- `NoManifestRequest`: the container has no request (or limit) in the manifest. This includes sidecars injected by webhooks and values that come from a LimitRange.
- `ResizeWouldRestart`: the container has `resizePolicy: RestartContainer`.
- `ResizePending`: the node has no room. The pod does not grow further until the previous resize is applied.
- `NodeFull`: the node has no room for the growth the pod needs.
- `GrowthDidNotHelp`, `ReplicasDidNotHelp`, `ClusterFull`: see [Protecting other workloads](#protecting-other-workloads).
- `AtCap`: an optional cap, `maxPerPod` or `maxGrowthFactor`, is reached.

- `ReplicasAtCap`: no pod can get more CPU and the optional `maxReplicasFactor` is reached.

Cluster components are never touched: `kube-system` (API server, etcd, scheduler, DNS), `kube-public`, `kube-node-lease`, and in any namespace the pods with a `system-cluster-critical` or `system-node-critical` priority class. Other infrastructure, such as ingress or monitoring, is managed like any workload unless you exclude its namespace.

Also skipped: pods with pod-level resources, StatefulSets and DaemonSets.

To opt a workload out, annotate its Deployment with `autoscale.example.io/enabled: "false"`. To opt back in, change the value to `"true"`. Removing the annotation is not enough, because the Deployment controller does not remove it from the ReplicaSet.

## Known limitations

- **A memory leak looks like load.** Without `maxPerPod` or `maxGrowthFactor`, a leaking container keeps growing until only the reserve of its node is left. Set a cap for workloads you do not trust.
- A bigger pod does not help an application that cannot use it, such as a single-threaded one that already fills one core.
- Growing workloads can make a node autoscaler add nodes. Set limits on cost there.

- A sudden memory spike can kill a container before any metric shows it. The controller raises its memory right after the first kill, but cannot prevent that kill. If the need is much larger, it takes several restarts, slowed down by the kubelet's crash-loop back-off.
- CPU shortage can fail a liveness probe within seconds of a load spike, before a new metrics sample arrives. Give liveness probes some slack.
- Some runtimes fix their size at startup. A JVM, for example, does not extend its maximum heap when the container gets more memory.
- A new pod starts at its manifest size and is resized only after it shows load. The stage 2 webhook will change that.
- When a node is full, a pod on it stops growing. With an HPA new replicas take the load; without one, nothing moves the pod to another node before stage 3.

- A container that needs more than about five times its manifest's memory at startup is not rescued. The controller gives up and frees the memory; raise it in the manifest.

## Troubleshooting

| Symptom | Cause |
|---|---|
| `helm install` reports `unauthorized` or `denied` | The packages on ghcr.io are private, or no release exists yet |
| `Reading metrics.k8s.io failed` in the log | metrics-server is missing or not ready. Until it is back, only OOM kills are acted on. Check with `kubectl top pods -A` |
| `Resize rejected` in the log | The API server refused the change; the message says why, for example a ResourceQuota |
| Pods do not change | The mode is `DryRun`, the namespace is not included, or the log names one of the reasons under "What is not managed" |

## Releasing

Pushing a tag such as `v0.1.0`, or creating a [release](https://github.com/MishoSherma14/auto-resizer/releases/new) with that new tag on GitHub, runs the tests and publishes the image (amd64 and arm64) and the chart.

## Development

- `internal/decision`: the rules, a pure package without a Kubernetes client.
- `internal/profile`: the workload profiles, also without a Kubernetes client.
- `internal/controller`: reads the cluster and sends the patches.
- `charts/auto-resizer`: the Helm chart. `make manifests` copies the generated CRD and RBAC rules into it.
- `make test`: unit and envtest tests. `make test-e2e`: kind with metrics-server.
