# vpsagent

`vpsagent` is the headless, open-source sender for VPSmon Cloud. It collects host metrics through [vpsmonlib](https://github.com/vpsmon/vpsmonlib) and sends them over outbound HTTPS.

## Supported platforms

Linux with systemd on AMD64, ARM64, 32-bit x86 (386), and 32-bit ARM
(ARMv6 or newer). The ARM build uses `GOARM=6`, including Raspberry Pi OS
32-bit on Pi 1, Zero, 2, and 3. Installers select binaries for userspace bitness,
including a 32-bit OS running under a 64-bit kernel. Remote updates use the same
architecture as the running agent.

## Installation prerequisites

New installations use Bash, curl, sha256sum, and standard Linux/systemd
administration tools. The agent is a standalone binary.

Allow at least 320 MiB free in `/opt` during installation. Downloads have byte
and time limits. No verifier is downloaded and executed automatically.

## Helper scripts

```bash
sudo /opt/vpsagent/update.sh
sudo /opt/vpsagent/remove.sh
```

## Data sent to Cloud

Normal 15-second uploads include host resource usage, uptime/load, network rates,
process count, and writable disk capacity. Read-only Snap/ISO images are excluded
from disk monitoring. The agent opens no inbound port.

Selecting **Show live processes** in Cloud requests up to five process names and
CPU/memory percentages on subsequent heartbeats. These details go to a separate
endpoint, stay briefly in Cloud memory, and never enter the metrics database or
backups. Closing/stopping the view ends requests; the lease expires after 30
seconds without renewal. CPU is measured over one second as a share of the whole
server, and processes with the same name are combined with a count.
Command arguments, environment variables, logs, sockets, and containers are not
sent in this live view.

Saved incident snapshots are a separate option, off by default.
`VPSAGENT_INCIDENT_SNAPSHOTS` controls them on the server:

- unset: follow the Cloud workspace setting **Include top processes in alerts**.
  The agent captures top processes only while Cloud confirms the setting is on.
- `true`: always capture processes and containers, regardless of the workspace setting.
- `false`: never capture.

Captures happen when a reading first reaches the workspace's alert threshold,
which Cloud returns with each accepted upload (90% before the first answer with
`true`). Process lists are measured on demand at that moment. Normal Cloud resource uploads continue
if a live-process request fails. Incident captures are limited to 100 containers,
bounded text fields, and the 256 KiB request budget. If optional details cannot
fit or Cloud rejects them, the agent retries the resource heartbeat without them.

## Collection freshness

Cloud uploads require a measurement collected within the last minute. The agent
uploads each advancing collection timestamp once, skips frozen samples, and
resumes when fresh collection returns. Cloud also persists timestamp progress so
new upload IDs cannot make an old measurement look current. Keep the VPS clock
synced with NTP; Cloud tolerates five minutes of clock skew. A rejected or
superseded measurement (HTTP 400, 409, 413, or 422) is skipped, and the next fresh
measurement remains eligible. Other transient failures use bounded backoff;
only credential rejection stops the uploader until reconfiguration and restart.

Optional Docker, GPU and process collection shares a three-second deadline and a
1 MiB output limit; timed-out Unix commands are terminated as a process group.
Disk capacity probes use a bounded worker pool and collection deadline. A blocked
filesystem cannot stop CPU, memory and network samples. Unavailable disk readings
are omitted rather than relabeled as fresh. ZFS datasets and mount paths with
escaped characters are supported.

Disk lists always serialize as arrays, including when no readings are available.
Disk entries that exceed Cloud's field limits or contain invalid percentages
are omitted so one unsupported mount cannot block the resource heartbeat.
Omissions report partial or unavailable disk collection rather than recovery.
The `X-Vpsagent-Disk-Status` request header reports `complete`, `partial`, or
`unavailable`; newer Cloud versions preserve disk alerts until complete readings
prove recovery. Older Cloud versions ignore the header and keep accepting the
resource JSON. Deploy the Cloud change before the agent to preserve unknown disk
status throughout a rollout.

## Updates from Cloud

Remote updates are **off by default**. After migrating an existing installation
through a trusted release and applying the new service limits, opt in with:

```bash
sudo /opt/vpsagent/vpsagent enable-remote-updates
```

Then open **Server details → Server settings → Update agent** in Cloud. Cloud
chooses the latest published signed release; updates happen only when you press
the button. A new install can opt in with `install.sh --enable-remote-updates`.
Disable requests locally with:

```bash
sudo /opt/vpsagent/vpsagent disable-remote-updates
```

A separate outbound HTTPS control check runs every 30 seconds, even if resource
collection stalls or telemetry is paused by billing. It reports release version,
Linux architecture, local opt-in state, and update progress. It does not renew
the metrics heartbeat. No SSH credentials or new inbound ports are needed.

The unprivileged agent writes only a bounded request (ID, version, expiry) into
`/var/lib/vpsagent-control/requests`. A separate root systemd path/service pair
accepts only newer releases from `vpsmon/vpsagent`. It verifies the Sigstore
manifest signature against the GitHub release workflow identity and trusted TUF
roots, then checks the binary against the signed SHA-256 manifest. The helper
cannot accept a command, download URL, or installation path from Cloud. Signing
uses GitHub Actions OIDC; no reusable release signing secret is stored in CI.

The helper atomically replaces `/opt/vpsagent/vpsagent`, restarts its service,
and waits for the agent to report readiness after a fresh collection and its
first upload attempt. A Cloud outage does not block readiness. Failed startup
restores `vpsagent.previous`. A separate stable recovery executable and
root-owned boot unit recover interrupted replacements before the agent starts.
This recovery unit is installed for every new installation and provisioned by
manual updates and remote-update setup, regardless of remote update opt-in.
Interrupted downloads leave the current binary in place. Cloud retains up
to 20 update jobs per server and expires unfinished jobs after 15 minutes. Keep
the VPS clock synchronized. Updates require outbound HTTPS access to GitHub and
the Sigstore TUF service. A restart briefly interrupts telemetry.

Diagnostics: `journalctl -u vpsagent-update.service` and
`systemctl status vpsagent-update.path`. An unprivileged agent cannot turn on the
root-owned opt-in marker. Disabling requests allows a verified update already in
progress to finish. Removal stops the updater and removes its managed state.

Tests: `go test -race ./...`. The isolated Linux/systemd integration test is
explicit: build `go test -c ./internal/update`, then run the test binary as root
with `VPSAGENT_SYSTEMD_TEST=1 -test.run TestSystemdUpdateAndRollback`. It uses
unique temporary units, exercises an unprivileged request in a read-only mount
namespace, confirms a failed Cloud connection still reaches notify readiness,
confirms a process that never sends READY rolls back, and cleans up its units.
Release CI runs this test on its Ubuntu systemd host with `sudo`.

## App monitoring

Off by default. When on, the agent tells Cloud every minute which containers and
systemd services run on the server, and within seconds when a container crashes. Turn it on
or off on the server:

```bash
sudo /opt/vpsagent/vpsagent enable-apps
sudo /opt/vpsagent/vpsagent disable-apps
```

A new install can turn it on with `install.sh --enable-apps`.

Log lines are sent only while the workspace allows crash logs in Cloud. After you turn
that off, the next upload can still contain some. App uploads are
separate from metrics: when they fail, metrics continue. While app monitoring is off,
the agent tells Cloud only that, once an hour.

The agent has no privileges and cannot open Docker's socket. Adding it to the
`docker` group would make it equal to root, so a separate root service,
`vpsagent-apps.service`, reads for it. That service has no network access, no
capabilities and a read-only file system. It listens on
`/run/vpsagent-apps/apps.sock`, which only root and the `vpsagent` group can open,
and answers three requests:

- `/v1/apps`: name, image, state, health, CPU, memory, restarts and published ports
  of containers and services.
- `/v1/events?after=N`: starts, stops, deploys, crashes and health changes. It
  remembers the last 500.
- `/v1/logs?event=ID`: the end of an app's log, at most 50 lines and 8 KiB, read once
  right after a crash, an out-of-memory kill or a failed health check. The service
  keeps the last 20 in memory and never reads the log of an app that works. Values
  that look like secrets are removed. This recognizes common patterns, not every secret.

The agent cannot name a container, service, path, command or Docker request, and
the service changes nothing on the server. It does not start Docker when you have
stopped it. It does not return environment
variables, commands or container labels other than Compose and Swarm names.
Docker's socket itself gives full control, so the code that uses it is kept small:
`internal/apphelper` here and `apps` in vpsmonlib.

An agent update or rollback restarts the service with the program then installed.
Crashes in those few seconds are caught up on. Other events of a systemd service that
ended meanwhile are not. Only a manual update (`update.sh`) also replaces the service's unit
file. After remote updates, run `enable-apps` again to get a newer one.
`remove.sh` removes it. Diagnostics: `journalctl -u vpsagent-apps.service`.

`scripts/test-apps.sh` tests all of this on a disposable systemd host.

## Coordinated library releases

The agent uses the published `vpsmonlib v0.0.12` module. For future shared-library
changes, publish the matching library release before updating the agent's module
version and checksums.
For unpublished local changes, use a temporary Go workspace containing both
repositories and a workspace replacement pointing the library module to its
local checkout. Published agent builds use the pinned module without local path
replacements.
