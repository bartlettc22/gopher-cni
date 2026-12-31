# Pod Configuration

Gopher CNI is enabled on a per-pod basis using a combination of labels and annotations. Labels are used for enablement and filtering, while annotations provide configuration details.

## Pod Labels
|Label|Description|Required|
|---|---|---|
|`gopher.cni/enabled`|Enables Gopher CNI for this pod. Must be set to `"true"`.|Yes|

The `gopher.cni/enabled` label serves as the primary gate for the Gopher CNI feature. This label is used by the mutating webhook to efficiently filter which pods need processing, avoiding unnecessary webhook invocations for pods that don't use Gopher CNI.

## Pod Annotations
|Annotation|Description|Default|
|---|---|---|
|`gopher.cni/wgconf-secret`|The name of a Kubernetes secret containing WireGuard configuration. See below for Secret definition. Required if `gopher.cni/enabled` label is set to `"true"`.|`""`|
|`gopher.cni/cni-mode`|Which CNI operation mode to use (see below).  Allowed values: `pod-origin`, `host-origin`|`pod-origin`|
|`gopher.cni/split-tunnel-cidrs`|Comma-separated list of CIDRs or IP addresses to route via the pod's original default interface instead of the WireGuard tunnel. See [Split Tunneling](#split-tunneling) below.|`""`|
|`gopher.cni/split-tunnel-overlap`|Controls how the webhook handles split-tunnel CIDRs that overlap with WireGuard addresses or DNS servers. Set to `allow` to permit less-specific overlaps. See [Split Tunneling](#split-tunneling) below.|`""`|
|`gopher.cni/split-tunnel-dns-zones`|Comma-separated list of DNS zones to resolve via the cluster DNS server instead of the WireGuard tunnel DNS. See [Split DNS](#split-dns) below.|`""`|
|`gopher.cni/nat-pmp`|Set to `"true"` to request a forwarded port from the VPN gateway with NAT-PMP, so the pod can accept inbound connections through the tunnel. See [Port Forwarding (NAT-PMP)](#port-forwarding-nat-pmp) below.|`"false"`|
|`gopher.cni/nat-pmp-gateway`|IPv4 address of the NAT-PMP gateway. See [Port Forwarding (NAT-PMP)](#port-forwarding-nat-pmp) below.|First `DNS =` server in the WireGuard config|


### Complete Pod Example
```yaml
apiVersion: v1
kind: Pod
metadata:
  name: my-app
  labels:
    gopher.cni/enabled: "true"
  annotations:
    gopher.cni/wgconf-secret: "my-wireguard-config"
    gopher.cni/cni-mode: "host-origin"
    gopher.cni/split-tunnel-cidrs: "10.96.0.0/12,10.244.0.0/16"
    gopher.cni/split-tunnel-overlap: "allow"
    gopher.cni/split-tunnel-dns-zones: "cluster.local,svc.cluster.local"
spec:
  containers:
  - name: app
    image: my-app:latest
```

## WireGuard Secret
Gopher CNI obtains the WireGuard tunnel configuration through the `gopher.cni/wgconf-secret` annotation. The annotation value should be the name of an existing Kubernetes secret inside the same namespace as the pod. The secret should have a key named `wg.conf` which contains the WireGuard configuration in INI format.

Example contents of the secret:
```ini
[Interface]
PrivateKey = <private key>
Address = <address>
DNS = <DNS server>

[Peer]
PublicKey = <public key>
AllowedIPs = <allowed IPs>
Endpoint = <endpoint>
```

**Important**: Both the label and the `wgconf-secret` annotation are required. The label enables efficient webhook filtering and clearly identifies pods using Gopher CNI, while the annotation specifies the WireGuard configuration.

The webhook rejects pods that have the label but not the annotation. If the webhook doesn't check such a pod, the CNI plugin treats it as a pod that doesn't use Gopher CNI, and it runs **without a tunnel**. This only happens if the webhook is disabled for the pod's namespace, or if it was unavailable when the pod was created and `webhook.config.failurePolicy` is `Ignore` (the default is `Fail`).

### Config Checks
The webhook checks the WireGuard config when a pod is created, so the secret must exist before the pod. If a controller such as a Deployment creates the pod, it retries, and the reason is in its events (for a Deployment, in those of its ReplicaSet).

The pod is rejected if:
* The secret doesn't exist, has no `wg.conf` key, or contains a config that can't be parsed
* `[Interface]` has no `PrivateKey` or no IPv4 `Address`, or has the same `Address` more than once
* There is no `[Peer]` section, or a peer has no `PublicKey`
* A peer has an IPv6 `Endpoint` and the pod uses `pod-origin` mode

The pod is allowed, with a warning that `kubectl` shows, if:
* A peer has no `AllowedIPs`, so the tunnel doesn't exchange any traffic with it
* No peer has an `Endpoint`, so the tunnel only works if a peer connects to the pod

### MTU
To set the tunnel's MTU, add `MTU = <value>` (576 to 65535) to the `[Interface]` section. You usually don't need to: without it, Gopher CNI uses the MTU of the network that carries the encrypted packets, minus 80 bytes for WireGuard's overhead. That network is the pod's own in `pod-origin` mode, and the node's in `host-origin` mode.

The detected MTU is never higher than 1420, even if the network supports jumbo frames, because the path to the WireGuard server usually doesn't. If yours does, set `MTU` to use them. Set a lower value if small requests work through the tunnel but large transfers stall, as another network on the path may have a smaller MTU.

The MTU is set when the pod is created.

## CNI Operation Modes
The CNI plugin can operate in two modes. The mode is specified by the `gopher.cni/cni-mode` annotation and can contain one of the following values:
* `pod-origin`
* `host-origin`

### Pod-Origin Mode (default)
In `pod-origin` mode, the CNI plugin creates a WireGuard interface whose "birthplace" is inside the pod's network namespace. 

In this mode, all pod traffic is routed into the WireGuard tunnel and leaves the pod as WireGuard-encapsulated UDP through the original `eth0` interface. Because the encrypted packets egress via `eth0`, Kubernetes NetworkPolicies and other node-level networking controls apply to them normally. If applying egress NetworkPolicies to the pod, ensure the WireGuard peer endpoint IP and UDP port are allowed.

Benefits:
* With proper configuration, traffic can still reach cluster resources or other network endpoints outside of the tunnel
* Network policies can be used to control traffic and ensure that all traffic exiting the pod is through the tunnel
* Encrypted tunnel traffic passes through the standard Kubernetes overlay network stack

Considerations:
* Pod's original network interface must be left intact for connectivity
* Non-tunnelled traffic can exit the pod through the pod's default interface (ex: `eth0`) if precautions are not taken such as creating Kubernetes network policies enforcing egress to only the WireGuard peer endpoint IP.

See https://www.wireguard.com/netns/ for more details.

### Host-Origin Mode
In `host-origin` mode, the CNI plugin creates the pod's WireGuard interface from the host's network namespace, so its "birthplace" is outside the container.

In this mode, normal pod traffic will be tunneled and routed using the host's default route.  This bypasses the Kubernetes overlay network completely.

Benefits:
* Reduced network latency by avoiding the Kubernetes overlay network
* Original pod interface can be removed (future feature) to guarantee all pod traffic is tunneled without having to rely on Kubernetes network policies

Considerations:
* Non-tunnelled traffic can exit the pod through the pod's default interface (ex: `eth0`), if not removed (future feature)

See https://www.wireguard.com/netns/ for more details.

## Split Tunneling
Split tunneling allows specific CIDRs to bypass the WireGuard tunnel and be routed through the pod's original default interface instead. All other traffic continues to flow through WireGuard.

This is configured via the `gopher.cni/split-tunnel-cidrs` annotation, which accepts a comma-separated list of CIDRs or IP addresses (a bare IP is treated as a single host, e.g. `/32`):

```yaml
annotations:
  gopher.cni/split-tunnel-cidrs: "10.96.0.0/12,10.244.0.0/16"
```

A common use case is to keep traffic to cluster-internal networks (e.g. the Kubernetes service CIDR and pod CIDR) routed locally while sending all other traffic through the tunnel. This works in both `pod-origin` and `host-origin` modes.

### Protected Routes
To guarantee WireGuard addresses and DNS servers are always reachable through the tunnel, the CNI plugin automatically installs explicit routes via the WireGuard interface (`gcni0`) for:
- Each IPv4 address from the WireGuard `[Interface] Address` block, at its configured prefix length
- Each IPv4 DNS server from the WireGuard config, as a `/32` host route

These explicit routes take precedence over any less-specific split-tunnel routes via longest-prefix-match.

### Overlap Validation
The webhook validates split-tunnel CIDRs against the WireGuard addresses and DNS servers from the pod's WireGuard secret. There are two tiers of enforcement:

**Always rejected** — if a split-tunnel CIDR is the same prefix length or more specific than a protected route (a WireGuard address CIDR or a DNS server `/32`), the pod will be rejected unconditionally. In this case, the split-tunnel route would win over the explicit protected route and WireGuard connectivity or DNS tunneling would break.

**Rejected by default, overridable** — if a split-tunnel CIDR merely overlaps with a protected route but is less specific, the pod is rejected by default. The explicit protected routes installed by the CNI plugin will ensure correct routing, but the overlap must be acknowledged explicitly by adding:

```yaml
annotations:
  gopher.cni/split-tunnel-cidrs: "10.0.0.0/8"
  gopher.cni/split-tunnel-overlap: "allow"
```

For example, with a WireGuard address of `10.2.0.0/24` and DNS server `10.2.0.1`:
| Split-tunnel CIDR | Overlap type | Result |
|---|---|---|
| `192.168.0.0/16` | None | Allowed |
| `10.0.0.0/8` | Less specific than `/24` and `/32` | Rejected by default; allowed with `split-tunnel-overlap=allow` |
| `10.2.0.0/24` | Same specificity as WireGuard address | Always rejected |
| `10.2.0.1/32` | Same specificity as DNS `/32` | Always rejected |
| `10.2.0.5/32` | More specific than WireGuard `/24` | Always rejected |

## Traffic Outside the Tunnel
Some traffic still uses the pod's original interface, `eth0`:
- Replies to connections that arrive there, for example from the kubelet, or from other pods to a web interface. Only replies are allowed: new connections go through the tunnel, even if the application binds them to the pod's IP. The WireGuard server normally rejects those, and new connections from applications that bind to the `eth0` interface are dropped. To reach other pods or services in either way, add their networks to `split-tunnel-cidrs`.
- Traffic to the pod's own subnet and to `split-tunnel-cidrs`.
- Packets that an application builds itself and sends through a packet socket (`AF_PACKET`). This needs the `NET_RAW` capability, which many container runtimes grant by default. Drop it in the container's `securityContext` if you don't trust the application.

To enforce this independently of the routing in the pod, add a NetworkPolicy, if your primary CNI supports them. In `pod-origin` mode it must allow the WireGuard endpoint:

```yaml
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: tunnel-only
spec:
  podSelector:
    matchLabels:
      gopher.cni/enabled: "true"
  policyTypes: [Egress]
  egress:
  - to:
    - ipBlock:
        cidr: 198.51.100.1/32 # the WireGuard endpoint
    ports:
    - protocol: UDP
      port: 51820
```

In `host-origin` mode the tunnel doesn't use the pod's network, so the policy can use `egress: []`. In both modes, also allow any networks in `split-tunnel-cidrs`, and the cluster DNS server if you use split DNS.

## IPv6
The tunnel carries only IPv4. To stop IPv6 traffic from bypassing it, the CNI plugin replaces the pod's IPv6 default route with one that rejects traffic, in both CNI modes. IPv6 connections fail immediately with "host is unreachable" (`EHOSTUNREACH`), so applications that also support IPv4 can fall back to it. This applies whether or not the pod has an IPv6 address.

- IPv6 networks that the pod has a more specific route to, such as its own subnet, are still reachable directly.
- The pod can't reply to IPv6 connections from anywhere else. On clusters where IPv6 is the primary address family, this can include the kubelet's health probes, depending on the routes that the primary CNI sets up.
- `split-tunnel-cidrs` can't be used to allow IPv6 networks.

## DNS Tunneling
When the WireGuard configuration includes a `DNS =` entry, the CNI plugin automatically configures the pod to use that DNS server. All DNS queries from the pod are routed through the WireGuard tunnel to the tunnel's DNS resolver.

If the WireGuard configuration does not specify a DNS server, the pod's DNS configuration is left unchanged. In most cases this will cause all DNS resolution to fail, because the cluster's internal DNS server (e.g. `kube-dns`) is not reachable through the WireGuard tunnel. It is strongly recommended to always include a `DNS =` entry in the WireGuard configuration, or to use `gopher.cni/split-tunnel-dns-zones` to keep cluster DNS reachable.

## Split DNS
Split DNS allows specific DNS zones to be resolved by the cluster DNS server (typically `kube-dns`) while all other DNS traffic continues through the WireGuard tunnel resolver. This is useful for pods that need to resolve both cluster-internal names (e.g. Kubernetes services) and external names via the VPN.

This is configured via the `gopher.cni/split-tunnel-dns-zones` annotation:

```yaml
annotations:
  gopher.cni/wgconf-secret: "my-wg-config"
  gopher.cni/split-tunnel-dns-zones: "cluster.local,svc.cluster.local"
```

When this annotation is set, the mutating webhook:
1. Injects a CoreDNS sidecar container into the pod.
2. Generates a CoreDNS configuration that forwards the listed zones to the cluster DNS server (discovered from the `kube-dns` service in `kube-system`) and forwards all other queries to the WireGuard tunnel's DNS resolver.
3. Sets the pod's `dnsPolicy` to `None` and `dnsConfig.nameservers` to `127.0.0.1` so all DNS queries go through the sidecar.

The annotation value is a comma-separated list of zone suffixes. A trailing dot is optional; both `cluster.local` and `cluster.local.` are accepted.

> **Note**: If the WireGuard configuration does not include a `DNS =` entry, queries for the listed zones will still be forwarded to the cluster DNS server, but all other DNS resolution will fail.

> **Note**: Because DNS queries to the cluster DNS server must reach the cluster network (e.g. the `kube-dns` service IP), you almost certainly need to pair `split-tunnel-dns-zones` with `split-tunnel-cidrs` that includes your cluster's service and pod CIDRs. Without this, DNS traffic destined for `kube-dns` will be routed into the WireGuard tunnel and will not reach the cluster DNS server.

## Port Forwarding (NAT-PMP)
Some VPN providers can forward a public port on the VPN server to your connection, so that peers on the internet can connect to the pod (for example, for BitTorrent or a game server). Providers that do this with [NAT-PMP](https://datatracker.ietf.org/doc/html/rfc6886), such as ProtonVPN, are supported.

Enable it with the `gopher.cni/nat-pmp` annotation:

```yaml
annotations:
  gopher.cni/wgconf-secret: "my-wg-config"
  gopher.cni/nat-pmp: "true"
```

When this annotation is set, the mutating webhook:
1. Injects a `gopher-cni-nat-pmp` sidecar. It asks the gateway for UDP and TCP port mappings through the tunnel, and renews them before they expire.
2. Adds a shared volume, mounted read-only at `/var/run/gopher-cni/nat-pmp` in every container in the pod.

The sidecar writes these files to that directory, each holding a single value followed by a newline:

|File|Contents|
|---|---|
|`tcp-port`|The forwarded public TCP port.|
|`udp-port`|The forwarded public UDP port. Usually the same as the TCP port.|
|`public-ip`|The VPN server's public IP address, if the gateway reports it.|

Your application must listen on the forwarded port. The VPN server forwards traffic for the public port to the same port number in the pod. For example:

```sh
PORT="$(cat /var/run/gopher-cni/nat-pmp/tcp-port)"
exec my-app --listen-port "$PORT"
```

Requirements and behaviour:
* **Kubernetes 1.29 or newer.** The sidecar is a [native sidecar](https://kubernetes.io/docs/concepts/workloads/pods/sidecar-containers/), so it runs alongside your containers for the life of the pod.
* **Your containers start only once a port has been assigned.** The sidecar has a startup probe that waits for the port files to be written, so they always exist when your application starts.
* **The port can change.** The gateway chooses the port, and can assign a different one when a mapping is renewed, for example after the VPN server restarts. The files are updated when this happens, and the change is logged. Applications that run for a long time should watch the files, or restart when the port changes.
* **The gateway defaults to the tunnel's DNS server.** NAT-PMP is normally served by the default gateway, but the WireGuard interface has none, so the first `DNS =` server in the WireGuard config is used. For ProtonVPN this is `10.2.0.1`, which is also its NAT-PMP gateway. If your provider uses a different address, set it with `gopher.cni/nat-pmp-gateway`. If neither is available, the pod is rejected at admission.
* **Failures are reported in the sidecar.** If the gateway doesn't answer or refuses the mapping, or the mapping expires because it could not be renewed, the sidecar logs the reason and exits, and Kubernetes restarts it. The port files are removed until a new port is assigned, so a stale port is never used. If this happens while the pod is starting, your containers do not start until a port is assigned; if it happens later, they keep running. Check the sidecar's logs with `kubectl logs <pod> -c gopher-cni-nat-pmp`.
* **Your VPN connection must allow port forwarding.** For ProtonVPN, generate the WireGuard config with NAT-PMP (port forwarding) enabled, and use a server that supports it.
