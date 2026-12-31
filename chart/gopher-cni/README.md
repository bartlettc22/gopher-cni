# Gopher CNI Helm Chart

A Helm chart for deploying Gopher CNI to Kubernetes. Gopher CNI is a CNI plugin that tunnels pod traffic through WireGuard VPN with automatic network validation. This chart deploys a DaemonSet that installs the CNI plugin on every node and runs the admission webhook, which automatically injects a WireGuard validator init container, configures pod DNS through the tunnel, and optionally sets up split-DNS via a CoreDNS sidecar.

## Prerequisites

- Kubernetes 1.29+
- Helm 3.0+
- [cert-manager](https://cert-manager.io/) installed in the cluster

## Namespace PodSecurity requirement

This chart deploys a DaemonSet that mounts host paths (`/opt/cni/bin`, `/etc/cni/net.d`, `/var/run/gopher-cni`), which is required for CNI plugin installation. Clusters with [Pod Security Admission](https://kubernetes.io/docs/concepts/security/pod-security-admission/) enforced at `baseline` or `restricted` will block these pods.

Before installing, label the target namespace to allow privileged pods:

```bash
kubectl create namespace gopher-cni
kubectl label namespace gopher-cni \
  pod-security.kubernetes.io/enforce=privileged \
  pod-security.kubernetes.io/enforce-version=latest
```

## Installing cert-manager

If you don't have cert-manager installed:

```bash
helm repo add jetstack https://charts.jetstack.io
helm repo update
helm install cert-manager jetstack/cert-manager \
  --namespace cert-manager \
  --create-namespace \
  --set installCRDs=true
```

## Installing the Chart

```bash
helm install gopher-cni oci://ghcr.io/bartlettc22/charts/gopher-cni \
  --namespace gopher-cni \
  --create-namespace
```

Or install from a local chart:

```bash
helm install gopher-cni ./chart/gopher-cni \
  --namespace gopher-cni \
  --create-namespace
```

## Uninstalling the Chart

```bash
helm uninstall gopher-cni --namespace gopher-cni
```

## Configuration

The following table lists the configurable parameters of the Gopher CNI chart and their default values.

### General

| Parameter | Description | Default |
|-----------|-------------|---------|
| `imagePullSecrets` | Image pull secrets for the installer and webhook pods | `[]` |
| `nameOverride` | Override chart name | `""` |
| `fullnameOverride` | Override fully-qualified app name | `""` |
| `logLevel` | Log level (`debug`, `info`, `warn`, `error`) | `info` |
| `logFormat` | Log format (`json`, `text`) | `json` |
| `serviceAccount.annotations` | Annotations for the service account, which the installer and webhook share | `{}` |
| `serviceAccount.name` | Service account name | `""` (generated from the release name) |

### Metrics

See [Metrics](../../docs/METRICS.md) for the metrics and example alerts.

| Parameter | Description | Default |
|-----------|-------------|---------|
| `metrics.plugin.enabled` | Serve metrics about the CNI plugin's operations. Runs a second DaemonSet, on the pod network, on the same nodes as the installer | `false` |
| `metrics.plugin.port` | Port that the exporter pods listen on | `9465` |
| `metrics.plugin.podAnnotations` | Annotations added to the exporter pods | `{}` |
| `metrics.plugin.podLabels` | Labels added to the exporter pods | `{}` |
| `metrics.plugin.podSecurityContext` | Pod-level security context | `{}` |
| `metrics.plugin.securityContext` | Container-level security context | non-root user `65534`, read-only root filesystem, no capabilities or privilege escalation |
| `metrics.plugin.resources` | Resource requests and limits | `{}` |
| `metrics.webhook.enabled` | Serve metrics about admission requests from the webhook pods | `false` |
| `metrics.webhook.port` | Port that the webhook pods serve metrics on | `9465` |
| `metrics.podMonitor.enabled` | Create a PodMonitor for the Prometheus Operator. Requires `metrics.plugin.enabled` or `metrics.webhook.enabled` | `false` |
| `metrics.podMonitor.interval` | Scrape interval | `""` (that of Prometheus) |
| `metrics.podMonitor.labels` | Extra labels for the PodMonitor, for example to match the `podMonitorSelector` of Prometheus | `{}` |

### Installer

The DaemonSet that installs the CNI plugin on every node.

| Parameter | Description | Default |
|-----------|-------------|---------|
| `installer.image.repository` | Installer image repository | `ghcr.io/bartlettc22/gopher-cni-installer` |
| `installer.image.tag` | Installer image tag | `""` (uses chart appVersion) |
| `installer.image.pullPolicy` | Installer image pull policy | `IfNotPresent` |
| `installer.config.mountedHostDir` | Directory in the container where host paths are mounted | `/host` |
| `installer.config.cniNetDir` | Host path for CNI config files | `/etc/cni/net.d` |
| `installer.config.cniBinTargetDir` | Host path for CNI binaries | `/opt/cni/bin` |
| `installer.config.udsSocketDir` | Host path for the UDS log socket directory | `/var/run/gopher-cni` |
| `installer.hostNetwork` | Run the installer DaemonSet on the host network, so it does not depend on the CNI chain it installs | `true` |
| `installer.recoverPods` | Evict pods that started on a node before the plugin was installed there, so that their controllers recreate them. Allows the chart's service account to evict pods in any namespace | `true` |
| `installer.priorityClassName` | Priority class of the installer pods. Some providers (for example, GKE) only allow the default outside `kube-system` if the namespace has a ResourceQuota for it. Set to `""` for the cluster's default priority | `system-node-critical` |
| `installer.readinessProbe` | Readiness probe of the installer. By default, a pod is ready while the plugin's binary, kubeconfig and CNI config entry are in place on its node | exec `/gopher-installer ready` |
| `installer.podAnnotations` | Annotations added to the pods | `{}` |
| `installer.podLabels` | Labels added to the pods | `{}` |
| `installer.podSecurityContext` | Pod-level security context | `{}` |
| `installer.securityContext` | Container-level security context, in addition to `runAsUser: 0` | `{}` |
| `installer.resources` | Resource requests and limits | `{}` |
| `installer.nodeSelector` | Node selector | `{}` |
| `installer.tolerations` | Tolerations. The default also runs the installer on control plane nodes | `[{operator: Exists, effect: NoSchedule}]` |
| `installer.affinity` | Affinity rules | `{}` |

### Sidecar

The image that the webhook injects into pods that use gopher-cni.

| Parameter | Description | Default |
|-----------|-------------|---------|
| `sidecar.image.repository` | Sidecar image repository | `ghcr.io/bartlettc22/gopher-cni-sidecar` |
| `sidecar.image.tag` | Sidecar image tag | `""` (uses chart appVersion) |
| `sidecar.image.pullPolicy` | Sidecar image pull policy | `IfNotPresent` |

### Webhook

The Deployment that serves the admission webhooks.

| Parameter | Description | Default |
|-----------|-------------|---------|
| `webhook.image.repository` | Webhook image repository | `ghcr.io/bartlettc22/gopher-cni-webhook` |
| `webhook.image.tag` | Webhook image tag | `""` (uses chart appVersion) |
| `webhook.image.pullPolicy` | Webhook image pull policy | `IfNotPresent` |
| `webhook.replicaCount` | Number of webhook replicas. Use `1` on single-node clusters, where the PodDisruptionBudget would otherwise stop the node from being drained | `2` |
| `webhook.podDisruptionBudget.enabled` | Create a PodDisruptionBudget for the webhook | `true` |
| `webhook.podDisruptionBudget.maxUnavailable` | Replicas that voluntary disruptions can take down at once | `1` |
| `webhook.config.port` | Port the webhook listens on. If you change it, also change `webhook.service.targetPort` and the port in both probes | `8443` |
| `webhook.config.coreDNSImage` | CoreDNS image for the split-DNS sidecar | `docker.io/coredns/coredns:1.15.0` |
| `webhook.config.tls.certPath` | Path to the TLS certificate inside the container | `/etc/webhook/certs/tls.crt` |
| `webhook.config.tls.keyPath` | Path to the TLS private key inside the container | `/etc/webhook/certs/tls.key` |
| `webhook.config.failurePolicy` | Webhook failure policy (`Fail` or `Ignore`) | `Fail` |
| `webhook.config.timeoutSeconds` | Webhook timeout in seconds | `10` |
| `webhook.podAnnotations` | Annotations added to the pods | `{}` |
| `webhook.podLabels` | Labels added to the pods | `{}` |
| `webhook.podSecurityContext` | Pod-level security context | `{}` |
| `webhook.securityContext` | Container-level security context | non-root user `65534`, no privilege escalation |
| `webhook.resources` | Resource requests and limits | `{}` |
| `webhook.livenessProbe` | Liveness probe | HTTPS GET `/health` |
| `webhook.readinessProbe` | Readiness probe | HTTPS GET `/ready` |
| `webhook.affinity` | Affinity of the webhook pods. Replaces the default, which prefers to run replicas on different nodes | `{}` |
| `webhook.service.type` | Kubernetes service type | `ClusterIP` |
| `webhook.service.port` | Service port | `443` |
| `webhook.service.targetPort` | Target port on the pod | `8443` |

### Webhook certificate (cert-manager)

| Parameter | Description | Default |
|-----------|-------------|---------|
| `webhook.certificate.enabled` | Create a cert-manager Certificate resource | `true` |
| `webhook.certificate.duration` | Certificate validity duration | `2160h` (90 days) |
| `webhook.certificate.renewBefore` | Renew certificate before expiry | `360h` (15 days) |
| `webhook.certificate.issuer.create` | Create a self-signed Issuer and CA | `true` |
| `webhook.certificate.issuer.name` | Name of an existing Issuer to use (requires `webhook.certificate.issuer.create: false`) | `""` |
| `webhook.certificate.issuer.kind` | Issuer kind (`Issuer` or `ClusterIssuer`) | `Issuer` |

### Example: Custom Values

```yaml
installer:
  image:
    repository: myregistry/gopher-cni-installer
    tag: "v1.0.0"
  resources:
    requests:
      cpu: 100m
      memory: 128Mi
  # Run on specific nodes only
  nodeSelector:
    node-role.kubernetes.io/worker: "true"

sidecar:
  image:
    repository: myregistry/gopher-cni-sidecar
    tag: "v1.0.0"

webhook:
  image:
    repository: myregistry/gopher-cni-webhook
    tag: "v1.0.0"
  config:
    failurePolicy: Ignore
  certificate:
    issuer:
      create: false
      name: my-cluster-issuer
      kind: ClusterIssuer
```

Install with custom values:

```bash
helm install gopher-cni ./chart/gopher-cni \
  --namespace gopher-cni \
  --create-namespace \
  --values values.yaml
```

## Usage

### Enable Automatic Injection for Pods

Pods opt in to gopher-cni by adding the label and a reference to a WireGuard config secret:

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: my-app
  labels:
    gopher.cni/enabled: "true"
  annotations:
    gopher.cni/wgconf-secret: "my-wg-secret"   # Secret with the config in its wg.conf key
spec:
  containers:
  - name: app
    image: myapp:latest
```

The admission webhook will:
- Inject a `gopher-cni-validator` init container that validates the WireGuard tunnel and CNI configuration before the main container starts.
- If the WireGuard config contains a `DNS =` entry, set `dnsPolicy: None` and route all pod DNS through the tunnel resolver.

### Split DNS

To route only specific DNS zones through the cluster DNS server (and everything else through the WireGuard tunnel resolver), add the `gopher.cni/split-tunnel-dns-zones` annotation:

```yaml
annotations:
  gopher.cni/wgconf-secret: "my-wg-secret"
  gopher.cni/split-tunnel-dns-zones: "cluster.local, corp.internal"
```

When this annotation is set the webhook will:
- Inject a CoreDNS sidecar that forwards the listed zones to the cluster DNS server (`kube-dns`) and all other queries to the WireGuard tunnel resolver.
- Set `dnsPolicy: None` and point the pod's nameservers at `127.0.0.1` (the sidecar).

> **Note:** Split DNS requires the WireGuard config to include a `DNS =` entry for the catch-all forwarding to work. Without it, only the listed zones resolve; all other DNS will fail.

> **Note:** If using split DNS, you almost certainly also need `gopher.cni/split-tunnel-cidrs` to include your cluster CIDR so that DNS traffic can reach the cluster DNS server through the tunnel.

### Port Forwarding (NAT-PMP)

To accept inbound connections through the tunnel, for VPN providers that forward ports with NAT-PMP (for example, ProtonVPN), add the `gopher.cni/nat-pmp` annotation:

```yaml
annotations:
  gopher.cni/wgconf-secret: "my-wg-secret"
  gopher.cni/nat-pmp: "true"
```

The webhook injects a sidecar that requests the port and keeps it renewed, and writes the forwarded port to `/var/run/gopher-cni/nat-pmp/tcp-port` and `udp-port` in every container. Your application must listen on that port. This needs Kubernetes 1.29 or newer. See the [Configuration Reference](../../docs/CONFIGURATION.md#port-forwarding-nat-pmp) for details.

## Verification

```bash
# Check certificate
kubectl get certificate -n gopher-cni

# Check DaemonSet
kubectl get daemonset -n gopher-cni

# Check pods (one installer per node, plus the webhook replicas)
kubectl get pods -n gopher-cni -o wide

# View installer logs, which include the CNI plugin's logs
kubectl logs -n gopher-cni -l app.kubernetes.io/component=installer --tail=50

# Check webhook configurations
kubectl get mutatingwebhookconfiguration
kubectl get validatingwebhookconfiguration
```

## Troubleshooting

### Installer Pod Not Ready

An installer pod is ready only while the plugin is installed on its node; until then, new pods on that node don't get a tunnel. The pod's events say what is missing:

```bash
kubectl describe pod -n gopher-cni -l app.kubernetes.io/component=installer
```

`does not include gopher-cni` means that another process, usually the primary CNI, has rewritten the CNI config without the plugin.

### Certificate Not Ready

```bash
# Check certificate status
kubectl describe certificate -n gopher-cni

# Check cert-manager logs
kubectl logs -n cert-manager deployment/cert-manager
```

### CA Bundle Not Injected

```bash
# Check ca-injector logs
kubectl logs -n cert-manager deployment/cert-manager-cainjector

# Verify webhook configuration has caBundle
kubectl get mutatingwebhookconfiguration <name> -o yaml | grep caBundle
```

### Webhook Not Mutating Pods

```bash
# Verify label and annotation are present
kubectl get pod <pod-name> -o yaml | grep -A5 'labels:\|annotations:'

# Check webhook logs
kubectl logs -n gopher-cni -l app.kubernetes.io/component=webhook

# Test with example pod
kubectl run test-pod --image=nginx --labels="gopher.cni/enabled=true"
kubectl describe pod test-pod
```

### Pods Stuck in Init:CrashLoopBackOff

If the `gopher-cni-validator` container fails with `interface not found`, the pod usually started before the plugin was installed on its node, for example while the node was booting or the installer was being upgraded. The installer evicts these pods within about a minute, so that their controllers recreate them. It does not evict:

- Pods without a controller, such as those created with `kubectl run`. Delete and recreate them yourself.
- Pods that started after the plugin was installed. They are failing for another reason.

The installer logs a warning for each of these. To check:

```bash
kubectl logs <pod> -c gopher-cni-validator
kubectl logs daemonset/gopher-cni -n gopher-cni | grep -i "started"
```

## Upgrading

```bash
helm upgrade gopher-cni ./chart/gopher-cni \
  --namespace gopher-cni
```

## Development

Lint the chart:

```bash
helm lint ./chart/gopher-cni
```

Render templates locally:

```bash
helm template gopher-cni ./chart/gopher-cni \
  --namespace gopher-cni
```

Dry run install:

```bash
helm install gopher-cni ./chart/gopher-cni \
  --namespace gopher-cni \
  --create-namespace \
  --dry-run --debug
```

## License

MIT License - See LICENSE file for details
