# Kubernetes Operator architecture

**Status:** Phase 7 implementation in progress. The initial workload trust contract is accepted in [ADR-0007](../../rivergate/docs/decisions/0007-operator-identity.md). Implementation must use Kubebuilder v4/controller-runtime, not a handwritten controller loop.

## Boundary and responsibilities

The operator is an API client. It authenticates Kubernetes workloads to Rivergate, retrieves only values authorized by Rivergate, writes target Kubernetes Secrets, reconciles refresh and deletion policy, and publishes non-sensitive status. It never accesses PostgreSQL, runs business policy locally, or persists source values in CRDs, logs, events, or status. One management dashboard remains the product UI; Kubernetes users interact through CRDs and Rivergate API.

## Initial API refinement

- `RivergateStore` (namespaced) references an explicitly configured cluster ID. The Rivergate API origin is pinned in the operator deployment configuration, never supplied by a user-controlled CRD, so a workload JWT cannot be redirected to an attacker-controlled endpoint. The resource contains no access token, JWT, secret value or private key. Initial support is namespaced only; cluster-scoped stores and cross-namespace references are deferred.
- `RivergateSecret` names a store, organization/project/environment/secret path or stable secret ID, refresh interval, target Secret name/type, allowed key mapping, and creation/deletion policy.
- Status contains observed generation, sync condition, last successful sync time, source version identifier, retry-after/error category and sanitized message. It never contains values, tokens, full provider responses or secret-derived hashes.

Validate API schema for path syntax, durations, key mapping, size and mutually exclusive fields. Prefer immutable store identity references or generation-tracked updates so controller changes are predictable.

## Workload identity

The accepted initial contract uses a projected short-lived Kubernetes ServiceAccount JWT with an explicit Rivergate audience. Rivergate directly validates its signature against an administrator-configured issuer/JWKS trust, including exact issuer and audience, expiry/not-before, and workload subject. The exact trusted cluster, namespace and ServiceAccount UID/name maps to an explicitly provisioned Rivergate machine principal. The principal joins an organization with the membership-only `machine` role, which grants no actions. A human administrator then grants only the required scoped policy, preferably at the exact secret. Claims and CRD fields cannot grant or expand scope. The chart mounts the controller ServiceAccount's Kubernetes API token for controller-runtime and separately projects the Rivergate-audience token; the first token is constrained to namespace-scoped Kubernetes RBAC.

After validation, Rivergate exchanges the projected JWT for a revocable five-minute opaque Rivergate bearer token. The operator keeps that token in memory and refreshes it from a still-valid projected JWT. CRDs, logs, events, status and Kubernetes Secrets must not contain the JWT or Rivergate token. TokenReview is deferred from the initial trust mode because it requires reviewer credentials and Rivergate-to-cluster connectivity; it must not be a silent fallback. These trust details are the accepted initial contract and must be preserved by implementation.

## Reconciliation flow

1. Resolve store and referenced ServiceAccount; validate scope and current generation.
2. Obtain a short-lived projected ServiceAccount JWT and exchange it for a short-lived Rivergate authorization token under the approved ADR-0007 trust contract.
3. Fetch only the specified authorized secret value through the public API with strict timeout, response cap and no shared cache.
4. Create/update target Kubernetes Secret using a narrow field mapping. Record source version and success time only in status. On unchanged version, avoid unnecessary writes and workload rollouts.
5. On API failure, preserve last-known-good target, set a sanitized condition, use bounded exponential backoff, and honor API rate limits/Retry-After. Revoking Rivergate authorization prevents future reads but does not erase a value already delivered into Kubernetes; operators must delete the target under their incident or revocation procedure.
6. On deletion, apply explicit policy: retain target, delete target if controller-owned, or orphan. Owner references are used only for same-namespace owned resources; cross-namespace references are prohibited.

Kubernetes Secrets necessarily contain plaintext at the API layer. Require customers to enable Kubernetes encryption at rest, limit etcd and API access, use namespace-scoped RBAC, and protect node access. No design can conceal the delivered value from a sufficiently privileged cluster administrator.

## RBAC and controller safety

The chart watches only its release namespace. Its namespaced Role permits get/create/update/patch/delete for Kubernetes Secrets in that namespace but does not list them; reconciliation directly reads only a declared target, refuses to overwrite a Secret without its own source-UID marker, and writes no cross-namespace target. Install into a dedicated namespace whose Secret contents are accessible only to the intended workloads and operator. The controller does not read other ServiceAccounts or request TokenReview. Avoid logging Kubernetes Secret objects or diffs. Work queues use controller-runtime retry limiting; reconciliation is idempotent, cancellation-aware and bounded. Do not trigger rollouts unless configured and source version changed.

## Packaging and tests

Generate CRDs/RBAC with Kubebuilder v4/controller-tools. Package manager, CRDs, samples and RBAC in Helm with CRD upgrade notes. Test pure reconciliation logic, API error/retry behavior, deletion policy, status sanitization, envtest API behavior, Kind integration, upgrade and outage recovery. Verify least-privilege rendered RBAC and audit events for each delivered value.
