# Adding a runner provider

SpotCI's controller works with pool targets, observed instance identities and explicit worker retirement. A provider implements the compute operations and optional worker enrollment and runtime services. Scheduling, GitHub integration, recovery, the API, console and MCP use the existing contracts.

## Compute

Implement `internal/fleet.Provider` in a package under `internal/providers/<provider>/compute`.

- `Observe` returns the desired pool capacity and authoritative instance inventory. Use opaque instance IDs, a stable worker name, a generation, a location and an optional native console URL. Report pending and retiring instances until the provider confirms their disposition. An incomplete inventory or transport error must return an error.
- `Resize` takes an absolute target and enforces the configured hard limit. Repeated calls for an already accepted target must avoid additional allocations. Reductions must preserve running workers.
- `Delete` retires an identified instance and releases its desired slot. A replay after a lost response must never decrement capacity twice or affect a neighboring worker.

Register a `fleet.PoolFactory` in the controller composition root. The same factory supplies physical groups to the single-pool, adaptive-size and regional paths. See the Google and AWS compute implementations for managed-group examples.

For a cloud that creates individual machines, use `fleet.NewLeasedPool`. Implement `placement.Provider` with idempotent `Ensure`, `Poll` and `Retire` operations. An `Ensure` request has a durable ID and generation. Use an ownership marker that can be found after an ambiguous create response. A canceled request must remain tombstoned if a delayed create reaches the provider. Only authoritative exhaustion, disappearance or loss releases the corresponding reservation.

Supply a `fleet.LeaseStore` scoped to each installation and physical pool. Its update callback must commit atomically on success and preserve the previous value on error. The adapter commits a reservation before invoking the provider, counts pending and retiring reservations against capacity and reconciles repeated operations after a controller restart. The controller owns the GitHub job association.

The [DigitalOcean-shaped simulated driver](../internal/providers/digitalocean/simulated/driver.go) exercises individual allocation, numeric IDs, delayed creation and deletion, and a lost create response. It requires explicit standard-priced capacity selection. Its tests exercise the same controller routes as other providers. A real DigitalOcean installation needs a separate live provider, enrollment and infrastructure implementation.

## Worker enrollment

Implement the worker boot source for metadata discovery and credential proof. Verify the proof server-side before accepting a worker event. Bind the authenticated instance to its account, pool, identity and persisted generation. Keep infrastructure credentials outside the runner job's environment. If the provider offers interruption notifications, feed them into the common supervisor lifecycle. Inventory reconciliation must recover when a notification is missed.

Keep region and image mappings, native errors and cloud SDKs inside the provider packages. Add installer validation for accounts, quotas, allowed regions, pricing mode and required permissions. Explicitly describe standard-priced capacity and features that have no equivalent on the provider.

## Verification

Run `make test-providers`. This includes the shared pool behavior contract in `internal/providertest`, the full controller lifecycle tests, and a dependency check that rejects cloud-specific dependencies inside provider-neutral packages. Add the new provider to the shared tests and use fault injection for ambiguous responses, delayed inventory, repeated retirement and stale generations.

Before declaring live support, exercise installation, a private GitHub Actions workload, retirement, recovery, cost reporting and removal in an isolated account. Document the required permissions and worker trust model.
