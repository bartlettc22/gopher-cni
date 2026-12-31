# Changelog

All notable changes to this project will be documented in this file.

## [0.15.0]

### Changed
- The default CoreDNS image for split DNS is now 1.15.0 (previously 1.13.1). Pods get it when they are recreated
- If a pod has the `gopher.cni/enabled` label but not the `gopher.cni/wgconf-secret` annotation, and the webhook didn't check it, the pod now starts **without a tunnel**. Previously it failed to start. The webhook rejects these pods, so this only happens if it is disabled for the namespace, or if it was unavailable and its `failurePolicy` is `Ignore` (the default is `Fail`)
- The `MTU` key in the `[Interface]` section of the WireGuard config is now used. Previously it was ignored, and the tunnel's MTU was always 1420. Check any config that has the key: pods are rejected if the value is not a number from 576 to 65535
- The webhook now rejects new pods whose WireGuard config can't work: no `PrivateKey`, no IPv4 `Address`, the same `Address` twice, no `[Peer]`, a peer without a `PublicKey`, or an IPv6 `Endpoint` in `pod-origin` mode. Previously, most of these pods started with a tunnel that didn't work, without an error. Pods that are already running are not affected until they are recreated
- The webhook now returns a warning, which `kubectl` shows, if a peer has no `AllowedIPs` or if no peer has an `Endpoint`
- If a pod's secret is missing, has no `wg.conf` key or can't be parsed, the webhook's error now says so directly. It is returned with status 422 instead of 500

### Fixed
- Pods that don't use gopher-cni can now start while the API server is unavailable, and start slightly faster. The CNI plugin runs for every pod on a node, and previously fetched each one from the API server to find out whether it uses gopher-cni. It now checks the annotations that the container runtime passes to it. containerd and CRI-O support this; with other runtimes, the plugin still fetches every pod
- If the API server doesn't respond, pods that use gopher-cni now fail after 10 seconds, and the kubelet retries. Previously there was no time limit
- Argo CD no longer reports the PodMonitor as `OutOfSync`
- If the config has no `MTU`, the tunnel's MTU now fits the network that carries it, such as an overlay network with an MTU of 1450. It is still at most 1420. Previously, large packets were split into two fragments on these networks, which is slower, and they were lost on networks that drop fragments. Recreate running pods to apply this
- If the primary CNI sets an MTU on the pod's default route, traffic that doesn't use the tunnel, such as to `gopher.cni/split-tunnel-cidrs`, now keeps to it

## [0.14.0]

### Added
- Prometheus metrics, off by default. `metrics.plugin.enabled` serves the count, outcome and duration of the CNI plugin's operations on each node. It adds a small DaemonSet on the pod network, so that no port is opened on the nodes. `metrics.webhook.enabled` serves the number of admission requests that the webhook allowed and denied. `metrics.podMonitor.enabled` creates a PodMonitor for the Prometheus Operator. See [docs/METRICS.md](docs/METRICS.md)
- The CNI plugin now logs one line for each ADD, DEL and CHECK at the default `info` level, with the pod, the outcome and how long it took. ADD also says whether the pod was `configured` or `skipped`. Previously only errors from ADD were logged. The lines appear in the logs of the installer pod on the same node, with `component=cni-plugin`. Successful STATUS calls are still logged only at `debug`, because the container runtime makes them every few seconds. See #14

### Changed
- Pods can no longer use their own IP as the source address to reach destinations outside the tunnel, unless those are in the pod's own subnet or in `gopher.cni/split-tunnel-cidrs`. This also applies to applications that bind to the `eth0` interface, including for multicast. Applications that do either to reach other pods or services may need the cluster's CIDRs in that annotation
- Nodes must support nftables and connection tracking (`nf_tables` and `nf_conntrack`), which common distributions do. If they don't, pods that use gopher-cni fail to start
- The plugin's error log lines now have the message `CNI <command> failed`, with the full reason in the `error` attribute. Previously the message was the step that failed
- The `args` and `path` attributes are now only on the `debug` line for each request, instead of on every line. The `namespace` and `pod` attributes are now on every line for a pod
- The chart's `ClusterRole` no longer allows `list` on secrets and services, which gopher-cni never used. The service account's token is written to every node, and could be used to read every secret in the cluster with a single request. It can still `get` a secret by name

### Fixed
- **Security:** Applications that bind outgoing connections to the pod's own IP, for example through a `POD_IP` environment variable, no longer send that traffic outside the tunnel, unencrypted. This affected every version since 0.10.0, in both CNI modes. The same now applies to applications that bind to the `eth0` interface, whose traffic could leave outside the tunnel with some primary CNIs, such as Calico. Applications that don't bind outgoing connections to an address or interface, which is most of them, were not affected. Replies to connections that arrive on `eth0` still leave through it. Recreate running pods after upgrading to apply the fix
- The plugin now logs errors in its network config. Previously they were only returned to the container runtime
- The plugin's logs are no longer lost if the installer pod can't be reached, for example while it restarts. They are written to stderr instead, which containerd includes in its own log if the operation succeeds. If the operation fails, containerd discards them and reports only the error
- A log server that doesn't respond no longer slows down pod creation and deletion by up to 2 seconds for each log line. Logs are now sent in the background, and can delay an operation by at most half a second in total
- The webhook's Kubernetes API calls are now cancelled when the admission request that needs them is cancelled or times out. Previously they kept running after the API server had given up on the request
- The installer now replaces the plugin binary, its kubeconfig and the CNI config file atomically. Previously it wrote them in place, so the container runtime could read a partly written file, and installing failed with `text file busy` if the plugin was running at the time
- If the installer can't remove the plugin from the CNI config when it stops, it now keeps the plugin's binary and kubeconfig. Previously it deleted them anyway, so no new pod could start on the node until the installer ran again
- If the installer fails before it reaches the CNI config, it now removes an entry left there by an earlier installer that was killed. Previously it deleted the plugin's binary but left the entry, so no new pod could start on the node until an install succeeded
- The installer now stops promptly, and removes the files it installed, if it is told to stop while waiting for the primary CNI's config file. Previously it kept waiting until it was forced to exit after 15 seconds, and left the plugin's binary and kubeconfig on the node
- While waiting for that file, the installer no longer logs a warning every second if the first CNI config file isn't a `.conflist`. The readiness probe now also reports this as the reason that the installer isn't ready
- Installing the chart from a local checkout no longer tries to pull images with a tag that doesn't exist (`0.13.0` instead of `v0.13.0`). The published chart was not affected
- In dual-stack clusters, a pod's IPv6 traffic no longer bypasses the tunnel through `eth0`. The tunnel carries only IPv4, so the plugin now rejects IPv6 traffic, except to networks that the pod has a more specific route to, such as its own subnet. Pods can also no longer reply to IPv6 connections from other networks. See [IPv6](docs/CONFIGURATION.md#ipv6)

## [0.13.0]

### Added
- Readiness probe for the installer. An installer pod is now ready only while the plugin's binary, kubeconfig and CNI config entry are in place on its node, so `kubectl get pods` shows which nodes can run gopher-cni pods. `helm install --wait` and rollouts of the DaemonSet now wait for this too. Override it with `installer.readinessProbe`
- PodDisruptionBudget for the webhook, which allows one replica at a time to be taken down (`webhook.podDisruptionBudget`)

### Changed
- The webhook now runs two replicas by default, on different nodes if possible, so that restarting one doesn't block pods from being created. On single-node clusters, set `webhook.replicaCount: 1`; otherwise the PodDisruptionBudget stops the node from being drained
- The webhook keeps serving for 5 seconds after it is told to stop, so that requests still being routed to it are not refused
- The installer now runs with the `system-node-critical` priority class, so that it is not evicted or delayed when a node runs short of resources. Some providers (for example, GKE) only allow this outside `kube-system` if the namespace has a ResourceQuota for it. Set `installer.priorityClassName: ""` to keep the previous behaviour
- The binaries are about half their previous size or less (on amd64, the installer went from 47 MB to 19 MB, and the CNI plugin and webhook from 28 MB to 15 MB each), because they no longer include Kubernetes API groups that gopher-cni doesn't use
- The `eventID` in the CNI plugin's logs is now a random 26-character string instead of a UUID

### Fixed
- Host-origin pods that start at the same time on a node no longer fail with `failed to add wireguard link to host network namespace: file exists`. The plugin created the `gcni0` interface on the host before moving it into the pod, so concurrent pods collided. If setup failed in between, `gcni0` was left on the host and every later host-origin pod on that node failed too. The interface is now created directly in the pod. A `gcni0` left on a host by an earlier version is harmless; it goes away on reboot, or with `ip link delete gcni0`

## [0.12.0]

### Added
- The installer now recovers pods that started on its node before the plugin was installed, for example while the node was booting or the installer was being upgraded. These pods have no WireGuard interface and stayed in `Init:CrashLoopBackOff` until they were deleted by hand. The installer evicts them so that their controllers recreate them. Pods without a controller are not evicted; the installer logs a warning for them instead. This lets the chart's service account evict pods (`create` on `pods/eviction`) in any namespace. Set `installer.recoverPods: false` to turn it off and remove the permission. See #12

### Fixed
- WireGuard addresses with a prefix shorter than `/32` (for example `Address = 10.0.0.2/24`, as generated by wg-easy and PiVPN) now work. The address was assigned as the network address, `10.0.0.0/24`, and adding the route for its subnet conflicted with the one the kernel creates
- The validating webhook now reports `spec.hostNetwork` as the invalid field when it rejects a pod that uses the host network. Previously it reported `spec.template.spec.hostNetwork`, which is not a field of a pod
- The installer no longer HTML-escapes values in the plugin's kubeconfig. A CA file whose base64 encoding contained `+` would have produced an invalid kubeconfig; standard PEM files were not affected. The redacted kubeconfig in the installer's logs is now readable too (`<redacted>` instead of `&lt;redacted&gt;`)

## [0.11.1]

### Changed
- The installer DaemonSet now runs on the host network by default (`hostNetwork: true`, `dnsPolicy: ClusterFirstWithHostNet`), so it no longer depends on the CNI chain it installs. Previously, when the primary CNI listed gopher-cni in its own chain (for example, Cilium configured through its `cni.configMap` Helm value), the installer pod could not start on a new node, or after a rollout, because the gopher-cni binary was not yet installed. Set `installer.hostNetwork: false` to keep the previous behaviour. See #15

### Fixed
- NAT-PMP port forwarding now works with ProtonVPN. The sidecar requested mappings with internal port 1, so ProtonVPN sent inbound traffic to port 1 in the pod instead of the forwarded port, and connections were refused. It now sends internal port 0 and suggested public port 1, as ProtonVPN documents
- The NAT-PMP sidecar no longer deletes its mappings on shutdown; they expire within a minute. A delete with internal port 0 could remove the mappings of another pod that uses the same WireGuard config

## [0.11.0]

### Added
- Port forwarding with NAT-PMP. Setting the `gopher.cni/nat-pmp: "true"` annotation makes the webhook inject a `gopher-cni-nat-pmp` native sidecar, which asks the VPN gateway for UDP and TCP port mappings through the tunnel and keeps them renewed. The forwarded ports and the VPN server's public IP are written to `tcp-port`, `udp-port` and `public-ip` in `/var/run/gopher-cni/nat-pmp`, which is mounted read-only into every container. App containers start only once a port has been assigned. Works with providers that forward the public port to the same port number in the pod, such as ProtonVPN. Requires Kubernetes 1.29 or newer
- `gopher.cni/nat-pmp-gateway` annotation to set the NAT-PMP gateway address. Defaults to the first `DNS =` server in the WireGuard config
- `nat-pmp` and `nat-pmp-ready` subcommands in the sidecar image

## [0.10.2]

### Fixed
- The webhook now reloads its TLS certificate from disk every minute, so certificates renewed by cert-manager are picked up without a restart. Previously the certificate was read only at startup, and once it expired, admission requests failed and labeled pods could not be created. The webhook also logs a warning when its certificate is within 7 days of expiry, and an error once it has expired
- The mutating webhook no longer runs on pod `UPDATE`. Updates to pods using `split-tunnel-dns-zones` (for example label or annotation changes, or removing a finalizer) were denied because the CoreDNS sidecar was already present. The chart now registers the mutating webhook for `CREATE` only
- Images now report their release version. The build set the version on the old `pkg/version` package path, so every image reported `dev`. The installer and webhook also log their version at startup
- Pod-origin mode no longer panics when a WireGuard peer has no `Endpoint`. Such peers are skipped when adding peer routes, and peers with IPv6 endpoints now fail with a clear error
- The validating webhook now accepts bare IP addresses in `gopher.cni/split-tunnel-cidrs`, matching the CNI plugin. Previously the webhook rejected them although the plugin supports them

## [0.10.1]

### Changed
- Updated Go dependencies: `k8s.io/api`, `k8s.io/apimachinery` and `k8s.io/client-go` v0.35.3 → v0.37.4; `containernetworking/cni` v1.3.0 → v1.3.1; `containernetworking/plugins` v1.9.1 → v1.10.0; `golang.org/x/sync` v0.20.0 → v0.25.0; `stretchr/testify` v1.11.1 → v1.12.1; plus indirect dependencies (`golang.org/x/crypto`, `golang.org/x/net`, `golang.org/x/sys`, and others)
- Minimum Go version raised to 1.26.8

## [0.10.0]

### Fixed
- Incoming traffic on `eth0` was dropped when no split tunneling was configured. Replacing the default route with `wg0` caused asymmetric routing: replies to packets arriving on `eth0` were sent back out `wg0`, which the remote host rejected. Fixed by installing source-based policy routing — a private routing table mirrors the original `eth0` default route, and an `ip rule` per `eth0` address ensures replies are sent back out `eth0`.

## [0.9.0]

### Breaking Changes
- `values.yaml` fully restructured — installer settings under `installer.*`, webhook settings under `webhook.*`; `certificate.*` and `service.*` moved under `webhook.*`; three separate images now required: `installer.image`, `webhook.image`, `sidecar.image`

### Added
- Webhook now runs as a `Deployment` (non-root, `runAsUser: 65534`) instead of on the DaemonSet, enabling independent scaling and privilege separation
- New `gopher-cni-sidecar` image consolidates all injected pod containers (`init-validation`, `write-coredns-config`, and future subcommands); sourced from `sidecar.image` in values
- `ClusterRole`: added `services` to the `get`/`list` rules
- CoreDNS image version pinned to `docker.io/coredns/coredns:1.13.1` in `webhook.config.coreDNSImage`
- All three images (`installer`, `webhook`, `sidecar`) now use `scratch` as the base — static binaries with no OS layer

## [0.8.0]

### Added
- `gopher.cni/split-tunnel-dns-zones` annotation: comma-separated list of DNS zones to resolve via the cluster DNS server (`kube-dns`); all other queries are forwarded to the WireGuard tunnel resolver. When set, the webhook injects a CoreDNS sidecar and sets `dnsPolicy: None` with the pod's nameserver pointed at `127.0.0.1`
- `WEBHOOK_COREDNS_IMAGE` env var to configure the CoreDNS sidecar image (default: `docker.io/coredns/coredns:1.13.1`)
- `write-coredns-config` binary subcommand: writes the `COREFILE` environment variable to `/etc/coredns/Corefile` for use by the CoreDNS config init container

### Changed
- Helm chart: `WEBHOOK_TLS_KEY_PATH` env var is now correctly set from `webhook.tls.keyPath` (was previously missing from the DaemonSet template)

### Removed
- `gopher.cni/dns-tunneled` annotation — DNS tunneling is now always-on when the WireGuard config specifies a DNS server
- `gopher.cni/nat-pmp` annotation — was accepted by the validating webhook but never implemented
- `WEBHOOK_TLS_DISABLE` env var and `webhook.tls.enabled` Helm value — TLS is now mandatory

### Fixed
- Validating webhook now correctly falls back to `req.Namespace` when the pod's `.metadata.namespace` is empty on `CREATE` requests; previously the split-tunnel CIDR overlap check was silently skipped for all newly created pods

## [0.7.0]

### Added
- Protected routes: WireGuard interface addresses and DNS servers are now installed as explicit routes via the WireGuard interface, preventing split-tunnel CIDRs from accidentally capturing that traffic
- `gopher.cni/split-tunnel-overlap` annotation: set to `allow` to permit split-tunnel CIDRs that are less specific than a WireGuard address or DNS server; same/more-specific overlaps are always rejected by the validating webhook
- Validating webhook now enforces split-tunnel CIDR overlap rules against the WireGuard config secret at admission time
- WireGuard config parser now assigns all IPv4 addresses from the `[Interface] Address` block to the WireGuard interface (previously only the first was used)

## [0.6.0]

### Added
- `gopher.cni/split-tunnel-cidrs` annotation: comma-separated list of CIDRs to route via the pod's original default interface instead of the WireGuard tunnel, enabling split-tunnel configurations in both `pod-origin` and `host-origin` modes

### Changed
- Refactored WireGuard network setup code: removed dead code, eliminated duplicate logic, and separated interface configuration from route management
- Webhook DNS injection now filters to IPv4 addresses only, as IPv6 tunnel DNS is not currently supported

## [0.5.0]

### Fixed
- Integration test conflist-clean check now greps for `"type": "gopher-cni"` (the literal JSON plugin-type field) instead of the bare string `gopher-cni`, preventing false positives from the cluster name appearing in the Calico conflist
- Integration test conflist-clean check now polls with a 30-second timeout instead of asserting once, handling the brief bind-mount visibility lag in k3d after pod exit

### Added
- Integration test assertion that the underlying CNI conflist (e.g. Calico's `10-calico.conflist`) still exists after uninstall — gopher-cni should strip its plugin entry, not delete the file
- Taskfile task descriptions

## [0.4.0]

### Fixed
- `Uninstall()` now passes the CNI net directory (not the config file path) to `uninstallCNIConfig`, so the gopher-cni entry is correctly removed from the conflist on pod shutdown — previously the entry was silently left in place
- `Uninstall()` now prepends `MountedHostDir` when locating the CNI binary for removal, so the binary is actually deleted from the host filesystem instead of a non-existent container path
- Integration test pods now set `terminationGracePeriodSeconds: 0` so namespace cleanup during tests does not wait 30 seconds for `sleep 3600` pods to terminate

### Added
- Unit test for `Uninstall()` in `pkg/install-cni` covering correct host-path removal of the kubeconfig, binary, and gopher-cni conflist entry

## [0.3.0]

### Changed
- WireGuard config parser now supports multiple comma-separated `Address` entries; selects the first IPv4 address (IPv6 and multiple address support pending)

## [0.2.0]

### Added
- Helm chart README: document PodSecurity `privileged` namespace label requirement for clusters enforcing baseline/restricted policy
- Helm chart README: add OCI registry install instructions (`oci://ghcr.io/bartlettc22/charts/gopher-cni`)

### Changed
- k3d installed via direct GitHub release binary download instead of the install script
- CI `publish` job: use `docker/setup-buildx-action@v4` to enable multi-platform builds
- CI `build` job: removed unnecessary `setup-go` step (Go runs inside Docker, not on the runner)

### Removed
- Validating webhook: removed controller-level webhook (`validate-controllers.gopher-cni.io`) targeting Deployments, StatefulSets, and DaemonSets — pod-level validation is sufficient since pods always pass through the pod webhook on creation
- Dead code: removed Deployment, StatefulSet, and DaemonSet handling from `pkg/webhook/validate.go`

## [0.1.0]

### Added
- Initial release
