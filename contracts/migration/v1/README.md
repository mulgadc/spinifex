# Migration contract, version 1

This package owns the migration domain's account-termination participant declaration. The engine in `operator/accountlifecycle` imports it from here, not from `spinifex/domains/migration`.

The participant name is `migration`. It owns four classes:

- `connection`: the account's connection records in the shared `spinifex-migration-connect` bucket, with their idempotency and index keys.
- `assessment`: the account's assessment records, with their admission, summary, idempotency and index keys.
- `migration`: the account's migration records, with their admission, summary, idempotency and index keys.
- `artifact`: the account's files under `migration/<account>/` in the platform object store and in each owner node's OpenTofu work directory.

The shared bucket, its CA and keys of other accounts are not owned by any one account. The domain serves the routes of `contracts/accountlifecycle/v1` under the participant name.

Publishing this declaration does not compose the participant. An engine composes it only when its caller passes it.

Compatibility invariant: each change to the classes has a higher `DeclarationVersion`.

## Capability

Before the gateway admits migration work, it asks every configured gateway and daemon for its migration capability. Each process answers on `migration.v1.Capability.<role>.<node>`, with no queue group, where the role is `awsgw` or `daemon`. The reply carries the node, the role, the capability contract version and the wiring categories the process cannot prove. The gate opens only when every configured process of both roles replies once, with its own node and role, the current contract version and no missing category. A node that disables migration still answers, because it can serve later and must honour the seal.

## Service principal

`ServicePrincipal` is `migration.spinifex.com`. A role that a migration uses must trust it, and the caller who passes the role must be allowed `iam:PassRole` with `iam:PassedToService` equal to it.
