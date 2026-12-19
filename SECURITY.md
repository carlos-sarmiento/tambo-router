# Security policy

## Reporting a vulnerability

Please report security vulnerabilities privately through GitHub's private
vulnerability reporting:

<https://github.com/carlos-sarmiento/tambo-router/security/advisories/new>

Do not open a public issue, pull request or discussion for a security bug.

Include what you found, how to reproduce it, and the version, commit or image
tag you tested.

## Scope

Tambo mounts the Docker socket, which grants root-equivalent access to the
host, and its only access control is an optional shared bearer token. The
token covers `/v1/*` and `/health/downstreams` (which lists container names,
backend URLs and label rules); `/health` stays open for liveness probes and
reports only counts. Anyone who can set Docker labels on the host can claim
model routes, which is no more than the root access they already have. It is
meant to run on a private network
behind a gateway that handles user authentication (see the README). Reports
that only restate these documented properties are out of scope. Bugs that
bypass the bearer token check, reach containers or paths that were not
labelled for routing, or leak credentials are in scope.

## Supported versions

Only the latest commit on the default branch and the `latest` image are
supported.
