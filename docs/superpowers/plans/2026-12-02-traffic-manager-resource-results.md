# Traffic Manager Resource and Cluster Verification Record

Date: 2026-12-02

## Completed locally

- `go build ./...`: passed.
- `go vet ./pkg/...`: passed.
- `go test ./pkg/...`: passed.
- `make ut-compile`: passed, including integration-tagged test compilation.
- `helm lint charts/kubevpn`: passed.
- Helm created the expected isolated release resources with the commit-specific image:
  one `manager` container, args `["server","--debug"]`, and gRPC readiness on 9002 were
  confirmed from the live Deployment and Pod spec.
- Real no-cluster integration coverage passed for:
  - aggregate VPN/xDS/DNS health and bounded component supervision;
  - real gtcp/TLS listener, DNS forwarding, and DHCP allocation in one manager process;
  - real gRPC stream local Cancel, remote Canceled, cancel timeout, and normal EOF;
  - legacy three-container Deployment upgrade to one `manager` container.

## Cluster environment and image

- Requested `/data/.kube/config` did not exist.
- User supplied `KUBECONFIG=/Users/fengcaiwen/.kube/dev`.
- Cluster: remote K3s, Kubernetes `v1.35.5+k3s1`, Docker runtime on an Alibaba Cloud Linux node.
- CI-equivalent SSH helper was created locally. Its forwarding mod could not download, so
  `AllowTcpForwarding yes` was configured explicitly and verified.
- Commit-specific linux/amd64 test image was constructed from the project base image with
  the current Linux binary and pushed only to the authorized independent tag:
  `ghcr.io/kubenetworks/kubevpn:6a0d18298`
- Image digest: `sha256:02144169f6da7fe2edd7c235d5a333d437a1b08658556309f301ed22ddab7af5`.
- No release tag was overwritten.

## Incomplete local verification

- Full `make ut` was aborted after environment-related SSH and HTTP health-check retries.
  The initial local environment did not provide the CI SSH helper on `localhost:2222`.
- Subsequent targeted runs first reused a stale three-container manager and then stale local
  daemons; these runs are not valid evidence for the new implementation.
- After stopping the stale daemons, root-daemon startup required an interactive sudo password.
  `sudo -n true` continued to fail, so no valid final NodeBoundary lifecycle run completed.
- The user approved stopping local root-dependent cluster verification and delegating it to
  GitHub CI.
- The Helm manager Pod remained in `ContainerCreating` while pulling the GHCR image for more
  than seven minutes, with no pull-failure event or running container. The incomplete Helm
  release was uninstalled. This confirms the resource shape only, not manager runtime health,
  `helm-init` completion, or data-plane behavior.

## Measurements not obtained

No valid before/after idle or connect+proxy RSS/CPU measurements were obtained. No claim of
measured resource reduction is made. OOM/restart absence and the commit-specific manager's
single-container topology still require CI runtime verification.

## Required CI evidence

The existing Linux/macOS workflows build the current commit image, load it into the test
cluster, create the SSH helper, and run `make ut`; Windows runs `make ut-no-cluster`. CI must
confirm:

1. one `manager` container with `server --debug` and aggregate gRPC probes on 9002;
2. node-agent remains one container per node and successfully starts its `tunnel` child;
3. connect/proxy/Service/DNS/TCP/UDP and manager-restart lifecycle behavior;
4. fresh Helm installation and successful `helm-init` Job;
5. resource usage and restart counts under idle and connect+proxy load, with no OOM or
   unexpected restarts.
