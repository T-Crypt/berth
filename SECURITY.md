# Security policy

## Supported versions

Only the latest minor release gets security fixes. If the latest release is
v0.6.1, fixes go into v0.6.x; older minor releases are not patched. Upgrade with
`berth update`, or download the latest release from GitHub. If a deb, rpm or
Arch package installed Berth, install the new package file.

## Reporting a vulnerability

Report privately through GitHub's private vulnerability reporting:

<https://github.com/T-Crypt/berth/security/advisories/new>

Do not open a public issue, and do not post the details in Discussions. This
project has no security email address; the advisory form is the only channel.

We aim to answer within 7 days. If the report is valid, we will agree on a
disclosure date with you and credit you in the advisory unless you ask us not
to.

## Scope

In scope:

- `berthd`, the daemon that holds the lease table and grants cards.
- The gateway on loopback, including its bearer API key.
- The harbor web UI and its HTTP routes.
- The trust model in `AGENTS.md`: the harbor and the gateway listen on loopback
  by default, and the gateway requires the node API key on every route. A
  report that a default install exposes either service wider than that, or
  bypasses the API key, is in scope.

Out of scope: a service the operator deliberately exposes with a non-loopback
`--listen`, vulnerabilities in the GPU driver or an inference engine, and
reports that need an already-compromised local account.

## Handling

We will confirm the report, reproduce it, and prepare a fix and a release.
We will keep you informed through the advisory.
