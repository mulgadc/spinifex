---
title: "Compute Process Isolation"
seoTitle: "Spinifex Compute Process Isolation — guest QEMU capability boundary"
description: "How Spinifex launches guest QEMU processes with no Linux capabilities, the launch prerequisite, and when running guests receive the protection."
category: "Security"
sections:
  - overview
tags:
  - security
  - compute
  - capabilities
  - qemu
  - hardening
resources:
  - title: "setpriv(1) — run a program with different Linux privilege settings"
    url: "https://man7.org/linux/man-pages/man1/setpriv.1.html"
  - title: "capabilities(7) — Linux capability concepts"
    url: "https://man7.org/linux/man-pages/man7/capabilities.7.html"
---

# Compute Process Isolation

> How Spinifex launches guest QEMU processes with no Linux capabilities.

## Table of Contents

- [The boundary](#the-boundary)
- [Launch prerequisite](#launch-prerequisite)
- [When existing guests receive the protection](#when-existing-guests-receive-the-protection)
- [Verifying a running guest](#verifying-a-running-guest)

---

## The boundary

Every guest QEMU process execs through `setpriv --ambient-caps=-all
--inh-caps=-all --no-new-privs --`. The exec'd QEMU starts with no
capabilities: with no file capabilities on the QEMU binaries, clearing the
ambient and inheritable sets leaves the child's permitted set empty, and
`no-new-privs` blocks any later gain through exec. The bounding set is left
untouched — with permitted empty and `no-new-privs` set it cannot be
exercised, and the daemon could not drop it anyway.

The daemon itself keeps its ambient set (`CAP_SYS_ADMIN`, `CAP_DAC_OVERRIDE`)
for its own privileged work; the boundary is between the host daemon and the
guest-facing process. A compromised guest-facing QEMU therefore holds no
kernel privileges to escalate with, whatever the guest achieves inside the
VM.

The wrapper changes no file descriptors: image and hard-kill fds and
`ExtraFiles` pass through exec unchanged, and `no-new-privs` does not affect
fds.

## Launch prerequisite

`setpriv` comes from util-linux, which is an Essential package on Debian and
Ubuntu and present on every supported node image, including the ISO's
debootstrap base. No new package dependency is added. If the binary is
missing at launch, `Config.Execute` fails before building the command and the
instance returns to its prior state through the normal not-started rollback;
the daemon log carries the resolution error.

The wrapper resolves `setpriv` once per launch and execs it directly, so a
package update that replaces the setpriv binary is picked up by the next
launch without a daemon restart.

## When existing guests receive the protection

The guarantee applies to QEMU processes launched after the upgrade. Guests
running across it keep their capability sets until their next stop and
start: `KillMode=process` means the daemon's restart does not signal guest
QEMU processes, and there are no automatic restarts (ADR-0003:S7) — the
timing of any restart stays with the operator.

## Verifying a running guest

A guest QEMU process under the wrapper reads zero in the four capability
fields the wrapper clears — `CapInh`, `CapPrm`, `CapEff` and `CapAmb` — of
`/proc/<pid>/status`. `CapBnd` is untouched by design: with permitted empty
and `no-new-privs` set the bounding set cannot be exercised. Reference
output for a guest-facing QEMU process:

```
CapInh:  0000000000000000
CapPrm:  0000000000000000
CapEff:  0000000000000000
CapAmb:  0000000000000000
```

A process that predates the upgrade reads non-zero masks — typically the
daemon's ambient set — until its next stop and start.

A process that predates the upgrade reads non-zero masks — typically the
daemon's ambient set — until it is stopped and started. The regression
`TestQEMULaunchDropsChildCapabilities` measures this property on every run:
it launches through the same `Config.Execute` path as a non-root identity
holding a seeded ambient capability and asserts the launched child reads zero
on all four fields.
