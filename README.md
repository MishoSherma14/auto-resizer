# auto-resizer

[![Tests](https://github.com/MishoSherma14/auto-resizer/actions/workflows/test.yml/badge.svg)](https://github.com/MishoSherma14/auto-resizer/actions/workflows/test.yml)
[![E2E Tests](https://github.com/MishoSherma14/auto-resizer/actions/workflows/test-e2e.yml/badge.svg)](https://github.com/MishoSherma14/auto-resizer/actions/workflows/test-e2e.yml)

A Kubernetes controller that changes the CPU and memory of running pods in place, without restarting them, through the `pods/resize` subresource. Deployments, ReplicaSets and HPAs are never modified. It needs neither VPA nor Prometheus.

**Status: stage 1 (MVP).** The webhook (stage 2) and eviction and Slack notifications (stage 3) do not exist yet.

## Requirements

- Kubernetes 1.33+ (in-place resize). On 1.33 the API rejects lowering a memory limit: growth works, while attempts to shrink show up as errors in the log.
- metrics-server.

## Installation

Start on a test cluster. The image and chart are available once the first [release](https://github.com/MishoSherma14/auto-resizer/releases) is published.

```bash
helm install auto-resizer oci://ghcr.io/mishosherma14/charts/auto-resizer --namespace auto-resizer --create-namespace
```

The default mode is `DryRun`, which only logs what would be done:

```bash
kubectl logs -n auto-resizer -l app.kubernetes.io/instance=auto-resizer -f
```

When the decisions look right, switch to real resizes:

```bash
helm upgrade auto-resizer oci://ghcr.io/mishosherma14/charts/auto-resizer --namespace auto-resizer --reuse-values --set policy.spec.mode=Resize
```

Pin a version with `--version`. To remove the controller:

```bash
helm uninstall auto-resizer --namespace auto-resizer
```

Uninstalling stops the controller. Pods keep their current size until they are recreated. Helm neither upgrades nor deletes the CRD.

## Configuration

The chart creates one cluster-wide `ClusterAutoResize` object named `default` from `policy.spec`:

| Field | Default | Meaning |
|---|---|---|
| `mode` | `DryRun` | `DryRun` only logs, `Resize` acts |
| `targetUtilization` | `80` | Percent of the request above which a pod grows (50 to 95) |
| `scaleUpAfter` | `30s` | How long CPU must stay above the target. Memory does not wait |
| `scaleDownAfter` | `30m` | How long usage must stay below 40% before each shrink step |
| `maxPerPod` | `cpu: 4`, `memory: 8Gi` | The most one pod may get, summed over its containers |
| `maxGrowthFactor` | `4` | The most a request may grow, as a multiple of its manifest value |
| `optimize.enabled` | `true` | Lower oversized requests below the manifest. Off if `optimize` is omitted from an object you create yourself |
| `optimize.window` | `24h` | Usage history needed first. Its highest usage decides the size |
| `optimize.minimum` | `cpu: 10m`, `memory: 32Mi` | The least a request may be lowered to |
| `excludeNamespaces` | `[kube-system]` | Namespaces that are never touched |

`maxPerPod` and `maxGrowthFactor` are required when you create the object yourself. The image, replicas, resources and scheduling settings are in [values.yaml](charts/auto-resizer/values.yaml).

## Rules

Utilization is a percentage of the pod's current request. The cluster is evaluated every 15 seconds.

| Condition | Action |
|---|---|
| CPU > 80%, HPA below its maximum | Nothing, the HPA scales out |
| CPU > 80% for 30 seconds, HPA at its maximum or no CPU-based HPA | request = average usage / 0.8, on every pod of the workload |
| Memory > 80% | That pod only, immediately: usage / 0.8, but at least +25% |
| < 40% for 30 minutes | −20%, then another 30 minutes. Not below the manifest, unless optimization shows less is enough |
| Metrics missing or older than 2 minutes | Nothing, and the timer starts over |

- Limits grow with requests in the manifest's proportion, up to `maxPerPod`. A limit that is already higher is not reduced.
- The QoS class never changes: a Burstable pod's requests stop just short of its limits.
- The 30 seconds and 30 minutes are measured in metric sample time, so reading one sample twice is not evidence. With metrics-server at `--metric-resolution=60s` the CPU reaction takes about 60 seconds; at `15s` it takes about 30.
- Timers are kept in memory. A restart or a leader change starts them over.

Example: 4 pods with a 500m request each use 800m while the HPA is at its maximum of 4. After 30 seconds every pod gets a 1000m request, and the HPA stays at 4.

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

## What is not managed

The reason is logged once:

- `NoManifestRequest`: the container has no request (or limit) in the manifest. This includes sidecars injected by webhooks and values that come from a LimitRange.
- `ResizeWouldRestart`: the container has `resizePolicy: RestartContainer`.
- `ResizePending`: the node has no room. The pod does not grow further until the previous resize is applied.
- `AtCap`: `maxPerPod` or `maxGrowthFactor` is exhausted.

Also skipped: `kube-system` (always), pods with pod-level resources, StatefulSets and DaemonSets.

To opt a workload out, annotate its Deployment with `autoscale.example.io/enabled: "false"`. To opt back in, change the value to `"true"`. Removing the annotation is not enough, because the Deployment controller does not remove it from the ReplicaSet.

## Known limitations

- A container that is OOMKilled before metrics-server samples it has no metrics, so its memory is not raised.
- A new pod starts at its manifest size and is resized only after it shows load. The stage 2 webhook will change that.
- When a node is full, the resize waits (`ResizePending`). Nothing is evicted before stage 3.

## Troubleshooting

| Symptom | Cause |
|---|---|
| `helm install` reports `unauthorized` or `denied` | The packages on ghcr.io are private, or no release exists yet |
| `reading metrics.k8s.io` errors in the log | metrics-server is missing or not ready |
| `Resize rejected` in the log | The API server refused the change; the message says why, for example a ResourceQuota |
| Pods do not change | The mode is `DryRun`, or the log names one of the reasons under "What is not managed" |

## Releasing

Pushing a tag such as `v0.1.0`, or creating a [release](https://github.com/MishoSherma14/auto-resizer/releases/new) with that new tag on GitHub, runs the tests and publishes the image (amd64 and arm64) and the chart.

## Development

- `internal/decision`: the rules, a pure package without a Kubernetes client.
- `internal/controller`: reads the cluster and sends the patches.
- `charts/auto-resizer`: the Helm chart. `make manifests` copies the generated CRD and RBAC rules into it.
- `make test`: unit and envtest tests. `make test-e2e`: kind with metrics-server.
