#!/usr/bin/env bash
# Tests app monitoring with real systemd units and paths. Run as root on a
# disposable host that has no vpsagent:
#   build() { go build -ldflags "-X github.com/vpsmon/vpsagent/internal/update.Version=$1" -o "/tmp/$1" ./cmd/vpsagent; }
#   build v0.0.1; build v0.0.2; sudo bash scripts/test-apps.sh /tmp/v0.0.1 /tmp/v0.0.2
set -euo pipefail

OLD=${1:?old binary} NEW=${2:?new binary}
DIR=/opt/vpsagent
UNIT=vpsagent-apps.service
SOCKET=/run/vpsagent-apps/apps.sock

[[ $EUID -eq 0 ]] || { echo 'Run as root.' >&2; exit 1; }
for tool in curl nsenter runuser; do
  command -v "$tool" >/dev/null || { echo "This test needs $tool." >&2; exit 1; }
done
if [[ -e $DIR || -e /etc/systemd/system/$UNIT || -e /etc/systemd/system/vpsagent.service ]] || id vpsagent >/dev/null 2>&1; then
  echo 'This host has a vpsagent. Use a disposable one.' >&2
  exit 1
fi

fail() { echo "FAIL: $*" >&2; journalctl -u "$UNIT" -n 30 --no-pager >&2 || true; exit 1; }
ask() { runuser -u vpsagent -- curl -sS --max-time 20 --unix-socket "$SOCKET" "http://apps$1"; }
wait_for() {
  local what=$1; shift
  for _ in $(seq 60); do "$@" >/dev/null 2>&1 && return; sleep 1; done
  fail "never happened: $what"
}
main_pid() { systemctl show -p MainPID --value "$UNIT"; }
runs() { local pid; pid=$(main_pid); [[ $pid != 0 && $(sha256sum <"/proc/$pid/exe") == "$(sha256sum <"$1")" ]]; }
answers() { ask /v1/apps | grep -q '"systemd":"ok"'; }
replace() { install -m 0755 "$1" "$DIR/.new"; mv -f "$DIR/.new" "$DIR/vpsagent"; }
crashed() { ask '/v1/events?after=0' | grep -q '"key":"systemd:vpsagent-apps-test.service","type":"crashed"'; }

cleanup() {
  systemctl disable --now "$UNIT" vpsagent-apps-test.service >/dev/null 2>&1 || true
  docker rm -f vpsagent-apps-test vpsagent-apps-slow >/dev/null 2>&1 || true
  rm -rf "$DIR" "/etc/systemd/system/$UNIT" /etc/systemd/system/vpsagent-apps-test.service
  systemctl daemon-reload
  systemctl reset-failed vpsagent-apps-test.service >/dev/null 2>&1 || true
  userdel vpsagent >/dev/null 2>&1 || true
  groupdel vpsagent >/dev/null 2>&1 || true
}
trap cleanup EXIT

groupadd --system vpsagent
useradd --system --gid vpsagent --no-create-home --shell /usr/sbin/nologin vpsagent
install -d -m 0755 "$DIR"
printf 'created_user=true\ncreated_group=true\n' >"$DIR/.managed"
install -m 0755 "$OLD" "$DIR/vpsagent"

echo '== enable'
"$DIR/vpsagent" enable-apps
systemctl is-active --quiet "$UNIT" || fail 'not active'
systemctl is-enabled --quiet "$UNIT" || fail 'not enabled'
wait_for 'first answer' answers
"$DIR/vpsagent" enable-apps # Again, over a running one.
wait_for 'answer after enabling twice' answers

echo '== who may ask'
[[ $(stat -c '%U:%G %a' "$SOCKET") == 'root:vpsagent 660' ]] || fail "socket $(stat -c '%U:%G %a' "$SOCKET")"
[[ $(stat -c '%U:%G %a' "${SOCKET%/*}") == 'root:vpsagent 750' ]] || fail 'directory mode'
runuser -u nobody -- curl -sS --max-time 5 --unix-socket "$SOCKET" http://apps/v1/apps >/dev/null 2>&1 && fail 'another user got an answer'

echo '== what the service may do'
pid=$(main_pid)
grep -q '^CapEff:[[:space:]]*0*$' "/proc/$pid/status" || fail 'it has capabilities'
grep -q '^CapBnd:[[:space:]]*0*$' "/proc/$pid/status" || fail 'it can gain capabilities'
grep -q '^NoNewPrivs:[[:space:]]*1$' "/proc/$pid/status" || fail 'it can gain privileges'
nsenter -t "$pid" -m -- touch /etc/vpsagent-apps-test 2>/dev/null && fail 'it can write to /etc'
nsenter -t "$pid" -m -- touch "$DIR/vpsagent-apps-test" 2>/dev/null && fail 'it can write to its program'
[[ $(readlink "/proc/$pid/ns/net") != "$(readlink /proc/1/ns/net)" ]] || fail 'it has a network'
[[ $(nsenter -t "$pid" -n -- cat /proc/net/dev | grep -c :) == 1 ]] || fail 'it has more than a loopback interface'

echo '== a service that crashes'
cat >/etc/systemd/system/vpsagent-apps-test.service <<'EOF'
[Service]
ExecStart=/bin/sh -c 'echo "cannot open the database, password=hunter2hunter2"; sleep 2; exit 3'
EOF
systemctl daemon-reload
systemctl start vpsagent-apps-test.service
wait_for 'the crash' crashed
id=$(ask '/v1/events?after=0' | grep -o '{[^{}]*vpsagent-apps-test[^{}]*}' | grep '"type":"crashed"' | grep -o '"id":"[^"]*"' | head -1 | cut -d'"' -f4)
log=$(ask "/v1/logs?event=$id")
[[ $log == *'cannot open the database'* ]] || fail "log: $log"
[[ $log != *hunter2* ]] || fail 'the log shows a password'

echo '== a service that crashes while the helper restarts'
systemctl stop "$UNIT"
systemctl start vpsagent-apps-test.service
sleep 3
systemctl start "$UNIT"
wait_for 'the missed crash' crashed
pid=$(main_pid)

if [[ -S /run/docker.sock || -S /var/run/docker.sock ]] && command -v docker >/dev/null; then
  echo '== Docker'
  wait_for 'Docker to be read' bash -c "runuser -u vpsagent -- curl -sS --unix-socket $SOCKET http://apps/v1/apps | grep -q '\"docker\":\"ok\"'"
  # An image needs no download when it is only a shell from this host's cache.
  if docker image inspect busybox >/dev/null 2>&1 || docker pull -q busybox >/dev/null 2>&1; then
    docker run --rm -d --name vpsagent-apps-test busybox sh -c 'echo kaboom; sleep 2; exit 4' >/dev/null
    wait_for 'the container crash' bash -c "runuser -u vpsagent -- curl -sS --unix-socket $SOCKET 'http://apps/v1/events?after=0' | grep -q '\"exit_code\":4'"

    echo '== the log of a container that restarted and kept writing'
    docker run -d --restart=always --name vpsagent-apps-test busybox sh -c 'if [ -e /ran ]; then while :; do echo working; sleep 0.02; done; fi; touch /ran; echo kaboom; sleep 1; exit 6' >/dev/null
    wait_for 'the second container crash' bash -c "runuser -u vpsagent -- curl -sS --unix-socket $SOCKET 'http://apps/v1/events?after=0' | grep -q '\"exit_code\":6'"
    sleep 5
    docker rm -f vpsagent-apps-test >/dev/null
    id=$(ask '/v1/events?after=0' | grep -o '{[^{}]*"exit_code":6[^{}]*}' | grep -o '"id":"[^"]*"' | head -1 | cut -d'"' -f4)
    log=$(ask "/v1/logs?event=$id")
    [[ $log == *kaboom* ]] || fail "the reason is not in the log: $log"

    echo '== a slow stop stays a stop after a restart of the helper'
    docker run -d --name vpsagent-apps-test busybox sh -c 'trap "sleep 6; exit 143" TERM; while :; do sleep 0.2; done' >/dev/null
    sleep 1
    docker stop -t 20 vpsagent-apps-test >/dev/null
    systemctl restart "$UNIT"
    wait_for 'the stop' bash -c "runuser -u vpsagent -- curl -sS --unix-socket $SOCKET 'http://apps/v1/events?after=0' | grep -q '\"exit_code\":143'"
    ask '/v1/events?after=0' | grep -o '{[^{}]*"exit_code":143[^{}]*}' | grep -q '"type":"stopped"' || fail "$(ask '/v1/events?after=0')"
    docker rm -f vpsagent-apps-test >/dev/null
    pid=$(main_pid)
  fi
  if systemctl is-active --quiet docker.socket; then
    echo '== Docker stays stopped'
    # The first makes the helper look at the container while Docker is stopping. The
    # second makes that take longer than the time between two snapshots.
    docker run -d --name vpsagent-apps-test --stop-signal SIGWINCH busybox sh -c 'trap "sleep 3; exit 0" WINCH; while :; do sleep 0.2; done' >/dev/null
    docker run -d --name vpsagent-apps-slow --stop-timeout 40 busybox sleep infinity >/dev/null
    sleep 1
    before=$(systemctl show -p ActiveEnterTimestampMonotonic --value docker.service)
    systemctl stop docker.service 2>/dev/null
    sleep 15
    state=$(systemctl is-active docker.service || true)
    after=$(systemctl show -p ActiveEnterTimestampMonotonic --value docker.service)
    answer=$(ask /v1/apps)
    systemctl start docker.service
    docker rm -f vpsagent-apps-test vpsagent-apps-slow >/dev/null
    [[ $state != active && $after == "$before" ]] || fail 'Docker was started again, by the service or by another program that uses its socket'
    wait_for 'Docker again' bash -c "runuser -u vpsagent -- curl -sS --unix-socket $SOCKET http://apps/v1/apps | grep -q '\"docker\":\"ok\"'"
  fi
else
  echo '== no Docker'
  wait_for 'missing Docker to be reported' bash -c "runuser -u vpsagent -- curl -sS --unix-socket $SOCKET http://apps/v1/apps | grep -q '\"docker\":\"unavailable\"'"
fi

echo '== bad requests'
head -c 2000000 /dev/zero | tr '\0' a | runuser -u vpsagent -- curl -s --max-time 10 --unix-socket "$SOCKET" -H @- http://apps/v1/apps >/dev/null 2>&1 || true
head -c 50000000 /dev/zero | runuser -u vpsagent -- curl -s --max-time 10 --unix-socket "$SOCKET" --data-binary @- http://apps/v1/apps >/dev/null 2>&1 || true
[[ $(main_pid) == "$pid" ]] || fail 'it restarted'
wait_for 'an answer after bad requests' answers

journalctl -u "$UNIT" --no-pager -q | grep -q 'notification message' && fail 'it writes warnings to the journal'
echo "journal reads and checks used $(($(systemctl show -p CPUUsageNSec --value "$UNIT") / 1000000)) ms of CPU"

echo '== update and rollback'
replace "$NEW"
wait_for 'the new program' runs "$NEW"
wait_for 'an answer from the new program' answers
replace "$OLD"
wait_for 'the old program' runs "$OLD"
wait_for 'an answer from the old program' answers
echo "memory: $(systemctl show -p MemoryCurrent --value "$UNIT") bytes"

echo '== disable'
"$DIR/vpsagent" disable-apps
"$DIR/vpsagent" disable-apps # Nothing left to do.
[[ ! -e /etc/systemd/system/$UNIT && ! -e $SOCKET ]] || fail 'something is left'
systemctl is-active --quiet "$UNIT" && fail 'still active'

echo '== remove'
"$DIR/vpsagent" enable-apps
wait_for 'an answer before removal' answers
bash "$DIR/remove.sh" --yes
[[ ! -e /etc/systemd/system/$UNIT && ! -e $SOCKET && ! -e $DIR ]] || fail 'something is left'
systemctl is-active --quiet "$UNIT" && fail 'still active'
id vpsagent >/dev/null 2>&1 && fail 'the user is left'
echo 'app monitoring tests passed'
