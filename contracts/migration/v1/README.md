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
