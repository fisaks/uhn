# UHN Sandbox Design & Guarantees

## Overview

UHN executes user-authored automation rules inside a **Linux sandbox** to ensure safety, stability, and isolation from the host system.

The sandbox is designed to:

- prevent accidental or unintended damage to the host
- contain runaway or buggy rule code
- enforce resource limits
- provide predictable runtime behavior
- remain simple, auditable, and maintainable

This document describes **what the sandbox guarantees**, **what it does not**, and **why specific design choices were made**.

---

## Threat Model

The UHN sandbox is designed for **single-tenant home automation**:

- The runtime executes code authored by the system owner
- The primary goal is to protect the **host system**
- The sandbox must tolerate bugs, infinite loops, memory leaks, and misuse of APIs

This is **not** a cloud-grade multi-tenant security boundary.

---

## High-Level Architecture

Sandbox execution is split into **four clearly separated roles**, each with a strict responsibility boundary:

1. **uhn-master** (Node.js, unprivileged)
   - Orchestrates the overall system
   - Generates sandbox configuration
   - Communicates with the runtime via explicit IPC
   - Does not perform privileged operations
   - Does not execute sandboxed code

2. **uhn-sandbox-launcher** (unprivileged)
   - Entry point for sandbox execution
   - Validates arguments and configuration paths
   - Spawns the privileged setup process
   - Remains alive for the entire sandbox lifetime
   - Exits when the sandbox terminates

3. **uhn-sandbox-setup** (Go, runs as root briefly)
   - Applies cgroup limits
   - Creates Linux namespaces
   - Constructs the sandbox filesystem
   - Performs `chroot()`
   - Drops privileges permanently
   - Swap the setup process with sandboxd binary `exec()` (same PID, new image) in normal operation.
   - **Remains alive as root only when `network: "debug-attach"` is used**, acting as a host-side debug forwarder port

4. **uhn-sandboxd** (Go, unprivileged)
   - Acts as the sandbox **supervisor**
   - Launches and monitors the rule runtime
   - Manages process groups and signal forwarding
   - Does **not** execute user-authored rules
   - Does **not** communicate directly with uhn-master

5. **uhn-runtime** (Node.js, unprivileged)
   - Executes user-authored automation rules
   - Implements the rule engine
   - Communicates with uhn-master via explicit IPC
   - Runs fully inside the sandbox under sandboxd supervision

Only **uhn-sandbox-setup** runs as root, and only until the sandbox is fully constructed.
After `exec()`, no privileged process remains except in explicit debug-attach mode.

---

## Security Guarantees

### Filesystem Isolation

- The sandbox runs in a **private mount namespace**
- The process is confined using **`chroot()`**
- The sandbox root filesystem is **explicitly constructed**
- Only explicitly bind-mounted paths exist inside the sandbox
- Host filesystem paths are not reachable except where intentionally mounted

Filesystem behavior:

- System directories (`/bin`, `/lib`, `/usr/bin`, etc.) are bind-mounted **read-only**
- Runtime code is mounted from explicit host paths
- The sandbox root itself is not writable

Writable locations are intentionally limited to:

- `/tmp` (tmpfs)

The `/dev` filesystem is mounted as a `tmpfs`, populated with a minimal and explicit
set of character devices (`null`, `zero`, `random`, `urandom`), and then
**remounted read-only**. Sandboxed processes cannot create, remove, or modify
device nodes.

---

### Privilege Isolation

- The sandbox runtime executes as the fixed, dedicated user **`uhn-sandbox`** (no login, no home, owns nothing)
- The user is not configurable. `uhn-sandbox-setup` is setuid root, so `os.Getuid()` is the calling supervisor; setup refuses to start if `uhn-sandbox` is missing, is uid/gid 0 or has the same uid as the caller
- Because the uid differs from the supervisor's (uhn-master / edge), the sandbox cannot read `/proc/<supervisor>/environ`, walk out through `/proc/<supervisor>/root` or signal the supervisor
- All supplementary groups are dropped
- Privileges are permanently dropped via `setuid` / `setgid`
- `PR_SET_NO_NEW_PRIVS` is enforced
- No Linux capabilities are granted

Once privileges are dropped, they **cannot be regained**.

---

### Resource Limits

The sandbox uses **cgroups v2** to enforce:

- Memory limits (`memory.max`)
- Process count limits (`pids.max`)

Each runtime gets its own cgroup, `/sys/fs/cgroup/uhn-runtime-<cgroupName>` (for example `master`, `edge1`), so runtimes do not share limits. `cgroupName` is part of the sandbox config (`^[a-z0-9][a-z0-9-]{0,31}$`). Empty cgroup directories are left behind after a stop and reused by name.

#### Stopping a sandbox

The supervisor cannot `kill()` the sandbox (different uid, `EPERM`). Instead setup chowns the cgroup's `cgroup.kill` to the caller's real uid, and the supervisor stops the sandbox by writing `1` to it (needs kernel 5.14+). `uhn-sandbox-launch` does this 3 s after it forwards a stop signal and after the sandbox exits; the supervisors also do it when cleaning up an orphaned sandbox.

This prevents:

- fork bombs
- runaway memory usage
- host resource exhaustion

---

### Process Visibility

- The sandbox does **not** use PID namespaces
- Processes may observe numeric host PIDs via `/proc`
- The runtime runs as another uid than the supervisor, so it cannot signal, trace or read the `/proc` entries of the supervisor

PID visibility is informational only and does not grant authority.

---

### `/proc` Handling

- A fresh `/proc` filesystem is mounted inside the sandbox
- Mounted with `nosuid`, `noexec`, and `nodev`
- Prevents access to device-backed or executable paths

The `/proc` mount reflects only what the kernel exposes to the sandboxed process.

---

### Network Isolation

The sandbox uses **Linux network namespaces** to strictly control network access.

By default:

- The sandbox runs in a **private network namespace**
- No external network interfaces are present
- No outbound or inbound network access exists
- Only the loopback interface may be enabled (depending on configuration)

---

### Network Modes

#### `network: "none"`

- A private network namespace is created
- No network interfaces are enabled
- All network access is disabled

#### `network: "lo"` 

- A private network namespace is created
- Only the loopback interface (`lo`) is enabled
- No external connectivity is possible

#### `network: "full"`

- No network namespace is created
- The sandbox shares the host network stack
- Full network access is available

#### `network: "debug-attach"`

This mode exists **exclusively for debugging**.

- The sandbox runs in a private network namespace
- Only loopback is enabled inside the sandbox
- The sandbox has no external network access
- A host-side debug forwarder bridges connections into the sandbox

---

### Debug Listen Address

When using `network: "debug-attach"`:

```
debugListen: "0.0.0.0:<port>"
```

- Controls where the host-side debug forwarder listens
- The sandbox itself always listens on `127.0.0.1`
- Firewalling and access control are the responsibility of the host

#### Debug port ranges

Master and edge use separate port ranges to avoid collisions when running on the same host:

| Instance | Range | Default | Notes |
|----------|-------|---------|-------|
| Master | 9240–9250 | 9250 | Exposed via docker-compose port mapping |
| Edge | 9251–9299 | Auto (FNV hash of edge name) | Host networking, no mapping needed |

Edge auto-port is deterministic: `edge1` → 9290. Configurable via the system UI (per-instance).

Validation is enforced in the UI, master backend, edge config, and edge runtime command handler.

Debug mode ends by itself after `UHN_DEBUG_MAX_MINUTES` (default 120, `0` = never). The master and each edge keep their own timer; the edge switches itself back to normal mode without any message from the master.

#### Debug mode in Docker (production)

In development, debug mode uses `pnpm tsx --inspect` on TypeScript source files. In production Docker images, `tsx` is not available (dev-only dependency). The runtime detects this by checking if `.ts` source files exist:

- **Dev (TS source exists):** `pnpm tsx --inspect=127.0.0.1:<port> src/rule-runtime.ts`
- **Prod (no TS source):** `node --inspect=127.0.0.1:<port> dist/rule-runtime.js`

Both modes use the same sandbox `debug-attach` network configuration and debug forwarder.

#### Source maps

All rule-runtime packages are compiled with `sourceMap: true` and `inlineSources: true`:

- `@uhn/rule-runtime`
- `@uhn/blueprint`
- `@uhn/common`
- `@uxp/common`

`inlineSources` embeds the original TypeScript in the `.map` files, so no source files need to be present in the production Docker image. Source maps have no runtime performance cost — Node.js only reads them when a debugger attaches.

The blueprint is recompiled with source maps by the master when debug mode is enabled (via the system UI). This covers both the rule-runtime framework code and user-authored blueprint rules.

VS Code attaches via `sourceMapPathOverrides` to map sandbox paths (e.g. `/uhn-workspace/blueprint/active/src/*`) to local source files.

---

## Lifecycle & Supervision Guarantees

- **uhn-sandbox-launcher** remains alive for the entire sandbox lifetime
- **uhn-sandbox-setup** is started by the launcher and performs privileged setup
- In normal operation, **uhn-sandbox-setup `exec()`s into `uhn-sandboxd`** (same PID, new image)
- In `network: "debug-attach"` mode, **uhn-sandbox-setup stays alive** and spawns `uhn-sandboxd` as a child while also running the host-side debug forwarder
- **uhn-runtime** always runs under `uhn-sandboxd` supervision
- If the launcher exits, the sandbox is terminated
- If the runtime exits, the launcher exits with the same status
- All processes spawned by uhn-sandboxd run in a dedicated process group
- Signals are forwarded and process trees are terminated deterministically

---

## What the Sandbox Does *Not* Guarantee

The sandbox intentionally does **not** provide:

- Multi-tenant isolation
- If the kernel itself has a vulnerability, the sandbox does not try to stop an attacker from exploiting it.
- Complete concealment of host process existence
- Deterministic timing or real-time execution guarantees
- Defense against malicious code designed to exploit the kernel

These are out of scope for UHN’s deployment model.

---

## Design Decisions & Rationale

### No PID Namespaces

PID namespaces are intentionally not used:

- They significantly complicate supervision semantics
- They interact poorly with Go’s execution model
- They risk breaking the supervisor model (launcher → sandboxd → runtime).
- PID visibility alone does not grant control
- `pids.max` cgroup limits already cap damage

This preserves a simple and reliable lifecycle relationship.

---

### No Shell Usage

The sandbox infrastructure itself never invokes a shell; any shell execution must be explicitly requested as a binary by the sandboxed process.

- No environment-based command expansion
- No globbing
- No implicit command parsing

All execution uses `execve` semantics with explicit arguments.

---

### Executable Exposure

The sandbox runtime and supervisor are exposed via **explicit bind-mounted executable paths**.

- No writable executable locations
- No dynamic executable discovery
- No file descriptor–based execution

This keeps execution paths explicit and auditable.

The tools directory (`UHN_SANDBOX_PATH`, default `/usr/lib/uhn`) is bind-mounted onto
`/usr/lib/uhn` inside the sandbox root, and `uhn-sandboxd` is exec'd from there. It must be a
**real directory** that holds the tool binaries. If it is a symlink (for example to a build
directory), the mount lands outside the sandbox root and the exec fails with "no such file or
directory"; `uhn-sandbox-setup` refuses to start in that case. On a dev machine
`make build-uhn-tools` builds into `bin/` and copies the tools to `/usr/lib/uhn` with `sudo`.

---

### pnpm and Development Mode

pnpm uses symlink-heavy `node_modules` layouts that are not compatible with minimal chroot environments.

UHN handles this distinction **outside of the sandbox**:

- `uhn-master` detects whether the system is running in development or production mode
- Based on this, it generates and passes an explicit sandbox configuration
- In **development mode**, `uhn-master` may expose a broader set of filesystem paths (e.g. the full monorepo) so that tooling and dependencies resolve correctly
- In **production mode**, only the minimal set of runtime artifacts is present on the host and therefore exposed to the sandbox

The sandbox implementation itself does **not** change between development and production; it strictly enforces the configuration it is given.

---

## Sandbox Contract (Invariants)

The following conditions must always hold:

- No writes to host filesystems
- No unintended network access
- No privilege escalation
- All runtime paths are sandbox-relative
- The launcher acts as a lifetime anchor; uhn-master supervises and restarts the sandbox as needed.
- sandboxd never executes user-authored rule code

Any change violating these invariants is a **security regression**.

---

## Pipe-based IO in the Sandbox

### Why the sandbox uses pipe-based IO (no TTY / PTY)

The sandbox supervisor intentionally uses **pipe-based stdin/stdout/stderr forwarding**
instead of attaching sandboxed processes directly to the host terminal or allocating
a PTY.

This is a **deliberate design choice** to keep the sandbox **predictable, secure,
and easy to reason about** under strict isolation.

---

### What this means in practice

Sandboxed processes:

- Do **not** run with a controlling terminal
- Are **non-interactive** by default
- Receive input and produce output via pipes
- Do **not** support job control, readline, or full-screen TUI tools

This behavior is intentional.

---

### Why the host terminal is not attached directly

Directly connecting the sandboxed process to the host terminal:

```go
cmd.Stdin  = os.Stdin
cmd.Stdout = os.Stdout
cmd.Stderr = os.Stderr
```

creates **ambiguous execution semantics** inside a sandbox:

- The process may *appear* interactive
- No controlling TTY is actually available
- Signal delivery becomes unreliable
- Some programs block or fail unexpectedly

This “half-interactive” mode is fragile and difficult to reason about when using
namespaces, mount restrictions, and other sandboxing mechanisms.

---

### Why a PTY is not allocated by default

Allocating a PTY requires **explicit policy changes**, including:

- Mounting `devpts`
- Providing `/dev/ptmx`
- Allowing session leadership (`setsid`)
- Allowing execution of system binaries in interactive contexts
- Potentially relaxing other sandbox restrictions

While PTYs are useful for **fully interactive debugging**, they are not required
for normal sandbox operation and significantly increase complexity.

---


### Interactive debugging

For debugging purposes, it is possible to execute a `bash` shell inside the
sandbox and inspect the environment or issue simple commands.

This debug shell runs using the same **pipe-based IO model** as normal sandbox
processes. As a result:

- Input and output are forwarded via pipes, not a terminal
- There is no job control or readline support
- Signal handling is minimal
- Output formatting may appear **raw or unpolished**

This mode is intended for **basic inspection and troubleshooting**, not for
full interactive terminal usage.

---

## Running in Docker

The sandbox runs inside Docker containers (uhn-master and edge) in production. This requires specific Docker configuration:

### Container privileges

- `privileged: true` — needed for `unshare()`, `chroot()`, `mount()`, `mknod()`, and cgroup operations
- `cgroup: host` — shares the host cgroup namespace so the sandbox can create cgroups and write to `memory.max`, `pids.max`, `cgroup.procs`

Without these, the sandbox fails at cgroup creation or cgroup file writes (permission denied).

### Alpine base image

Production containers use Alpine (musl libc). The sandbox must mount `/usr/lib` in addition to `/lib` and `/usr/bin` because Node.js on Alpine links against `libstdc++.so.6` and `libgcc_s.so.1` in `/usr/lib/`. The `/lib64` mount is skipped on Alpine (only exists on glibc systems like Debian/Ubuntu).

### Blueprint dependencies

On the dev laptop, `UHN_RUNTIME_PATH` points to the uxp monorepo root. The entire monorepo is mounted as `/uhn-runtime` inside the sandbox, so pnpm's workspace module resolution provides all blueprint dependencies.

In Docker, the runtime image is a stripped-down copy without the full monorepo structure. Blueprint dependencies (`@uhn/blueprint`, `luxon`, `nanoid`, `uuid`, etc.) are pre-built as symlinks at `/uhn-blueprint-deps/node_modules` in the edge Docker image. The sandbox-setup bind-mounts this to `/uhn-workspace/blueprint/node_modules` inside the chroot, so Node's module resolution finds them when walking up from the blueprint code. The pre-built deps must match the allowed dependencies in the master's blueprint compiler (`allDeps` in `blueprint-compiler.util.ts`).

### Container user

The container starts as root (needed for cgroup setup), then drops to the `uhn` user via `su`. The sandbox-setup binary has the setuid bit (`chmod u+s`) so it can escalate back to root for namespace/cgroup operations, then permanently drops privileges to the separate `uhn-sandbox` user before exec'ing sandboxd. Both Dockerfiles create that user (`adduser -S`).

Files the sandbox reads must be world-readable, since it runs as another uid: `/uhn-runtime`, `/uhn-node`, `blueprint/active`, `blueprint/node_modules` and `sandbox/current/uhn-sandbox.json` (written 0644 by the launcher).

### Development machine

Create the user once: `sudo adduser --system --no-create-home --group uhn-sandbox`. Both devserver scripts (go-uhn and uxp) do this if it is missing. Then `make build-uhn-tools` to install the setuid setup binary.

---

## Summary

The UHN sandbox is intentionally:

- minimal
- explicit
- conservative
- auditable

It prioritizes correctness and clarity over maximal isolation and avoids complex mechanisms unless they provide clear security value.

---

