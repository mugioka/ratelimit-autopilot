# ratelimit-autopilot

> **Status: early development (`v1alpha1`).** The API may change without notice.

A Kubernetes controller that adjusts [envoyproxy/ratelimit](https://github.com/envoyproxy/ratelimit) limits from **schedules** and **metrics** (Prometheus, Datadog), and serves them to ratelimit over xDS.

Static limits are wrong most of the time when capacity changes by time of day or is bound by a shared backend such as a database. ratelimit-autopilot raises limits on a schedule and lowers them when a capacity metric crosses a threshold.

## How it works

- **Planned value:** the base `requests_per_unit`, overridden by a cron schedule while it is active.
- **Brakes:** each metric signal can only lower the planned value. It brakes quickly above `target` and recovers slowly below `recoverBelow`.
- **Effective value:** `clamp(planned × min(brakes), min, max)`, written to the CR status and served to ratelimit.

Envoy is untouched. ratelimit only changes its configuration source to xDS. See [docs/design.md](docs/design.md) for details.

## Example

```yaml
apiVersion: ratelimit-autopilot.mugioka.github.io/v1alpha1
kind: RateLimitConfig
metadata:
  name: ingress
spec:
  domain: ingress-gateway
  descriptors:
    - key: header_match
      value: web-default
      rate_limit:
        unit: second
        requests_per_unit: 1000
      dynamic:
        min: 300
        max: 3000
        schedules:
          - name: year-end-event
            timezone: Asia/Tokyo
            start: "0 10 25 12 *"
            end: "0 21 25 12 *"
            requestsPerUnit: 2000
        feedback:
          - name: db-cpu
            prometheus:
              address: http://prometheus.monitoring:9090
              query: max(db_cpu_utilization{cluster="main"})
            target: 0.70
            recoverBelow: 0.60
```

## Install

```sh
helm install ratelimit-autopilot oci://ghcr.io/mugioka/charts/ratelimit-autopilot \
  --version <version> \
  --namespace ratelimit-autopilot-system --create-namespace
```

The image, the OCI chart and the chart `.tgz` on each GitHub Release carry signed [SLSA Build L3](https://docs.github.com/en/actions/how-tos/secure-your-work/use-artifact-attestations/increase-security-rating) provenance from `.github/workflows/build.yaml`. Verify with:

```sh
signer=mugioka/ratelimit-autopilot/.github/workflows/build.yaml
gh attestation verify oci://ghcr.io/mugioka/ratelimit-autopilot:<version> \
  --repo mugioka/ratelimit-autopilot --signer-workflow "$signer"
gh attestation verify oci://ghcr.io/mugioka/charts/ratelimit-autopilot:<version> \
  --repo mugioka/ratelimit-autopilot --signer-workflow "$signer"
gh attestation verify ratelimit-autopilot-<version>.tgz \
  --repo mugioka/ratelimit-autopilot --signer-workflow "$signer"
```

Helm does not upgrade CRDs ([docs](https://helm.sh/docs/topics/charts/#limitations-on-crds)); after upgrading the chart, run `kubectl apply --server-side -f charts/ratelimit-autopilot/crds/`. A kustomize base is also available in `config/default`.

Configure ratelimit:

```
CONFIG_TYPE=GRPC_XDS_SOTW
CONFIG_GRPC_XDS_SERVER_URL=ratelimit-autopilot-xds.ratelimit-autopilot-system:18000
CONFIG_GRPC_XDS_NODE_ID=ratelimit
```

`test/e2e/manifests/deps.yaml` contains a working ratelimit Deployment.

## Development

Tool versions (Go, kind, helm, kubectl, controller-gen and others) are set in `mise.toml` and pinned with checksums in `mise.lock`. Install them with [mise](https://mise.jdx.dev/), then run the targets with the tools on `PATH` (`mise activate`, or prefix with `mise exec --`):

```sh
mise install --locked
make test        # unit tests
make helm-lint   # lint and render the chart
make e2e         # kind + real envoyproxy/ratelimit (needs Docker)
make e2e-down    # delete the kind cluster
```

`make e2e` uses its own kubeconfig in `.e2e/` and never touches your current context. After changing a version in `mise.toml`, run `mise lock --platform linux-x64,linux-arm64,macos-arm64,macos-x64`.

Pushing a `vX.Y.Z` tag on a commit in `main` publishes the multi-arch image, the chart and a GitHub Release (`.github/workflows/release.yaml`, which runs the tests and then calls `build.yaml`).

After changing any `uses:` in `.github/workflows/`, run `make actions-lock` to update the [workflow lockfile](https://docs.github.com/en/actions/concepts/security/workflow-dependency-lockfiles).

## License

[Apache License 2.0](LICENSE)
