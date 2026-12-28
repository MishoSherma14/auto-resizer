# auto-resize-controller

A Kubernetes controller that changes the CPU and memory of running pods in place, without restarting them, through the `pods/resize` subresource. Deployments, ReplicaSets and HPAs are never modified. It needs neither VPA nor Prometheus.

**Status: stage 1 (MVP).** The webhook (stage 2) and eviction and Slack notifications (stage 3) do not exist yet.

## Requirements

- Kubernetes 1.33+ (in-place resize). On 1.33 the API rejects lowering a memory limit: growth works, while attempts to shrink show up as errors in the log.
- metrics-server.

## Rules

Utilization is a percentage of the pod's current request. The cluster is evaluated every 15 seconds.

| Condition | Action |
|---|---|
| CPU > 80%, HPA below its maximum | Nothing, the HPA scales out |
| CPU > 80% for 30 seconds, HPA at its maximum or no CPU-based HPA | request = average usage / 0.8, on every pod of the workload |
| Memory > 80% | That pod only, immediately: usage / 0.8, but at least +25% |
| < 40% for 30 minutes | −20%, then another 30 minutes. Never below the manifest |
| Metrics missing or older than 2 minutes | Nothing, and the timer starts over |

- Limits grow with requests in the manifest's proportion, up to `maxPerPod`. A limit that is already higher is not reduced.
- The QoS class never changes: a Burstable pod's requests stop just short of its limits.
- The 30 seconds and 30 minutes are measured in metric sample time, so reading one sample twice is not evidence. With metrics-server at `--metric-resolution=60s` the CPU reaction takes about 60 seconds; at `15s` it takes about 30.
- Timers are kept in memory. A restart or a leader change starts them over.

## What is not managed

The reason is logged once:

- `NoManifestRequest`: the container has no request (or limit) in the manifest. This includes sidecars injected by webhooks and values that come from a LimitRange.
- `ResizeWouldRestart`: the container has `resizePolicy: RestartContainer`.
- `ResizePending`: the node has no room. The pod does not grow further until the previous resize is applied.
- `AtCap`: `maxPerPod` or `maxGrowthFactor` is exhausted.

Also skipped: `kube-system` (always), pods with pod-level resources, StatefulSets and DaemonSets.

To opt a workload out, annotate its Deployment with `autoscale.example.io/enabled: "false"`. To opt back in, change the value to `"true"`. Removing the annotation is not enough, because the Deployment controller does not remove it from the ReplicaSet.

## Installation

Start on a test cluster. The cluster needs metrics-server.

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

All settings are in [values.yaml](charts/auto-resizer/values.yaml). Pin a version with `--version`.

```bash
helm uninstall auto-resizer --namespace auto-resizer
```

Uninstalling stops the controller. Pods keep their current size until they are recreated. Helm neither upgrades nor deletes the CRD.

## Releasing

Pushing a tag such as `v0.1.0`, or creating a release with that new tag on GitHub, publishes the image and the chart.

## Development

- `internal/decision`: the rules, a pure package without a Kubernetes client.
- `internal/controller`: reads the cluster and sends the patches.
- `make test`: unit and envtest tests. `make test-e2e`: kind with metrics-server.
