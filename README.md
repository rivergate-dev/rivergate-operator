# Rivergate Kubernetes Operator

The Operator is a standalone API client. It does not connect to PostgreSQL or Redis, does not implement authorization locally, and never places source values or credentials in custom resources or status. Initial resources are namespaced `RivergateStore` and `RivergateSecret`; cluster-scoped stores and cross-namespace delivery are deferred.

The custom resource API group is `rivergate.dev/v1alpha1`. Changing the API group is a breaking Kubernetes API change: existing custom resources are not transferred by a Helm upgrade. Export existing `RivergateStore` and `RivergateSecret` manifests before upgrading, update their `apiVersion` to `rivergate.dev/v1alpha1`, install the new CRDs, reapply the resources, and verify reconciliation before removing any old CRDs.

## Trust and permissions

The chart pins the Rivergate API origin in the Deployment. Do not put an API URL in a `RivergateStore`: a user-controlled endpoint could capture the projected workload JWT. Each store contains only the Rivergate cluster ID configured by a Rivergate system administrator.

The chart mounts the ServiceAccount token used by controller-runtime for Kubernetes API access and separately projects a short-lived ServiceAccount JWT with the configured Rivergate audience. The Kubernetes token is constrained by the chart's namespace-scoped Role; it does not grant access to ServiceAccount objects or other namespaces. Rivergate validates the exact configured issuer and JWKS directly. TokenReview is not used. A system administrator maps the exact cluster, namespace, ServiceAccount name and UID to a machine principal. Add it to an organization with membership role `machine` (which grants no actions), then grant `secret_reader` only at the exact secret scope. Machine tokens are limited to secret metadata and value retrieval. Mapping or cluster disablement revokes active tokens.

The Operator watches only the Helm release namespace. Create `RivergateStore`, `RivergateSecret`, and target workloads in that same namespace; cross-namespace delivery is not supported. Install the chart into a namespace whose members are allowed to request these secret deliveries. Its Role is namespace-scoped, does not list Secrets, and permits reads and writes needed for declared target Secrets. The operator refuses to replace an existing target without its own source-UID marker. CRD authors in the namespace can request delivery only within the machine principal's Rivergate policy scope; restrict create/update access to `RivergateSecret` accordingly.

If Rivergate access is later revoked or unavailable, the Operator preserves the last successfully delivered target value. Disabling a mapping prevents future exchanges but does not erase copies already delivered to Kubernetes. Delete the `RivergateSecret` with `deletionPolicy: Delete`, or remove the target Secret through your incident/revocation procedure, when the delivered value must be removed.

The Rivergate API origin, issuer, JWKS endpoint and audience are configuration inputs that must be protected. The server fetches JWKS only over HTTPS, does not follow redirects, caps responses, caches signing keys for five minutes, and fails closed on invalid, expired, wrongly scoped or unverifiable tokens. Workload token responses are opaque, stored at Rivergate only as SHA-256 verifiers, and valid for five minutes. Exchange events commit to the durable audit store before a token is returned. Secret-value reads keep ADR-0006's fail-closed audit behavior.

Kubernetes Secret payload is plaintext to sufficiently privileged Kubernetes and node principals. Enable Kubernetes encryption at rest and use least-privilege cluster and namespace access.

## Setup sequence

1. Configure workload issuer trust in Rivergate as a system administrator with `PUT /auth/workload/clusters/{cluster}`. Supply the cluster's exact issuer URL, HTTPS JWKS endpoint and the audience used by the chart.
2. Install the chart into a dedicated namespace. The chart creates a ServiceAccount named `rivergate-operator` by default and projects the configured audience. Set the pinned Rivergate origin and image in Helm values.
3. Read the ServiceAccount UID from the Kubernetes API and create the Rivergate workload mapping for the exact namespace/name/UID. Save the returned machine `principal_id`.
4. Add that principal to the organization with membership role `machine`, then grant `secret_reader` at the exact secret scope through the policy API. Machine identities cannot receive organization-wide policy bindings.
5. Apply a `RivergateStore` containing the cluster ID and a `RivergateSecret` referencing the exact secret and target key. The Operator refreshes the value on the requested interval (default five minutes; allowed range 30 seconds to 24 hours).

Example Helm install (replace values with the deployment's reviewed configuration):

```sh
helm upgrade --install rivergate-operator ../rivergate-helm/charts/rivergate-operator \
  --namespace rivergate-sync --create-namespace \
  --set rivergate.serverURL=https://rivergate.example.com \
  --set workloadIdentity.audience=rivergate \
  --set image.repository=registry.example.com/rivergate-operator \
  --set image.tag=0.1.0
```

See `config/samples/` for namespaced custom resources. `Retain` is the default deletion policy. `Delete` removes a target only when it still carries the matching source UID marker. Status includes only generation, last successful sync time, source version and sanitized conditions.

## Build and manual verification

The Operator is its own Go module and uses the sibling `rivergate-sdk-go` checkout through a local module replacement. Run these commands from this repository. For Docker builds, the Makefile supplies the SDK as a separate build context:

```sh
make test
make build
make lint
make image
helm lint ../rivergate-helm/charts/rivergate-operator
helm template rivergate-operator ../rivergate-helm/charts/rivergate-operator \
  --namespace rivergate-sync \
  --set rivergate.serverURL=https://rivergate.example.com
```

### API-server reconciliation test

`make test` runs unit tests. The API-server envtest covers finalizer/reconcile behavior, delivery into a Kubernetes Secret, sanitized status on API failure, preservation of the last known good value, and recovery after the API becomes available. Install the controller-runtime `setup-envtest` utility and the Kubernetes 1.37 test binaries, then set `KUBEBUILDER_ASSETS` to the directory containing `etcd`, `kube-apiserver`, and `kubectl`:

```sh
go install sigs.k8s.io/controller-runtime/tools/setup-envtest@release-0.25
export PATH="$(go env GOPATH)/bin:$PATH"
export KUBEBUILDER_ASSETS="$(setup-envtest use '1.37.x!' -p path)"
make test-envtest
```

Without `KUBEBUILDER_ASSETS`, this test is skipped by `make test`; the dedicated target requires the variable and runs it without using cached results.

### Kind smoke and recovery exercise

Use a disposable Kind cluster with a Rivergate-reachable API origin. Configure the test Kubernetes API server with a distinct ServiceAccount issuer and publish its signing JWKS over HTTPS so Rivergate can validate projected tokens. Register that exact issuer, JWKS URL and audience with Rivergate, then install the chart and map the Operator ServiceAccount's exact namespace, name and UID. Grant membership role `machine` and only the required secret-level `secret_reader` policy.

Apply a test `RivergateStore` and `RivergateSecret` in the Operator's watched namespace. Confirm the target Secret exists and the resource reports the expected source version without printing the value. To compare its payload without displaying it, pipe the base64-decoded key to `cmp -s` against the protected test fixture file used to create the Rivergate secret. Change the Rivergate secret, wait for the next source version, and verify the target updates. Disable the mapping or revoke its policy and confirm refresh stops, the condition contains no token/value/error body, and the last known good target remains. Restore the mapping/policy and verify reconciliation recovers. Remove a separate resource configured with `deletionPolicy: Delete` and confirm only its UID-marked target is removed.

### RBAC and upgrade review

The Role is namespaced and deliberately allows `get` but not `list` or `watch` on Kubernetes Secrets. The Operator can watch its CRDs and write declared targets only in its installation namespace. After installing, verify those boundaries (the caller needs permission to impersonate the service account):

```sh
kubectl auth can-i get secrets -n rivergate-sync --as=system:serviceaccount:rivergate-sync:rivergate-operator
kubectl auth can-i list secrets -n rivergate-sync --as=system:serviceaccount:rivergate-sync:rivergate-operator
kubectl auth can-i get secrets -n default --as=system:serviceaccount:rivergate-sync:rivergate-operator
```

Expected results are `yes`, `no`, and `no`. Check that the Operator cannot read `ServiceAccount` objects or write Secrets in another namespace. On chart upgrades, apply reviewed CRD schema changes from `config/crd/bases/` before `helm upgrade`; Helm does not upgrade installed CRDs from a chart's `crds/` directory. Confirm existing `RivergateSecret` status and target values survive an Operator image upgrade and that reconciliation resumes afterward.

Phase 7 stays in progress until a real Kind workload token exchange and secret-delivery smoke, including source update/revocation behavior, has been run and recorded. The developer reported passing the workload database integration test, envtest, Kind RBAC checks, and Operator rollout on 2026-12-04. Do not treat a successful build or API startup as completion of live secret delivery.

See the [Operator architecture](docs/architecture.md) for trust boundaries, reconciliation design, and Kubernetes security requirements.
