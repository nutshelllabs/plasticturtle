# Spike findings: elf sessions in tart macOS VMs behind the hardened softnet shim

Each step ends **PASS**, **FAIL** or **NOT RUN**, with the measured evidence.
The scripts that produced it are in [`scripts/`](scripts/) (stock `tart`, the
installed shim, plain `ssh`; no plasticturtle subcommand drives a VM).

| | |
|---|---|
| Date | 2026-11-15 (S1–S3) |
| Host | macOS 27.2.1 (26B131), Apple M2 Pro, 12 cores, 32 GiB RAM; ~22 GiB free on the data volume |
| tart | 2.41.1, Homebrew `openai/tools/tart`, `/opt/homebrew/bin/tart` (the tap's `softnet` 0.25.0 is installed but unused: the shim shadows it) |
| plasticturtle | fork at `d32769f` (`v0.1.0-5-gd32769f`); installed shim `~/.local/state/plasticturtle/firewall/softnet`, sha256 `e76446b0…`, root-owned setuid, built by go1.27.3 from `vcs.revision=d32769ff…`, `vcs.modified=false` |
| Base image | `ghcr.io/cirruslabs/macos-golden-gate-base:latest` = `@sha256:4859ea9483a1f6e377301f23a5243798044266a373fc36635e9dcd045e09292f` (50 GB disk, 38 GB on host; 4 vCPU, 8 GiB, 1024×768) |
| Xcode image | `ghcr.io/cirruslabs/macos-golden-gate-xcode:27.2` = `@sha256:d7641b1d985fd53fbac071c663bf249007b9b387e16b7d576144588acb1d93f9` (140 GB disk, 89 GB on host) |
| Guest | macOS 27.2 (26B123), OpenSSH_10.5p1 / LibreSSL 3.3.6 (the host client is the same version) |

## How to re-run

```sh
cd spikes/elf-tart-engine/scripts
./s2-lifecycle.sh            # S1 boot + S2 lifecycle; creates and deletes elfspike-s2
./s3-exec.sh                 # S3 a..h; creates and deletes elfspike-s3
S3_STEPS="b e" ./s3-exec.sh  # only some S3 sections
```

`lib.sh` holds the shared helpers (clone, start under the shim, wait for sshd,
authorise the spike key, `ssh -T`, graceful shutdown, stop, delete, cleanup).
Persistent scratch lives in `~/.local/state/elf-tart-spike` (spike ssh key,
known_hosts, per-VM policy and logs). Every VM the scripts make is named
`elfspike-*`, and the scripts delete only those.

## S1 — Platform: PASS

- `make build` builds both binaries from `d32769f` in 2.7 s. The installed shim
  was built from the same unmodified revision (`go version -m`). The bytes
  differ from a fresh build only by the build path and version string, because
  the Makefile does not use `-trimpath`.
- A clone of the Golden Gate base image boots on tart 2.41.1 under a
  `restricted` policy (`{"policy": "restricted"}`, empty allowlist) with the
  hardened shim. Every cold boot this session reached sshd 9–16 s after `tart run`
  (timed: 15.0 and 15.8 s in S2, 9.1 s in S3).
- **tart still resolves `softnet` from PATH**: in tart 2.41.1,
  `Sources/tart/Network/Softnet.swift` `softnetExecutableURL()` calls
  `resolveBinaryPath("softnet")` (`Sources/tart/Utils.swift`), which walks
  `$PATH` in order and takes the first existing file.
- **Link on stdin, MAC as `--vm-mac-address`**: the same file creates an
  `AF_UNIX`/`SOCK_DGRAM` socketpair and sets `process.standardInput` to the
  softnet end. It runs `softnet --vm-fd 0 --vm-mac-address <mac>`, plus
  `--allow/--block/--expose` and `--control-fd 1` only when the matching
  `tart run --net-softnet-*` flags are given. We give none.
- Live confirmation from the process table during S2 (the shim's own log is
  `-rw------- root`: it is opened before the privilege drop, so it is not
  readable without sudo):
  `cfesler 68552 /Users/cfesler/.local/state/plasticturtle/firewall/softnet --vm-fd 0 --vm-mac-address a2:f4:9b:b0:a0:68`.
  Its parent pid 68552 is the `tart run` the script started, and the MAC
  matches `tart get elfspike-s2` (`a2:f4:9b:b0:a0:68`). The shim runs as the
  user, so its root privilege was dropped once vmnet was up. The guest got
  192.168.252.2 on the `PT_NETFW_SUBNET` the script chose.
- **tart licence (2.41.1, `LICENSE`)**: *Functional Source License 1.1, ALv2
  Future License* (FSL-1.1-ALv2), "Copyright 2022-2026 OpenAI". Operative
  terms, quoted:
  - Grant: "the right to use, copy, modify, create derivative works, publicly
    perform, publicly display and redistribute the Software for any Permitted
    Purpose".
  - "A Permitted Purpose is any purpose other than a Competing Use. A Competing
    Use means making the Software available to others in a commercial product
    or service that: 1. substitutes for the Software; 2. substitutes for any
    other product or service we offer using the Software that exists as of the
    date we make the Software available; or 3. offers the same or substantially
    similar functionality as the Software."
  - "Permitted Purposes specifically include using the Software: 1. for your
    internal use and access; 2. for non-commercial education; 3. for
    non-commercial research; and 4. in connection with professional services
    that you provide to a licensee using the Software in accordance with these
    Terms and Conditions."
  - Future licence: each version becomes Apache-2.0 "on the second anniversary
    of the date we make the Software available".

  In short, anyone may use it free for any purpose except a competing
  commercial offering. The text has no host or core-count limit. Running
  sessions on your own Mac is "internal use". Shipping an elf engine that
  others run is not a Competing Use unless elf is offered commercially as a
  tart substitute. That is a judgement for the person deciding, not a spike
  measurement.

## S2 — Lifecycle by script: PASS

`scripts/s2-lifecycle.sh` runs `tart clone`, then `tart run --no-graphics
--net-softnet`, detached (stdin `/dev/null`, output to a log; no terminal at
any point). The environment matches `shimEnv` exactly: `PATH=<shim dir>:$PATH`,
`PT_NETFW_POLICY`, `PT_SHIM_LOG`, `PT_NETFW_SUBNET=192.168.252.0/24`. The run
waits for sshd's banner, does a graceful stop, runs the same clone again, waits
for sshd, does `tart stop`, then deletes the clone.

Two full runs:

| measurement | run 1 | run 2 |
|---|---|---|
| `tart clone` | 0.1 s | 0.1 s |
| first boot → sshd banner | 15.0 s | 15.8 s |
| graceful stop (guest `sudo shutdown -h now` → `tart run` exits) | — | 7.5 s |
| restart same clone → sshd banner | 6.8 s | 6.8 s (`uptime`: "up 6 secs") |
| `tart stop` | 0.2 s | 0.2 s |
| `tart delete` | 0.9 s | 0.9 s |
| data-volume free-space drop after clone | 0 MiB | 0 MiB |
| … after first boot + stop | 139 MiB | 189 MiB |
| … after second boot + stop | 150 MiB | 192 MiB |
| … after delete | 15 MiB | 3 MiB (noise) |

- **Disk**: the clone is an APFS clonefile, so it costs nothing until the guest
  writes. A boot/stop cycle wrote about 140–190 MiB. `du` misreports this
  (apparent 36 G, "allocated" 35 G) because it counts shared blocks. Measure
  with free-space deltas (`df`) as the script does. These numbers are ±tens of
  MiB of host noise.
- **`tart stop` is not graceful in 2.41.1.** It SIGINTs `tart run`, which
  cancels the VM task and calls `VZVirtualMachine.stop()`: an immediate
  power-off, hence 0.2 s (`Commands/Stop.swift`, `Commands/Run.swift`). Only
  SIGUSR2 to `tart run` calls `requestStop()`, and for macOS guests that "brings
  up a dialog" (tart's own comment), which is useless headless. The reliable
  graceful stop is `ssh … sudo shutdown -h now` and then waiting for `tart run`
  to exit (`vm_shutdown` in `lib.sh`): 7.5 s, and the restart after it came up
  cleanly. An owner VM whose disk is kept should be stopped this way, with
  `tart stop` as the fallback.
- Run 1 used `tart stop` for both stops, and the clone also restarted cleanly
  after the power-off (6.8 s).
- First contact: the image's `admin`/`admin` password is used once through
  `SSH_ASKPASS` (plain OpenSSH, no sshpass) to install a spike ed25519 key.
  After that every exec is key-only, `BatchMode=yes`.

## S3 — Exec over plain ssh, no PTY: PASS

`scripts/s3-exec.sh` sends every command with `ssh -T` against a guest booted
under the shim as in S2. (e) was re-run separately with `S3_STEPS=e`, after
the first run's probes turned out to be measuring the wrong process (see e).

**(a) Environment by SSH env request: PASS.** AcceptEnv was configured with a
drop-in, `/etc/ssh/sshd_config.d/050-elf-spike.conf` containing `AcceptEnv
ELF_SPIKE_*`, written with `sudo -n` (admin has passwordless sudo). The image's
`sshd_config` includes that directory. macOS starts sshd per connection, so the
next connection picks it up without a restart. Effective config (`sshd -T`):
`AcceptEnv ELF_SPIKE_* AcceptEnv LANG AcceptEnv LC_*`. The script removes the
drop-in at the end.
- `-o SetEnv=ELF_SPIKE_TOKEN=tok-setenv-123` → guest `printenv`:
  `tok-setenv-123`.
- `ELF_SPIKE_TOKEN=tok-sendenv-456 ssh -o SendEnv=ELF_SPIKE_TOKEN` →
  `tok-sendenv-456`.
- A name not listed (`SetEnv=NOT_ACCEPTED=x`) → `MISSING` in the guest.
- **The client cannot see the refusal.** OpenSSH sends env requests with
  `want_reply=0`. `ssh -v` prints the same line either way (`debug1: channel 0:
  setting env NOT_ACCEPTED = "x"`), and the exit status is unchanged. Detect it
  on the guest side: have the remote command check its variable before doing
  anything (`[ -n "$ELF_SPIKE_TOKEN" ] || exit 97`), or echo a hash of it.

**(b) 100 MB byte-exact: PASS.** The test used 104,857,600 random bytes
(sha256 `3bb36cd4…`). The hash matched on both ends in every direction:
- host stdin → guest file: 1.6 s (~63 MiB/s)
- guest file → host stdout: 0.7 s (~143 MiB/s)
- stdin → `cat` → stdout round trip: 2.7 s

**(c) Longest single argument: ~256 KiB.** By bisection, a 262,080-byte
argument arrives intact and a 262,144-byte one fails. The failure is the
server dropping the connection (`Read from remote host 192.168.252.2:
Connection reset by peer`, `client_loop: send disconnect: Broken pipe`), not a
clean error. ssh joins all arguments into one command string, and the limit
fits OpenSSH's 256 KiB packet cap (the test wrapper adds about 20 bytes).
Anything large must cross on stdin, not argv.

**(d) Exit codes: PASS.** `exit N` arrives as N for 0, 1, 2, 42, 127 and 254.
An unknown command gives 127. A remote command killed by a signal (`kill -TERM
$$`) gives **255**, which is the same value ssh itself uses for connection
errors. To tell the two apart, have the remote side report its status in-band.

**(e) Killing the ssh client: the remote command is NOT killed.** With no PTY,
killing the client makes sshd close the channel's pipes but sends no signal
(there is no SIGHUP without a tty). The remote process dies only when it reads
EOF on stdin, or writes to the closed stdout *and* stops on the error. Measured
5 s after killing the client:

| remote command | client stdin | client killed by | remote after |
|---|---|---|---|
| `sleep 3001` | `/dev/null` | SIGKILL | **alive** |
| `sleep 3002` | held open (pipe) | SIGKILL | **alive** |
| `sleep 3003` | `/dev/null` | SIGTERM | **alive** |
| `dd of=/dev/null …` (reads stdin) | held open | SIGKILL | gone (EOF) |
| `while :; do date; sleep 1; done` | `/dev/null` | SIGKILL | **alive** (each `date` dies of SIGPIPE; the loop carries on) |
| `while date; do sleep 1; done` | `/dev/null` | SIGKILL | gone (write error ends the loop) |

So client death is not a reliable way to stop guest work. Use (f) to kill it.
Probe note: the guest login shell is zsh, which execs a lone simple command.
A trailing `# marker` comment therefore never shows up in `ps`. The first run's
(e) results are void for that reason, and the probes now give each process a
unique argv.

**(f) A second ssh ends the first's whole process group: PASS.** The first ssh
runs `sh -c '…; sleep 3011 & sleep 3012 & (sleep 3013; :) & wait'`, which is 5
processes in one process group (sshd puts the session's command in its own
session/group). A second ssh then kills that group:
- `pkill -g <pgid>`: rc 0, 0 members left, first ssh exited.
- `kill -- -<pgid>`: rc 0, 0 members left, first ssh exited.

The remote side has to report its pgid. The probe writes `ps -o pgid= -p $$`
to a file.

**(g) Concurrent execs: PASS.** 2 parallel `sleep 5` execs took 5.1 s wall and
8 took 5.2 s. All completed, with sshd's default `MaxStartups`.

**(h) Remote forward: PASS.** The image's defaults are `AllowTcpForwarding
yes`, `DisableForwarding no`, `PermitListen any`, `GatewayPorts no`. `ssh -o
ExitOnForwardFailure=yes -R 127.0.0.1:18080:127.0.0.1:<host port>` with a
host-loopback HTTP server: guest `curl http://127.0.0.1:18080/x` returned the
host's file (`hello-from-host-69644`). The forward rides the ssh connection,
so the restricted firewall does not affect it.

## S4 — Live firewall

pending

## S5 — Git bundle channel

pending

## S6 — Xcode build/test in fresh worktrees

pending

## S7 — Two VMs at once

pending

## S8 — Recovery

pending

## S9 — Image layering and GUI

pending

## S10 — Person-run end to end

pending
