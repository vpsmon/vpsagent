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
[[ $(nsenter -t "$pid" -n -- ls /sys/class/net 2>/dev/null | wc -l) -le 1 || $(nsenter -t "$pid" -n -- cat /proc/net/dev | wc -l) -le 3 ]] || fail 'it has a network'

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

if [[ -S /run/docker.sock || -S /var/run/docker.sock ]] && command -v docker >/dev/null; then
  echo '== Docker'
  ask /v1/apps | grep -q '"docker":"ok"' || fail 'Docker is not read'
  # An image needs no download when it is only a shell from this host's cache.
  if docker image inspect busybox >/dev/null 2>&1 || docker pull -q busybox >/dev/null 2>&1; then
    docker run --rm -d --name vpsagent-apps-test busybox sh -c 'echo kaboom; sleep 2; exit 4' >/dev/null
    wait_for 'the container crash' bash -c "runuser -u vpsagent -- curl -sS --unix-socket $SOCKET 'http://apps/v1/events?after=0' | grep -q '\"exit_code\":4'"
  fi
else
  echo '== no Docker'
  ask /v1/apps | grep -q '"docker":"unavailable"' || fail 'missing Docker is not reported'
fi

echo '== bad requests'
head -c 2000000 /dev/zero | tr '\0' a | runuser -u vpsagent -- curl -s --max-time 10 --unix-socket "$SOCKET" -H @- http://apps/v1/apps >/dev/null 2>&1 || true
head -c 50000000 /dev/zero | runuser -u vpsagent -- curl -s --max-time 10 --unix-socket "$SOCKET" --data-binary @- http://apps/v1/apps >/dev/null 2>&1 || true
[[ $(main_pid) == "$pid" ]] || fail 'it restarted'
wait_for 'an answer after bad requests' answers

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
