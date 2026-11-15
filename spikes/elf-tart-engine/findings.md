# Spike findings: elf sessions in tart macOS VMs behind the hardened softnet shim

Each step ends **PASS**, **FAIL** or **NOT RUN**, with the measured evidence.
The scripts that produced it are in [`scripts/`](scripts/) (stock `tart`, the
installed shim, plain `ssh`; no plasticturtle subcommand drives a VM).

| | |
|---|---|
| Date | 2026-11-15 (S1–S3, S6, S9) |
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
./s6-xcode.sh                # S6; makes elfspike-s6warm + elfspike-s6run, deletes both (~3 min)
./s6-xcode.sh run clean      # S6 gate part only, reusing a kept elfspike-s6warm (S6_KEEP=1)
./s9-layer.sh                # S9; makes elfspike-s9layer + elfspike-s9child, deletes both (~2 min)
```

`lib.sh` holds the shared helpers (clone, start under the shim, wait for sshd,
authorise the spike key, `ssh -T`, push a repo as a git bundle, graceful
shutdown, stop, delete, cleanup). It exports `TART_NO_AUTO_PRUNE=1`, so no
clone can evict the golden images from tart's OCI cache, and the S6/S9 scripts
check that both images are still listed after every clone.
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

## S6 — Xcode build/test in fresh worktrees: PASS

`scripts/s6-xcode.sh`, guest from `macos-golden-gate-xcode:27.2`: **Xcode 27.2
(27B52)** at `/Applications/Xcode_27.2.app`, macOS 27.2 (26B123), 4 vCPU,
8 GiB. Each VM ran `tart run --no-graphics --net-softnet` under the hardened
shim, as seen in the process table. All code entered as a git bundle on ssh
stdin (`vm_push_repo`); nothing was mounted. Full xcodebuild logs are in
`~/.local/state/elf-tart-spike/logs/s6-*`.

**The app** ([`sample-app/`](sample-app/)): a SwiftUI macOS app (`ElfSample`),
plus the SwiftPM dependency `apple/swift-numerics` (product `RealModule`,
pinned 1.1.1 in the committed `Package.resolved`). It has three test targets:
a host-less unit test bundle (2 tests, compiles `Shared/Geometry.swift`
directly), an app-hosted test (`TEST_HOST` = the app, `@testable import`), and
one XCUITest that launches the app, reads a label, clicks a button and waits
for the label to change. The project is hand-written (objectVersion 77,
folder-synchronised groups), because the host has no Xcode. It has a shared
scheme. **All 4 tests passed in every run below (rc 0, 0 failures).**

**Ad hoc signing works.** The settings are `CODE_SIGN_IDENTITY = "-"`,
`CODE_SIGN_STYLE = Manual`, no team, `ENABLE_HARDENED_RUNTIME = NO`.
`codesign -dv` reports `flags=0x2(adhoc) Signature=adhoc TeamIdentifier=not
set`, and `codesign --verify --strict` passes. The app-hosted test and the UI
test both ran under `--no-graphics`. The image auto-logs in `admin`, and the
VM has a virtual display even without a host window.

**SwiftPM allowlist: `github.com` alone.** With the restricted policy and an
empty allowlist, `xcodebuild -resolvePackageDependencies` fails. xcodebuild's
own message is misleading: `Git command 'git -C …/org.swift.swiftpm/repositories/swift-numerics-… config --get remote.origin.url' failed: … No such file or directory`.
The real cause is shown by `git ls-remote`: `fatal: unable to access
'https://github.com/apple/swift-numerics/': Could not resolve host:
github.com`, because the shim denies the name at DNS. After a reboot with
`"allow": ["github.com"]`, the cold resolve succeeds in 20.9 s
(`swift-numerics @ 1.1.1`). A git dependency hosted on GitHub needs only the
host name in its URL. Not covered here: binary targets, Git LFS, and package
registries, which download from other hosts. The policy is read once, when the
shim starts, so changing the allowlist means restarting the VM. S4
re-confirms the allowlist.

**Timings** (single runs, ±1–2 s). Each row is `xcodebuild build-for-testing`,
then `test-without-building`, both with `-scheme ElfSample -destination
platform=macOS`. "Swift compiles" counts `SwiftCompile` tasks in the log.
"Module builds" counts explicit-module tasks (SDK and Clang modules
precompiled for this build).

| run | where | build | test | Swift compiles | module builds |
|---|---|---|---|---|---|
| **cold** | fresh clone of the stock Xcode image, empty caches (resolve 20.9 s before it) | 15.1 s | 8.7 s | 34 | 74 |
| warm, no change | fresh clone of the warmed image, same path, first xcodebuild after boot | 17.5 s (13.5 s in an earlier run) | 8.6 s | 0 | 0 |
| warm, one change | same clone, same path, `Geometry.revision` bumped | 6.0 s | 6.5 s | 13 | 0 |
| **gate, default** commit 1 | `git worktree add --detach ~/elf/gate/default-<sha>` (new path) | 8.8 s | 6.6 s | 34 | 6 |
| **gate, default** commit 2 | new path again | 6.6 s | 6.6 s | 34 | 6 |
| gate, `-derivedDataPath <worktree>/.dd` c1 / c2 | DerivedData inside the worktree | 11.8 / 12.3 s | 6.7 / 6.7 s | 34 / 34 | 74 / 74 |
| gate, `-derivedDataPath ~/elf/dd` (one for all) c1 / c2 | | 12.7 / **4.5 s** | 6.8 / 6.2 s | 34 / 34 | 74 / **0** |
| gate, `-clonedSourcePackagesDirPath ~/elf/spm` c1 / c2 | | 7.2 / 7.5 s | 6.7 / 6.7 s | 34 / 34 | 6 / 6 |
| gate, `COMPILATION_CACHE_ENABLE_CACHING=YES` c1 / c2 | own CAS dir | 8.5 / 5.4 s | 6.7 / 6.4 s | 34 / 34 | 74 / 6 |
| gate, caching + `SWIFT_/CLANG_ENABLE_PREFIX_MAPPING=YES` c1 / c2 | own CAS dir | 8.4 / 5.2 s | 6.6 / 6.5 s | 34 / 34 | 74 / 6 |

The warmed image was made by script. `phase_warm` cloned the Xcode image,
pushed the app, resolved, built and tested once (the "cold" row), then shut
the guest down gracefully (8.3 s). The stopped clone `elfspike-s6warm` is the
warmed image. `phase_run` cloned that again for every row after the first.
The gate variants ran one after another in the same VM, in the order shown.
Each gate commit is a one-line change committed on the host, bundled in, and
checked out with `git worktree add --detach` at a path that has never existed.

What this shows:
- **A fresh worktree is not a cold build, if DerivedData stays under its
  default root.** Xcode keys the per-project DerivedData directory by the
  project's path, so every new worktree gets an empty one and recompiles all
  34 Swift tasks. But the SDK's precompiled modules live at the DerivedData
  *root* (`SDKExplicitPrecompiledModules/`, `ModuleCache.noindex/`), shared
  across paths. So only 6 of 74 module builds are redone. Gate build: 6.6–8.8 s
  against 15.1 s cold.
- **DerivedData inside the worktree is the truly cold case, every time**: all
  74 module builds, 11.8–12.3 s. elf's gate must not put DerivedData under
  `<root>/gate/<sha>`.
- **The cheapest help is one fixed `-derivedDataPath` for every gate.** From
  the second gate on, nothing at module level is rebuilt: 4.5 s, against 6.6 s
  for the default. The first gate in a new path pays the full module cost
  (12.7 s), so the warmed image should be built with that same
  `-derivedDataPath`. The 34 Swift compiles still happen, because sources at a
  new path are new inputs. Not measured: concurrent gates sharing one
  DerivedData. xcodebuild holds a lock on its build database, so the safe
  assumption is one gate at a time per DerivedData.
- **Compilation caching** (Xcode 27.2 `COMPILATION_CACHE_ENABLE_CACHING`)
  gave 5.2–5.4 s on the second gate. Its hits were module-level only. Cache
  notes went from 0 hits / 182 misses to 8 hits / 38 misses, and the Swift
  sources at the new path still missed, even with prefix mapping on. For this
  app it does about what a fixed DerivedData does, and adds a CAS to manage.
- **A shared SwiftPM checkout dir** made no measurable difference for one
  small package.
- **The test phase is a flat ~6.5 s**, of which the UI test is ~4.4 s
  (XCUITest launch). It does not depend on the build variant.
- **The first xcodebuild after a VM boots costs ~13–17 s even with nothing to
  compile** (warm, no change). In a freshly cloned disk the file cache is cold,
  and Xcode's services start. A gate VM that stays booted across gates pays
  this once, while a VM booted per gate pays it every time. (The cold row did
  not pay it, because the resolve had already launched xcodebuild.)
- These are small numbers for a tiny app, and they will not extrapolate
  linearly. The finding is about *which* work is repeated (module builds),
  and that carries over.
- Disk inside the guest after all variants: DerivedData 714 MB, `~/elf`
  (repo + 12 worktrees + in-tree/fixed DerivedData + CAS) 923 MB. Host
  free-space deltas from this run are **unusable**. Something else on the host
  freed ~130 GiB mid-run (free went 20 → 37 → 151 GiB between gate variants).
  `tart list` and `du ~/.tart/cache/OCIs` (119 G) confirmed both golden images
  were untouched. Separately, the Xcode guest's disk is 125 GiB with 43 GiB
  free, which is more than the host had free when this session started. A
  guest can therefore fill the host volume.
- The warmed image `elfspike-s6warm` was **deleted** at the end. No later step
  uses it: S4 re-confirms the SwiftPM allowlist from its own clone, and
  `S6_KEEP=1` keeps it if needed. No VM was left running (`left_running=` empty).

## S7 — Two VMs at once

pending

## S8 — Recovery

pending

## S9 — Image layering and GUI: PASS (two caveats for elf)

`scripts/s9-layer.sh` with `scripts/s9-provision.sh`. The parent is the Xcode
image, so Xcode's first-launch state is part of what is checked.

**Layer by script: PASS.** The script clones the parent to `elfspike-s9layer`
(0.0 s), boots it under the shim, and runs the provisioning script over ssh
stdin (`bash -s`, 0.2–0.5 s). The provisioning writes a root-owned
`/usr/local/elf-layer/VERSION`, a `~/elf-layer/marker`, a `defaults` domain,
and a **new** TCC grant: Accessibility for bundle id `dev.elf.spike.ElfSample`,
which the parent does not have. The guest then shuts down gracefully (8.2–8.8 s).
The stopped layer is cloned to `elfspike-s9child` (0.0 s), which boots to sshd
in 11.9–15.3 s. The child had everything:

| | parent | layer | child (clone of layer) |
|---|---|---|---|
| `/usr/local/elf-layer/VERSION` | missing | `layer=elfspike-s9layer provisioned=…17:35:49Z` | same |
| `~/elf-layer/marker`, `defaults read dev.elf.spike.layer id` | missing | `elfspike-s9layer` | same |
| system TCC.db rows / sha of (service, client, auth) | 23 / `556d2a6f75f9` | 24 / `75df811cd7d6` | 24 / `75df811cd7d6` |
| Accessibility grant `dev.elf.spike.ElfSample=2` | no | yes | **yes** |
| `xcodebuild -checkFirstLaunchStatus` | no first launch needed | same | **same** |
| Xcode licence (`IDEXcodeVersionForAgreedToGMLicense`) | 27.2 | 27.2 | 27.2 |

**TCC grants and Xcode's first-launch state survive `tart clone`.** This is
expected: both live on the guest disk, and a tart clone is a copy of the disk
(an APFS clonefile). Two properties of the Cirrus images make TCC usable from
a layer script at all:
- They ship with **SIP disabled** (`csrutil status`), so root can write the
  system TCC.db with `sqlite3`.
- Their system TCC.db already grants Screen Recording to `sshd-keygen-wrapper`,
  `osascript`, `tart-guest-agent`, `org.python.python` and the screen-sharing
  agent, and Accessibility to the same set minus screen sharing.

The per-user TCC.db (`~/Library/Application Support/com.apple.TCC/TCC.db`)
could not be read over ssh, even with `sudo` ("unable to open database
file"), so it is not compared here.

**GUI from ssh under `--no-graphics`: PASS.** The child runs with `tart run
--no-graphics`, and the console user is `admin` (auto-login). `open -a
Calculator` from a plain `ssh -T` launched Calculator into the logged-in
session (`pgrep` shows it, and `gui/501` exists). `screencapture -x` from ssh
returned rc 0 and a 2048×1536 PNG (HiDPI 1024×768). Sampled pixels were
0.6–0.9 % near-black, with 63,000+ distinct colours. Evidence:
[`s9-screencapture.jpg`](s9-screencapture.jpg), downscaled from run 3. It
shows the desktop, a Finder window the image restores, Calculator in front,
and the prompt described in caveat 2.

Caveats elf has to design around:
1. **sshd answers before the GUI is drawn.** In one run the child reached sshd
   in 11.9 s, and a capture taken right then was the **boot progress screen**:
   99.3 % black, 42 colours, an Apple logo and a progress bar. Yet `open -a
   Calculator` had already succeeded. In another run (sshd at 14.6 s) the
   capture at sshd-up was already a desktop. The script now waits for the
   console user's `Dock`, `Finder` and `SystemUIServer`, plus 3 s, before any
   GUI work. That took ≤4 s after sshd-up. A UI-test gate needs the same kind
   of readiness wait. "sshd is up" is not "the GUI session is up".
2. **macOS 27 asks about screen capture from ssh.** After a capture over ssh, a
   system dialog stays on screen: *"“com.apple.sshd-session” is requesting to
   bypass the system private window picker and directly access your screen and
   audio."* It offers [Allow] and [Open System Settings]. The capture still
   contained real windows, so it was not blocked. But nobody headless can
   answer the dialog, and it covers the middle of the screen for any later
   capture or UI test. The image's existing grant names
   `/usr/libexec/sshd-keygen-wrapper`, while on macOS 27 the responsible
   process is `sshd-session`. Not tried: adding grants for `sshd-session` in
   the layer (the TCC row, and/or replayd's screen-capture approvals). The S6
   UI test ran before any screencapture and passed. Whether the dialog
   disturbs a later XCUITest run was not measured.

`./s9-layer.sh` deletes both VMs at the end (`left_running=` empty), and
`tart list` still shows both golden images.

## S10 — Person-run end to end

pending
