# Metrics

Gopher CNI can serve Prometheus metrics about the CNI plugin and about the webhook, over plain HTTP at `/metrics`. Both are off by default, and each is turned on separately in the Helm chart:

```yaml
metrics:
  plugin:
    enabled: true
  webhook:
    enabled: true
  # If you run the Prometheus Operator
  podMonitor:
    enabled: true
```

Without the Prometheus Operator, configure Prometheus to scrape the container port named `metrics` on the pods of the release. The metrics are served without authentication, on the pod network only. Use a NetworkPolicy to restrict access to them if needed.

## Plugin

Turning on plugin metrics runs a second DaemonSet, `metrics-exporter`, on the same nodes as the installer. The installer collects the metrics on each node, but it runs on the host network, where serving them would open a port on every node. The exporter reads them from the installer over a Unix socket instead, and serves them on its pod IP. If the installer isn't running, scrapes of the exporter on that node fail.

|Metric|Type|Labels|
|---|---|---|
|`gopher_cni_plugin_operation_duration_seconds`|Histogram|`command`, `outcome`|

The duration of the CNI plugin's operations on the node. Use its `_count` series for the number of operations.

|`command`|`outcome`|
|---|---|
|`ADD`|`configured`: the pod got a tunnel. `skipped`: the pod doesn't use gopher-cni. `failed`: the pod could not start; the container runtime tries again, and each attempt is counted|
|`DEL`, `CHECK`, `STATUS`|`succeeded` or `failed`|

The plugin reports each operation to the installer pod on its node when it finishes. Operations are not counted if the installer isn't running at that moment, or if the container runtime kills the plugin before it finishes. The counts start again from 0 when the installer restarts.

## Webhook

|Metric|Type|Labels|
|---|---|---|
|`gopher_cni_webhook_admission_requests_total`|Counter|`webhook` (`mutate` or `validate`), `outcome` (`allowed` or `denied`)|

Each replica counts the requests that it answered. A denied request can mean that the pod's configuration is invalid, or that the webhook could not read its WireGuard secret. Requests that never reach the webhook, for example because it is down, are not counted; the API server's own `apiserver_admission_webhook_*` metrics cover those.

## Both

`gopher_cni_build_info` has the running version in its `version` label. The standard Go runtime (`go_*`) and process (`process_*`) metrics are also included. In the plugin's metrics, these describe the installer, not the exporter.

## Example alerts

The `node` label is added by the chart's PodMonitor. Without it, use `instance`.

```yaml
groups:
- name: gopher-cni
  rules:
  - alert: GopherCNIPodSetupFailing
    expr: sum by (node) (increase(gopher_cni_plugin_operation_duration_seconds_count{command="ADD", outcome="failed"}[10m])) > 0
    annotations:
      summary: gopher-cni failed to set up pods on {{ $labels.node }}. See the logs of the installer pod on that node.
  - alert: GopherCNIPodSetupSlow
    expr: histogram_quantile(0.95, sum by (node, le) (rate(gopher_cni_plugin_operation_duration_seconds_bucket{command="ADD"}[10m]))) > 2.5
    for: 10m
    annotations:
      summary: gopher-cni is slow to set up pods on {{ $labels.node }}.
```
