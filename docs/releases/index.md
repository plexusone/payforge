# Releases

Release notes, one file per version, newest first. The
[changelog](changelog.md) is generated from `CHANGELOG.json` and lists every
change with its commit.

The latest release, [v0.3.0](v0.3.0.md), says what is set to happen to a
subscription, keeps the customer portal from the spec, and checks that an account
is set up.

Before it, [v0.2.0](v0.2.0.md) sold through Stripe Managed Payments by default, or
in the account's own name.

[v0.1.1](v0.1.1.md) treated names under `localhost` as
loopback hosts: a test-mode key accepts them and a live key refuses them,
with or without a trailing dot.

[v0.1.0](v0.1.0.md) is the first release: a billing runtime for a product
described by a pricing spec, with startup checks, a free mode, a Stripe
adapter for checkout, the portal, Connect sales, catalog sync and webhooks, and
a lifecycle that turns provider state into entitlements.
