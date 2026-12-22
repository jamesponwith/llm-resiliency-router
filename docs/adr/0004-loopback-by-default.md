# 0004: Bind loopback by default; network exposure is opt-in

Date: 2026-12-22
Status: accepted

## Context

SPEC makes auth a non-goal because the router "runs in a trusted personal
environment", but the default `listen: :8484` bound every interface. Anyone
who cloned the repo and ran it exposed their provider keys — and, since #28,
an OAuth subscription token — to their whole network, with any path and
method forwarded upstream. The non-goal was a premise the code did not keep.

## Decision

Default `listen` to `127.0.0.1:8484`. A non-loopback `listen` still works
but must be written in config, and logs a startup warning. Auth stays a
non-goal: exposure is delegated to a reverse proxy or tailnet ACL.

## Consequences

Safe for anyone running it as shipped; the Operate probe already targets
loopback. Breaking for a deployment that relied on the implicit `:8484`
(remote clients, Docker port publishing) — it must now set `listen` itself.
If LAN serving becomes common, the upgrade is a router token carried in the
client's `Authorization` header and stripped before forwarding; that is a
SPEC change, not a config knob.
