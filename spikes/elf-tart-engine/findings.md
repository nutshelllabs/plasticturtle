# Spike findings: elf sessions in tart macOS VMs behind the hardened softnet shim

Each step ends **PASS**, **FAIL** or **NOT RUN**, with the measured evidence.
The scripts that produced it are in [`scripts/`](scripts/) (stock `tart`, the
installed shim, plain `ssh`; no plasticturtle subcommand drives a VM).

| | |
|---|---|
| Date | 2026-11-15 (S1–S9, S10's token-free parts; S8 sleep/wake and S10's claude step pending, person-run) |
| Host | macOS 27.2.1 (26B131), Apple M2 Pro, 12 cores, 32 GiB RAM; ~22 GiB free on the data volume |
| tart | 2.41.1, Homebrew `openai/tools/tart`, `/opt/homebrew/bin/tart` (the tap's `softnet` 0.25.0 is installed but unused: the shim shadows it) |
| plasticturtle | fork at `d32769f` (`v0.1.0-5-gd32769f`); installed shim `~/.local/state/plasticturtle/firewall/softnet`, sha256 `e76446b0…`, root-owned setuid, built by go1.27.3 from `vcs.revision=d32769ff…`, `vcs.modified=false` |
| Base image | `ghcr.io/cirruslabs/macos-golden-gate-base:latest` = `@sha256:4859ea9483a1f6e377301f23a5243798044266a373fc36635e9dcd045e09292f` (50 GB disk, 38 GB on host; 4 vCPU, 8 GiB, 1024×768) |
| Xcode image | `ghcr.io/cirruslabs/macos-golden-gate-xcode:27.2` = `@sha256:d7641b1d985fd53fbac071c663bf249007b9b387e16b7d576144588acb1d93f9` (140 GB disk, 89 GB on host) |
| Guest | macOS 27.2 (26B123), OpenSSH_10.5p1 / LibreSSL 3.3.6 (the host client is the same version) |

## How to finish this spike

Two steps need a person at the Mac. Both scripts insert their own result into
this file:

```sh
cd spikes/elf-tart-engine/scripts
CLAUDE_CODE_OAUTH_TOKEN=<your token> ./s10-end-to-end.sh   # S10, ~2 min, your token
./s8-sleep-wake.sh                                          # S8 sleep/wake, at a terminal
```

Then read S1–S10 and decide go/no-go. Closing the epic records that decision.

## How to re-run

```sh
cd spikes/elf-tart-engine/scripts
./s2-lifecycle.sh            # S1 boot + S2 lifecycle; creates and deletes elfspike-s2
./s3-exec.sh                 # S3 a..h; creates and deletes elfspike-s3
S3_STEPS="b e" ./s3-exec.sh  # only some S3 sections
./s6-xcode.sh                # S6; makes elfspike-s6warm + elfspike-s6run, deletes both (~3 min)
./s6-xcode.sh run clean      # S6 gate part only, reusing a kept elfspike-s6warm (S6_KEEP=1)
./s9-layer.sh                # S9; makes elfspike-s9layer + elfspike-s9child, deletes both (~2 min)
./s4-network.sh              # S4 a..k; creates and deletes elfspike-s4 (~4 min)
./s5-bundle.sh               # S5; creates and deletes elfspike-s5 (~1 min)
./s7-two-vms.sh              # S7; creates and deletes elfspike-{trunk,owner-a,owner-b} (~3 min)
./s8-recovery.sh             # S8 faults 1, 2, 3a, 3b; KEEPS elfspike-s8 stopped (~3 min)
./s8-sleep-wake.sh           # S8 sleep/wake: person-run at a terminal, see S8
./s10-end-to-end.sh          # S10: person-run with CLAUDE_CODE_OAUTH_TOKEN; creates and deletes elfspike-s10
S10_DRY_RUN=1 ./s10-end-to-end.sh  # S10 token-free parts only
```

`lib.sh` holds the shared helpers (clone, start under the shim, wait for sshd,
authorise the spike key, `ssh -T`, push a repo as a git bundle, seed and
collect a repo as git bundles (S5), graceful shutdown, stop, delete, cleanup). It exports `TART_NO_AUTO_PRUNE=1`, so no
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

## S4 — Live firewall: PASS

`scripts/s4-network.sh` boots `elfspike-s4` from the base image under the
hardened shim with `{"policy": "restricted", "allow": ["github.com"]}`, probes
from inside the guest, and reads each verdict back from the shim's own log.
That log is now readable without sudo: `vm_start` creates it as the user first.
The shim writes its first line while still root, and a file it creates itself is
`root` 0600 (S1). Appending to an existing file keeps the user's ownership. The
guest is 192.168.252.2, and its gateway and only resolver is 192.168.252.1.
Raw output: `~/.local/state/elf-tart-spike/logs/s4-network.txt`.

| probe (in the guest) | result | shim log (count × line) |
|---|---|---|
| `curl https://github.com/` (allowed) | HTTP 200, DNS 0.01–0.05 s, total 0.17–0.19 s | no DENY for github |
| `dig elf-denied-probe.example.com` | **NXDOMAIN in 0–1 ms** | `2 × DENY blocked DNS for "elf-denied-probe.example.com" (not in allowlist)` |
| `curl https://elf-denied-probe.example.com/` | `Could not resolve host`, after 0.03–0.22 s | (same) |
| raw IP: `curl https://1.1.1.1/`, `nc 93.184.215.14 80` | `http=000`, nc rc 1 | `5 × blocked egress to 1.1.1.1 (no allowed DNS answer pinned it)`, `3 × … 93.184.215.14 …` |
| IPv6: `ping6 ff02::1%en0`, `curl -6 https://[2606:4700:4700::1111]/` | curl: `Couldn't connect to server` (no v6 route) | `3 × DENY non-IPv4 egress (IPv6) dropped` |
| foreign resolver: `dig @1.1.1.1`, `dig @8.8.8.8` | `connection timed out; no servers could be reached` | `1 × blocked DNS to non-infrastructure resolver 1.1.1.1`, same for 8.8.8.8 |
| TCP to :53 on an arbitrary host: `nc -z 8.8.8.8 53` | rc 1 | `3 × blocked non-UDP DNS egress to 8.8.8.8` |
| DNS over TCP to the gateway: `dig +tcp @192.168.252.1` | timed out | `11 × blocked non-UDP DNS egress to 192.168.252.1` |
| host listener `0.0.0.0:<port>`, from the guest to the gateway, `:<port>` and `:22` | curl `000`, nc rc 1, both ports | `46 × DENY blocked guest-initiated egress to host 192.168.252.1` |
| same listener, from the guest to the host's LAN address 192.168.5.4, `:<port>` and `:22` | curl `000`, nc rc 1, both ports | `15 × blocked egress to 192.168.5.4 (no allowed DNS answer pinned it)` |
| the listener's own request log during the guest probes | **0 requests**. It answered the host's self-checks on both 127.0.0.1 and 192.168.5.4 (HTTP 200), so it was reachable | |
| remote forward `ssh -R 127.0.0.1:18080:127.0.0.1:<port>` to a host-loopback HTTP server | guest `curl http://127.0.0.1:18080/x` returned `hello-from-host-2066` | (rides the ssh connection) |

- `ping6` to `ff02::1` still reports 2 replies. They are the guest's own
  multicast loopback, while the shim's log shows the IPv6 frames dropped at
  egress. The guest has only a link-local IPv6 address.
- A denied name never leaves the host. The shim answers the query itself with
  a locally built NXDOMAIN (`handleDNSQuery`), so lookups fail at once and
  nothing waits out a timeout.
- **The log is chatty.** An idle macOS guest constantly asks for Apple
  hostnames (`api.smoot.apple.com`, `xp.apple.com`, `swscan.apple.com`, …),
  connects to hard-coded Apple addresses (17.253.x.x), and sends mDNS and
  IPv6. All of it is denied. The log grew by about 19 KB in the first 30 s
  after boot. elf should not show this log to a person unfiltered.

**A corrupt policy file fails the boot: PASS.** `tart run --no-graphics
--net-softnet` was run in the foreground with the same environment as
`vm_start`, once with each bad policy:

| policy file | `tart run` exit code | after | `tart run` output (the shim's stderr, then tart's error) |
|---|---|---|---|
| truncated JSON | 1 | 0.4 s | `plasticturtle-softnet-shim: PT_NETFW_POLICY …/truncated.json: netfw: parse policy: unexpected EOF` / `RuntimeFailed(why: "Softnet process terminated prematurely")` |
| misspelt key `"alow"` | 1 | 0.4 s | `… netfw: parse policy: json: unknown field "alow"` / same |
| `"policy": "restrict"` | 1 | 0.4 s | `… unknown policy "restrict" (want "open" or "restricted")` / same |
| missing file | 1 | 0.4 s | `… PT_NETFW_POLICY: policy unreadable: open …/missing.json: no such file or directory` / same |

The shim log also gets the same line as `fatal: …`, and the VM is not left
running.

**claude's domains, with `CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1`:
`api.anthropic.com` only.** No token was used. The host's own native `claude`
binary (2.1.325, 331 MiB) was copied in over ssh stdin in 1.7 s, so the
installer's domains were never involved. Every DNS query was captured two
ways: the shim's DENY lines, and `tcpdump` on the guest's `en0`, which also
sees queries the shim allows.

| invocation (in the guest) | allowlist | output, exit code | names queried (Apple's own background names excluded) |
|---|---|---|---|
| `claude --version` | github.com | `2.1.325 (Claude Code)`, 0 | none |
| `claude -p hello` (no credentials) | github.com | `Not logged in · Please run /login`, 1 | none |
| `ANTHROPIC_API_KEY=<fake> claude -p hello` | github.com | **nothing; still running at the 60 s timeout** (124) | `api.anthropic.com` (A and AAAA), denied |
| same, VM rebooted with `api.anthropic.com` added | github.com, api.anthropic.com | `Invalid API key · Fix external API key`, 1 | `api.anthropic.com` only; no DENY for anything else |

- When `api.anthropic.com` is denied, claude **retries silently instead of
  failing**. A session with a wrong allowlist looks hung, not broken. elf
  should time it out, or check the allowlist itself.
- Not covered: a real login (OAuth/subscription) token may also need hosts
  for token refresh, and MCP servers or web tools have hosts of their own.
  S10, run with cfesler's token, is where that shows up.

**SwiftPM re-confirmed: `github.com` alone.** In the same VM, the Command Line
Tools' `swift package resolve` of a one-dependency package (`swift-numerics`
1.1.1, the S6 dependency) succeeded: rc 0, 18 s cold on the first run and 3 s
on the second. The shim logged no DENY for any non-Apple name, which matches
S6's xcodebuild result.

**DNS over TCP was not needed by anything here.** The shim drops TCP to port
53, as Part A intended (11 DENY lines for `dig +tcp`). SwiftPM and claude made
no TCP DNS attempt: the DENY windows have no `non-UDP DNS` line outside the
deliberate probes.

## S5 — Git bundle channel: PASS

`scripts/s5-bundle.sh` uses two new helpers in `lib.sh`, which S10 can reuse:
- **`vm_seed_repo NAME SRC DEST`**: `git bundle create - --branches` on the
  host goes into ssh stdin, to a file in the guest's `/tmp`. The guest then
  runs `git init` + `git fetch <file>`, and the file is removed. DEST gets
  every branch, has SRC's branch checked out and has **no remote**, and
  records each seeded tip under `refs/elf/seed/*`.
- **`vm_collect_repo NAME DEST SRC OUT`**: in the guest, `git bundle create -
  --branches --not --glob=refs/elf/seed/*` writes to ssh stdout, into OUT on
  the host. The host then runs `git bundle verify` in SRC and fetches into
  `refs/guest/NAME/*`.

The test repo had 10 commits of 5 MiB of random data each (incompressible),
plus a second branch. Its bundle is **50 MiB**. The guest runs Apple Git 2.54.0;
the host has git 2.56.1. Raw output:
`~/.local/state/elf-tart-spike/logs/s5-bundle.txt`.

| step | time | evidence |
|---|---|---|
| host `git bundle create` to a file (for scale) | 2.7–2.8 s | 50 MiB |
| **seed** (bundle → ssh stdin → guest file → fetch → checkout) | **3.8–3.9 s** | the guest has `main,side`, `main` checked out, `remotes=[]`, no `remote.*` config, `refs/elf/seed/{main,side}`, clean `git fsck`, no leftover bundle file; tips equal the host's |
| collect with nothing new | — | rc 1, `fatal: Refusing to create empty bundle.`, no file written |
| guest work | | 4 commits: 2 on main (one adds 1 MiB), 1 on a new branch `feature`, 1 on `side` |
| **collect** (`git bundle create -` → ssh stdout → host file → verify → fetch) | **0.3–0.4 s** | 1 MiB bundle, `… is okay`, 3 refs (`feature`, `main`, `side`), requires 2 (the seeded tips); fetched tips equal the guest's |
| the same bundle verified in an empty repo | — | `error: Repository lacks these prerequisite commits` |
| re-seed after a new host commit | 4.0 s | `refs/elf/seed/main` moves to `host 11`; the guest's own `main` is untouched |

- Bundles that come out are **thin**: they hold only the guest's new commits.
  They can be verified and fetched only in a repo that already has the seeded
  commits, as elf's repo always will.
- A seed always sends **every branch, in full**. The 50 MiB re-seed cost the
  same 4 s as the first one. An incremental seed (`--not` the tips the guest
  already has) would be cheap to add, but this spike did not measure it.
- No remote is left in the guest at any point. The bundle file is the only
  thing the fetch reads, and it is deleted once the fetch is done.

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

## S7 — Two VMs at once: PASS

`scripts/s7-two-vms.sh` makes three clones of the base image. Each runs behind
its own shim on its own /24: trunk `192.168.252.0/24`, owner-a `.251`, owner-b
`.250`. Owner-b is booted alone once beforehand, so it is an existing, stopped
clone when the switch reaches it. Raw output:
`~/.local/state/elf-tart-spike/logs/s7-two-vms.txt`.

- **Two at once.** `elfspike-trunk` and `elfspike-owner-a` were started
  together from fresh clones, and both reached sshd within **20.6 s**. Each
  guest has 4 vCPUs and 8 GiB. 30 s of 4-thread CPU load in both at once
  finished in 33.3 s wall (8 guest vCPUs on 12 host cores). Free host memory
  fell from 6.9 GiB to 68 MiB with both up (32 GiB host). There was no
  failure, but two 8 GiB guests are about all this Mac takes alongside its
  own work.
- **Distinct MACs.** The first clone kept the image's MAC
  (`a2:f4:9b:b0:a0:68`). tart regenerated it for the next two clones, because
  a local VM already had it. Each shim enforced its own guest's MAC.
- **A third is refused.** `tart run elfspike-owner-b` while two were running
  exited **rc 1 after 0.5 s** with
  `The number of VMs exceeds the system limit (other running VMs: elfspike-trunk, elfspike-owner-a)`.
  This is Virtualization.framework's limit of two macOS guests. The shim had
  been spawned (its log has the root `start …` line) and exited with tart, and
  no orphan `softnet` was left. Both running VMs were unaffected (the trunk
  answered ssh straight after).
- **Switching the owner**, timed to sshd. The trunk stayed up throughout
  (guest `uptime` 2 min at the end, matching its start time):

  | switch | stop | start → sshd | total |
  |---|---|---|---|
  | graceful (`sudo shutdown -h now` over ssh) of owner-a, start owner-b | 9.9 s | 7.1 s | **17.0 s** |
  | `tart stop` (power-off) of owner-b, start owner-a | 0.3 s | 7.3 s | **7.6 s** |
  | graceful of owner-a, start owner-b (repeat) | 8.9 s | 7.1 s | **16.0 s** |

  Owner-b's marker file (written on its first boot) was there after the
  switch. Starting an existing clone takes about 7 s; the stop is what varies.
  A graceful stop costs about 9 s more than a power-off. Whether a power-off
  is safe enough for an owner disk is S8's question.
- All three clones were shut down and deleted at the end, `tart list` still
  shows both golden images, and no VM was left running.

## S8 — Recovery: PASS (sleep/wake: pending, person-run)

`scripts/s8-recovery.sh` boots `elfspike-s8` (a base clone) and writes a
64 MiB random file with `sync`. Before each fault it appends a line to a
marker file and syncs again. After each recovery (`tart stop`, then start, to
sshd) it checks every marker line (sha of the whole file) and the 64 MiB
file's sha-256. Nothing is deleted: `elfspike-s8` is left **stopped** for the
sleep/wake script. Raw output:
`~/.local/state/elf-tart-spike/logs/s8-recovery.txt`.

| fault | what happened, before the stop | `tart stop` | start → sshd | disk |
|---|---|---|---|---|
| **1** `kill -KILL` of `tart run` | Within 5 s the VM was gone: `tart list` said stopped, and the shim and the Virtualization XPC process had exited. ssh timed out. | rc **2**, `VM "elfspike-s8" is not running` | 6.6 s | markers 1/1, both shas match |
| **2** `kill -KILL` of the shim | **The VM went down too.** `tart run` exited with `RuntimeFailed(why: "Softnet process terminated prematurely")`, and the XPC process was gone. | rc 2, not running | 7.2 s | 2/2, match |
| **3a** guest sshd gone (`launchctl bootout system/com.openssh.sshd`) | The VM was still running, and ssh got `Connection refused` | rc 0, 0.2 s | 6.5 s | 3/3, match |
| **3b** guest frozen (`kill -STOP` of its Virtualization XPC process, state `Ts`) | The VM was still "running", and ssh got `Operation timed out` | rc 0; `tart run` exited **8.1 s** later, and the frozen XPC process was gone | 8.3 s | 4/4, match |

What elf must handle:
- **Any host-side crash is a power-off.** Losing `tart run` or the shim takes
  the guest down at once, with no shutdown. Synced writes survived all four
  times. Unsynced writes were not tested, and a power-off can lose them. An
  owner VM should be stopped gracefully when possible (S2, S7), and an elf
  session must not trust work it has not committed.
- **`tart stop` on a VM that has already died returns rc 2.** A supervisor
  has to treat that as "already stopped", not as a failure.
- **A hung guest still stops.** `tart stop` reaches a frozen guest within its
  10 s timeout. No further kill was needed. (Freezing the XPC process is the
  closest an unattended session can get to a guest kernel hang. A real hang
  may behave differently.)
- In 3b the old shim was still alive just after `tart run` had gone. It exited
  on its own, and the next start's shim on the same subnet came up normally.
- **Not detectable from the host:** in 3a and 3b, `tart list` still says
  "running". A health check has to be an ssh round trip with a timeout, as
  S3 (e) also showed.
- Every restart came back on the same clone and the same IP
  (192.168.252.2), with its disk intact.

**Sleep/wake: pending: person-run.** An unattended session cannot wake the
host, so this sub-step is [`scripts/s8-sleep-wake.sh`](scripts/s8-sleep-wake.sh),
for cfesler to run at the final checkpoint:
`cd spikes/elf-tart-engine/scripts && ./s8-sleep-wake.sh`. It boots
`elfspike-s8`, writes a synced marker, and asks you to sleep the Mac (at least
2 minutes) and wake it. It then records whether `tart run`, the shim and ssh
survived, whether the guest kept its boot and its clock, and whether the shim
still filters. Then it does `tart stop` + start, checks the marker, and leaves
the clone stopped. It inserts its verdict here, above the marker comment
below. It checks `pmset -g log` for a real sleep and reports NOT RUN without
one. Its plumbing was tested with `S8_NO_PROMPT=1` against a scratch copy of
this file.

**Sleep/wake, person-run 2026-11-15 12:22: PASS.**

- before sleep (2026-11-15 12:20:25): tart run pid 61389, shim pid 61398, marker 6 lines sha 5cd99d5bf938, guest boot 1794774009, host 27.2.1, tart 2.41.1
- host sleep entries in pmset log since 2026-11-15 12:20:25: 2 (first: 2026-11-15 12:20:57 -0800 Sleep 	Entering Sleep state due to 'Software Sleep pid=61670':TCPKeepAlive=active Using Batt (Charge:58%) 72 secs ; last wake: 2026-11-15 12:22:09 -0800 Kernel Client Acks 	Delays to Wake notifications: [Codec Output driver is slow(msg: WillChangeState to 1)(74 ms)] [RTBuddy(ANS2) drive)
- after wake (2026-11-15 12:22:18): tart run alive=yes, shim alive=yes, tart list says running
- ssh answered 0.1s after Enter; same guest boot: NO; guest clock minus host clock: 0 s; marker intact: yes
- shim still filtering: denied-name lookup in the guest gives NXDOMAIN (shim log DENY lines for it: 2)
- tart stop: rc 0 [ ], tart run gone after 0.3 s: yes
- start to sshd: 7.5 s; new guest boot: yes; marker intact: yes
- elfspike-s8 left stopped (kept); running VMs now: []

<!-- s8-sleep-wake.sh inserts its result above this line -->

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

## S10 — Person-run end to end: pending, person-run (token-free parts PASS)

[`scripts/s10-end-to-end.sh`](scripts/s10-end-to-end.sh) runs one elf-shaped
session in a guest, end to end, with the person's own token:

1. It clones `elfspike-s10` from the base image and boots it under
   `restricted` with the hardened shim and S4's allowlist for claude,
   `api.anthropic.com` (`SPIKE_ALLOW` overrides it).
2. It seeds a one-commit host repo into the guest with `vm_seed_repo` (S5).
3. It copies the host's own `claude` binary in over ssh stdin (S4), and adds
   the sshd drop-in `AcceptEnv CLAUDE_CODE_OAUTH_TOKEN` (S3 a).
4. It runs `claude -p --output-format json --max-turns 10
   --dangerously-skip-permissions` under `timeout 300`, in one plain `ssh -T`
   session. The prompt crosses on stdin. `CLAUDE_CODE_OAUTH_TOKEN` travels by
   SSH env request (`SendEnv`), and `CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1`
   is set in the remote command. The same session carries `-R
   127.0.0.1:18080:127.0.0.1:<port>` to a stub listener on host `127.0.0.1`,
   which records each request body. The prompt has claude commit `s10.txt` and
   POST `commit=<sha>` to the guest's `127.0.0.1:18080`. The remote command
   first checks that the token arrived (exit 97 if not), because a refused env
   request is invisible to the client (S3 a).
5. It collects the commit with `vm_collect_repo` (`git bundle create -` on ssh
   stdout, then `git bundle verify`, S5). It checks that the collected tip is
   the guest's `main`, that its parent is the seed, and that it is the commit
   the stub was told about.
6. It records any non-Apple shim DENY during the session (S4 left open which
   extra hosts an OAuth token needs), and whether a keychain prompt
   (`SecurityAgent`) appeared in the guest. It then deletes `elfspike-s10`
   and inserts its result block below.

The token is read from the invoking environment only, and the script refuses
to start without it. It is unexported before anything is started, so tart, the
shim, the stub and every other ssh run without it. Only the one ssh that runs
claude gets it back in its environment. It is never put on a command line,
written to a file or logged, and the guest that saw it is deleted.

`S10_DRY_RUN=1` runs every part that needs no token and never reads
`CLAUDE_CODE_OAUTH_TOKEN`. It sends a dummy value through the same env request
and checks its hash in the guest, and it runs `claude --version` in the guest.
In place of claude, `git commit` and `curl -X POST` run inside the same `ssh -T
-R` session. The dry run's block is below. The claude step is **pending:
person-run**.

**Run 2026-11-15 10:13 (dry run, no token): token-free parts PASS; claude step pending: person-run.**

- boot: clone 5.7 s, start to sshd 16.1 s, guest 192.168.252.11, policy restricted allow=[api.anthropic.com], shim restricted, 1 allow patterns
- seed: 0.5 s (bundle on ssh stdin; guest main = host main 612f5c9, no remote)
- claude in guest: 2.1.325 (Claude Code) (host binary, 331 MiB, copied in 3.6 s); sshd: AcceptEnv CLAUDE_CODE_OAUTH_TOKEN AcceptEnv LANG AcceptEnv LC_*
- session (dry run, git + curl in place of claude): rc 0 in 0.2 s; dummy CLAUDE_CODE_OAUTH_TOKEN by SendEnv arrived intact: yes; curl through -R: recorded 
- stub on host 127.0.0.1:23791 recorded: /s10 commit=fb2d3b6309803eb773b59410d50a53556425e0a2 
- shim DENYs during the session, Apple's own names and addresses excluded: []
- collect: 0.3 s, bundle verify: okay, 432 bytes; host refs/guest/elfspike-s10/main = fb2d3b6 s10: dry-run commit in the guest, parent is the seed: yes
- teardown: shutdown + delete 14.6 s; running VMs now: []; total 49.3 s

**Run 2026-11-15 12:11 (person-run with a real token): PASS.**

- boot: clone 5.2 s, start to sshd 15.7 s, guest 192.168.252.12, policy restricted allow=[api.anthropic.com], shim restricted, 1 allow patterns
- seed: 0.6 s (bundle on ssh stdin; guest main = host main d7d65d6, no remote)
- claude in guest: 2.1.325 (Claude Code) (host binary, 331 MiB, copied in 3.3 s); sshd: AcceptEnv CLAUDE_CODE_OAUTH_TOKEN AcceptEnv LANG AcceptEnv LC_*
- session (claude -p, token by SendEnv, nonessential traffic off): rc 0 in 4.8 s; is_error=false turns=2 duration_ms=3932 api_ms=3324 cost_usd=0.027188999999999998 result=DONE
- keychain prompt in the guest (SecurityAgent running): no
- stub on host 127.0.0.1:25090 recorded: /s10 commit=e177033fd5723b0dd6c35814385e9951d48aeae3 
- shim DENYs during the session, Apple's own names and addresses excluded: []
- collect: 0.4 s, bundle verify: okay, 479 bytes; host refs/guest/elfspike-s10/main = e177033 s10: commit made by claude in the guest, parent is the seed: yes
- teardown: shutdown + delete 13.8 s; running VMs now: []; total 51.8 s

<!-- s10-end-to-end.sh inserts its result above this line -->
