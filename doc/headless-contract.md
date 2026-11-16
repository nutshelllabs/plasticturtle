# Headless contract: `plasticturtle vm`

The `vm` command group runs macOS guests for programs rather than people. A
caller names each VM with its own `--key`, hands over a resolved config as JSON,
and gets JSON back. There is no shell attached, no project file, and no trust
prompt.

This document is the contract. A unit test (`internal/headless`) keeps its code
table equal to the code set in Go, so a code cannot be added, renamed or
removed in one place only.

## Overview and invariants

- **Held lifecycle.** A held VM is a clone the caller owns. No session count
  and no idle watcher ever tears it down. `vm stop` keeps its disk, and only
  `vm delete` removes the clone.
- **Keyed by the caller.** Every verb except `list` and `version` takes
  `--key K`. The key is stored verbatim. Internally the VM's state ID is
  `hex(sha256("plasticturtle/vm-key\x00" + K))[:16]`. Callers never see or pass
  this ID. It is domain-separated, so no key can collide with an interactive
  project's state.
- **Clone names.** Held clones are named `pth-<16hex>-<8hex>`. Interactive
  clones are `pt-…`. A plasticturtle build from before held VMs existed sweeps
  `pt-…` clones it has no record for, and it never touches `pth-…`.
- **Separate from interactive use.** `plasticturtle list` and
  `plasticturtle ports --global` never show held VMs, and their garbage
  collection never deletes a held clone. A held record whose supervisor has
  died is force-stopped if it is still running and recorded `stopped`. It is
  not removed. An orphaned `pth-…` clone (no record claims it) is deleted.
- **Reconciled on every call.** Each verb takes its key's lock and reconciles
  the record with supervisor liveness before it acts.
- **Fail closed on the network.** `network` is required in the config. A
  `restricted` policy boots only behind the verified firewall shim
  (`plasticturtle setup`). Nothing in the headless path bypasses it.
- **Environment.** The supervisor and `tart` inherit the CLI's environment, so
  a caller may set `TART_HOME` or `TART_NO_AUTO_PRUNE` for the VMs it creates.
  `PT_SSH_USER` and `PT_SSH_PASSWORD` set the guest login (default
  `admin`/`admin`). `XDG_STATE_HOME` moves the state root, but only together
  with `TART_HOME` (next bullet).
- **One state root per tart home.** Clone ownership is decided per state
  root: the orphan sweep deletes any `pt-…` or `pth-…` clone that has no
  record under the state root of the plasticturtle invocation running it.
  Every invocation that shares a tart home must therefore share one state
  root. A caller that sets `XDG_STATE_HOME` for its held VMs must set
  `TART_HOME` as well. Otherwise an interactive `plasticturtle list` under
  another state root finds no record for those `pth-…` clones and deletes
  them, running or not.

## Versioning

`vm version` reports `contract`, an integer. It is bumped on any incompatible
change to this document: a removed or renamed verb, flag, field or code, or a
changed meaning. Additions are not incompatible: a new verb, a new optional
flag, a new output field, or a new code for a failure that had none. Callers
must ignore output fields they do not know.

The current contract is **1**.

## Verbs

Every verb takes the global `--json`. Output shapes below are the `--json`
output. Fields shown as `null` are `null` when they have no value. They are
never omitted.

### `vm create --key K --config -`

Validates the config on stdin and clones `image`. It boots the clone and waits
until the guest is ready: the supervisor's ssh connection is up, and a fresh
ssh dial has run `true`, which is the check `vm get` reports as `ready`, and
that check has kept passing, once a second, for a settle window of 15 s with
no failure. Then it returns, leaving the supervisor running detached.
`"ready": true` in this output means a command can be run at once.

The settle window exists because every boot of a macOS guest has one stall,
5–10 s wide, while its auto-login GUI session comes up: the guest is busy
enough that new ssh handshakes take longer than the 5 s probe bound. On a first
boot it can begin several seconds after the first passing check, so one pass
is not enough. A check that fails inside the window restarts it, counted from
the next pass. The supervisor log says `guest readiness lapsed after …` when
that happens.

```json
{"key":"K","name":"pth-…","image":"…","state":"running","ip":"192.168.64.5","ready":true}
```

Before cloning it checks what it can cheaply. A `restricted` policy needs the
verified shim (`firewall_unavailable`). A local `image` must exist
(`image_not_found`) and must not be running (`image_in_use`), because cloning
a live disk gives an inconsistent copy. A registry reference that is not
cached is pulled by the clone.

On **any** failure the clone and the record are removed, so `create` with the
same key can simply be retried. The failure's message ends with the tail of
the supervisor log. If the `create` process itself is killed while it waits,
the record can survive. `vm delete` then clears it.

A key that already has a VM fails with `already_exists`.

### `vm start --key K [--config -]`

Boots an existing stopped held clone, without cloning. It waits for the same
readiness check as `create`, including the 15 s settle window (the guest's
login stall comes once per boot, so a second boot has it too), and its output
is the same as `create`'s: `"ready": true` means a command can be run at once.

Without `--config` it reuses the config stored at create (or at the last
start). With `--config`, `image` must be absent or equal to the VM's image
(else `invalid_config`). `cpu` and `memory` are re-applied with `tart set`,
and `network` and `mounts` take effect. The firewall policy is read once at
boot, which is why `start` takes a config at all.

On failure the clone is kept, and the VM is `stopped` with `failure` recorded.
A running VM fails with `already_running`. A VM in `creating` or `stopping`
fails with `busy`.

### `vm stop --key K`

Graceful. It asks the guest to run `sudo -n shutdown -h now` over ssh and waits
for `tart run` to exit, bounded by 30 s. If the guest refuses or does not halt
in time, it falls back to `tart stop --timeout 0`, a power-off. The disk is
always kept.

```json
{"key":"K","state":"stopped","graceful":true}
```

`graceful` is `false` when the power-off fallback was used. Stopping a VM that
is already stopped succeeds and reports `graceful: true`, because nothing was
powered off. A VM in `creating` or `stopping` fails with `busy`.

### `vm delete --key K`

Stops the VM as `vm stop` does if it is running. Then it runs `tart delete`
and removes the VM's state.

```json
{"key":"K","deleted":true}
```

### `vm get --key K`

```json
{
  "key": "K", "name": "pth-…", "image": "…",
  "state": "running", "ready": true, "ip": "192.168.64.5",
  "cpu": 4, "memory": 8192,
  "network": {"policy": "restricted", "allow": ["github.com"]},
  "created_at": "2026-11-15T12:00:00Z",
  "failure": null
}
```

- `state` is one of `creating`, `running`, `stopping`, `stopped`. It is the
  record reconciled with supervisor liveness and `tart list`.
- `ready` is `true` only if a fresh ssh dial and a trivial command (`true`)
  answer within 5 s. It is attempted only when `state` is `running`.
  `tart list` reports a hung guest as running, so `ready` never comes from it.
- `ip` is `null` unless the VM is running.
- `cpu` and `memory` are the config's values, and `null` means inherited from
  the image.
- `failure` is `{"code","message"}` for the last failed boot or unexpected
  stop, and `null` otherwise. A successful `start` clears it.

### `vm list`

A JSON array of `get`-shaped objects, one for every held VM, sorted by key.
Interactive instances are never listed.

### `vm version`

```json
{"plasticturtle":"v1.2.3","contract":1,"tart":"2.41.1"}
```

### `vm exec --key K [flags] -- argv...`

Runs one command in a running held VM over the CLI's own ssh connection (the
guest login of the Environment bullet above). It is a transport, not a verb
with output: stdin, stdout and stderr are the remote command's own, so its
outcome travels in-band on `--result-fd` and in the exit status.

| flag | meaning |
|---|---|
| `--key K` | the VM; it must be `running` (`unknown_key`, `not_running`) |
| `--workdir D` | run the command in guest directory `D` |
| `--env K=V` | set `K` in the command's environment (repeatable) |
| `--env-from K[=HOSTVAR]` | set `K` to this process's `HOSTVAR` (default `K`) (repeatable) |
| `--tty` | allocate a PTY |
| `--result-fd N` | write the result object to inherited descriptor `N` (N ≥ 3) |

Everything after `--` is the command's argv. `--` is required, and the argv
must not be empty.

**argv is preserved exactly.** Each element is single-quoted for a POSIX
shell, the elements are joined with spaces, and `exec ` is put in front. The
guest login shell parses that string, as it does for OpenSSH, but the quoting
makes the guest see exactly the caller's argv: spaces, quotes, `$`, newlines
and empty elements included. This differs from `ssh host args`, which joins its
arguments unquoted so that the remote shell re-splits and expands them. To run
shell syntax, pass it explicitly: `-- sh -c 'cmd1 | cmd2'`.

**Streams.** Without `--tty` there is no PTY, and stdin, stdout and stderr are
byte-exact and streamed: nothing is buffered beyond ssh's own window. EOF on
the CLI's stdin closes the remote stdin. When the remote command exits, `exec`
returns once its stdout and stderr are written, without waiting for its own
stdin to reach EOF. Under `--tty` the guest's terminal line discipline sits
between the streams, stderr is merged into stdout, and byte-exactness is **not**
promised. If the CLI's stdin is a terminal, `--tty` sizes the PTY like it and
puts it in raw mode for the duration. No window-size changes are forwarded.

**Result object.** With `--result-fd N`, exactly one JSON line is written to
descriptor `N`, then `N` is closed. It is one of

```json
{"result":"exit","exit_code":0}
{"result":"signal","signal":"TERM","core_dumped":false}
{"result":"error","error":{"code":"env_refused","message":"…"}}
```

- `exit`: the remote command exited with `exit_code`.
- `signal`: the remote command was killed by `signal` (the name without
  `SIG`).
- `error`: the remote command did not run to an exit status. Every failure
  before it started (`usage`, `invalid_argument`, `unknown_key`,
  `not_running`, `busy`, `argument_too_large`, `guest_unreachable`,
  `workdir_not_found`, `env_refused`) means it **did not run**.
  `transport_lost` means it was started and the connection or channel ended
  without an exit status or exit signal: whether and how it finished is
  unknown.

The result object is authoritative. The exit status is the remote exit code
for `exit`, and **255** for everything else, which is also what a remote
`exit 255` gives.

**Nothing is added to the remote's streams.** `exec` never writes to stdout.
Without `--result-fd`, a failure *before the command started* is reported on
stderr: as one `{"error":{"code","message"}}` line under `--json`, or one
`error: <code>: <message>` line without it. A `transport_lost`, a signal or an
exit adds nothing. With `--result-fd`, failures go only to the descriptor. An
unusable `--result-fd` (below 3, or not open) is `invalid_argument` on stderr.

**Environment.** `--env` and `--env-from` are sent as SSH `env` requests,
each with want-reply, before the command starts, and never in the command
string. The guest's sshd must list each name in `AcceptEnv` (for example a
drop-in in `/etc/ssh/sshd_config.d/`; macOS starts sshd per connection, so no
restart is needed). Any refusal closes the session before anything runs and
fails with `env_refused`, whose message names the variable and never its
value. Names must match `^[A-Za-z_][A-Za-z0-9_]*$`. An unset `HOSTVAR` is
`invalid_argument`. A `--env` value is visible in the host's process list
(it is in the CLI's argv); an `--env-from` value is not. Neither appears in
the guest's process list.

**Workdir.** Before the command, a probe session on the same connection runs
`cd -- <D>`. If it fails, `exec` fails with `workdir_not_found` and nothing
runs. The command string is then `cd -- <D> && exec …`.

**Argument ceiling.** If the command string (workdir wrapper plus quoted argv)
is longer than **261,120 bytes** (`MaxCommandBytes`, 256 KiB − 1 KiB), `exec`
fails with `argument_too_large` before dialing. Above sshd's packet cap the
guest drops the connection rather than reporting an error, so the ceiling is
enforced here. Large data belongs on stdin. See Measured limits for the
ceiling this client was measured against: 262,121 bytes, 1,001 above
`MaxCommandBytes`.

**Concurrency.** Each `vm exec` is its own process with its own ssh
connection, and nothing in plasticturtle serialises them; any number may run
against one key. The guest's sshd has the default `MaxStartups 10:30:100`:
with more than 10 unauthenticated connections at once it starts dropping new
ones, which surfaces as `guest_unreachable`. 8 concurrent execs on one VM are
tested.

**Killing `exec` does not kill the remote command.** With no PTY there is no
SIGHUP: when the client dies, sshd closes the command's pipes and sends no
signal. The command ends only if it reads EOF on stdin or stops on a write
error. No signal is forwarded. To stop guest work, have the command report its
process group (sshd puts each command in its own session, so `ps -o pgid= -p
$$` from a `sh -c` wrapper), and end the group from a second exec: `vm exec
--key K -- kill -- -<pgid>`.

## Config schema

`create` and `start` read one JSON object on stdin. Parsing is strict: unknown
fields, a second value after the object, and unreadable stdin all fail with
`invalid_config`.

| field | type | required | meaning |
|---|---|---|---|
| `image` | string | yes (`create`); optional (`start`) | local VM name or OCI reference to clone |
| `cpu` | integer ≥ 1 | no | vCPUs; absent inherits the image's |
| `memory` | integer ≥ 512 | no | MiB; absent inherits the image's |
| `network` | object | **yes** | `{"policy":"open"}` or `{"policy":"restricted","allow":[…]}` |
| `mounts` | array | no (default `[]`) | directory shares, see below |

`network.allow` is allowed only under `restricted`. Each entry is an exact
domain (`github.com`) or a single leading wildcard label
(`*.githubusercontent.com`). These are the same rules as a `.plasticturtle`
file's `network:` block. Entries are lowercased and de-duplicated. An empty
allowlist under `restricted` denies all egress.

Each mount is `{"name","host_path","read_only"}`. `name` matches
`[a-zA-Z0-9_-]+` and is unique. `host_path` is an absolute path to an existing
directory. `read_only` is a boolean. No project share is implied.

## Error envelope

Under `--json` every invocation writes exactly one JSON document to stdout:
the success object above, or

```json
{"error":{"code":"unknown_key","message":"no vm with this key"}}
```

Usage errors (an unknown flag, a missing `--key`, an unknown verb) are
enveloped too, with code `usage`. `message` is for people. Branch on `code`.

`vm exec` is the exception: its stdout belongs to the remote command, so its
outcome goes to `--result-fd` (see `vm exec`).

Without `--json`, output is human text that is not part of this contract, and
an error is one line on stderr.

## Error codes

| code | meaning |
|---|---|
| `usage` | the command line is malformed: unknown verb or flag, missing `--key` or `--config` |
| `invalid_argument` | a flag value is unacceptable: a `--key` that is empty, over 256 bytes, not UTF-8, or holds a control character |
| `invalid_config` | the config is unreadable, not strict JSON, or invalid, or `start --config` names a different image |
| `unknown_key` | no VM has this key |
| `already_exists` | `create` for a key that already has a VM |
| `already_running` | `start` for a VM that is running |
| `not_running` | the verb needs a running VM |
| `busy` | the VM is `creating` or `stopping`, or its lock could not be taken in time |
| `image_not_found` | `image` is not a local VM and could not be cloned |
| `image_in_use` | `image` is a local VM that tart lists as running |
| `firewall_unavailable` | a `restricted` policy, but the firewall shim is not installed and verified |
| `firewall_refused` | the firewall shim exited during boot (`Softnet process terminated prematurely`) |
| `vm_limit` | the host already runs as many macOS guests as Virtualization.framework allows |
| `boot_failed` | the VM did not come up: no address, no ssh, a timeout, or `tart run` exiting otherwise |
| `tart_failed` | a tart command failed, or a running VM's `tart run` exited on its own |
| `guest_unreachable` | `exec`: the ssh dial or handshake failed, or the guest would not open a session, a PTY or the command; nothing ran |
| `env_refused` | `exec`: the guest's sshd refused an `--env`/`--env-from` variable (not in `AcceptEnv`); nothing ran |
| `argument_too_large` | `exec`: the command string is over `MaxCommandBytes`; refused before dialing |
| `workdir_not_found` | `exec`: the guest could not `cd` into `--workdir`; nothing ran |
| `transport_lost` | `exec`: the command started, then the connection or channel ended without an exit status or signal |
| `internal` | a plasticturtle bug or an unexpected host failure |

## Exit status

- `0` on success.
- `1` on any error, with or without `--json`.
- `vm exec`: the remote exit code when the result is `exit`, and `255` for
  everything else (a signal, and every error, usage errors included).

## Lifecycle

| from | event | to |
|---|---|---|
| (none) | `create` | `creating` |
| `creating` | boot succeeds | `running` |
| `creating` | create boot fails | (none): clone and record removed |
| `stopped` | `start` | `creating` |
| `creating` | start boot fails | `stopped`, with `failure`; clone kept |
| `running` | `stop` (supervisor SIGTERM) | `stopping`, then `stopped` |
| `running` | VM dies on its own | `stopped`, with `failure` |
| any | supervisor dies | `stopped` at the next reconcile |
| `stopped` | `delete` | (none) |
| `running` | `delete` | `stopping`, `stopped`, then (none) |

- **create** writes the record (`creating`) and spawns the supervisor. The
  supervisor clones, boots, waits for an address and for ssh, then waits until
  a fresh ssh dial runs `true` (the `ready` check), and keeps waiting until
  that check has passed every second for the 15 s settle window with no
  failure (the guest's login stall, once per boot, can start after the first
  pass). Only then does it publish `running`. A guest that never holds steady
  for the window within the boot timeout is a failed boot (`boot_failed`).
- A **failed create** deletes the clone. The supervisor records `stopped` with
  `failure`, and `create` reads it, then removes the record.
- **stop** sends the supervisor SIGTERM. The supervisor shuts the guest down
  (or powers it off), records `stopped` with `graceful`, keeps the state and
  the clone, and exits 0.
- **start** boots the kept clone through the same path. A failed start keeps
  the clone and records `stopped` with `failure`.
- **A VM that dies on its own** (the guest halts, `tart run` or the shim is
  killed) is recorded `stopped` with `failure`. The disk is kept.
- **A supervisor that dies** leaves a record that the next reconcile settles.
  The VM is force-stopped if it still runs, and the record says `stopped`.
- **delete** stops the VM if needed, deletes the clone and removes the record.

## Measured limits

Measured on tart 2.41.1 with `macos-golden-gate-base` (4 vCPU, 8 GiB) on an
M-series Mac. See `spikes/elf-tart-engine/findings.md`.

| what | measured |
|---|---|
| clone | 0.1 s (an APFS clone, no disk cost until the guest writes) |
| first boot to sshd | 15–16 s |
| start an existing clone to sshd | 6.5–7.3 s |
| graceful stop (guest shutdown to `tart run` exit) | 7.5–9.9 s |
| power-off (`tart stop`) | 0.2–0.3 s |
| `tart delete` | 0.9 s |
| concurrent macOS guests | 2. A third `tart run` exits 1 within 0.5 s (`vm_limit`). The two running guests are unaffected. |
| boot timeout | 120 s |
| graceful stop bound before power-off | 30 s |
| `ready` probe bound | 5 s |
| readiness settle window (the `ready` check must pass every second, no failure, before `running`) | 15 s |
| `vm create` to ready, open policy, with the settle window | 47–58 s (4 runs) |
| `vm start` of a kept clone to ready, with the settle window | 44–49 s (3 runs) |
| `vm exec` command string, longest the guest's sshd accepts from this (Go) client | 262,121 bytes; 262,122 drops the connection. `MaxCommandBytes` is 261,120, a margin of 1,001 bytes |
| `vm exec` of a trivial command, end to end (process start, dial, run) | 0.24–0.27 s |
| `vm exec` 100 MiB, byte-exact (sha-256 equal) | host→guest 0.9 s, guest→host 0.46 s, round trip through `cat` 0.66 s |
| `vm exec` concurrency | 8 concurrent 3 s execs on one VM: all exit 0, 3.5 s wall |

## `reverse_ports`

Added by plasticturtle-cve.3.

## Sleep and wake

Added by plasticturtle-cve.3.
