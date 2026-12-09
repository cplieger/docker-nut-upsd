#!/usr/bin/env bash
# The boot's driver PID-file wait, with and without a mounted ups.conf.user.
# The PID file's path is built from UPS_DRIVER and UPS_NAME, which a mounted
# ups.conf.user need not match, so a rejected value pasted into either setting
# must reach neither the timeout records nor the startup records (security
# standard 10.2: a rejected setting is named, never its value). UPS_NAME is
# logged once the driver has confirmed it by writing that PID file.
# shellcheck disable=SC2015  # ok/no return 0 unconditionally, so `[ cond ] && ok || no` cannot mis-fire.
set -u

# shellcheck source-path=SCRIPTDIR
. "$(dirname -- "$0")/lib.sh"
new_workdir >/dev/null

CANARY=pasted-credential-canary
SUBJECT="$ENTRYPOINT"
LIFECYCLE="$REPO_ROOT/lifecycle.sh"

DRIVER_WAIT=$(extract_range '^start_nut_daemon "upsdrvctl" 90 ' '^start_nut_daemon "upsd" 30 ' \
  "$WORK/driver-wait.sh") || exit 1
ENTRYPOINT="$LIFECYCLE"
WAIT_FOR_PIDFILE=$(extract_function wait_for_pidfile "$WORK/wait-for-pidfile.sh") || exit 1
DRIVER_PIDFILE=$(extract_function driver_pidfile "$WORK/driver-pidfile.sh") || exit 1
DRIVER_BINARY=$(extract_function driver_binary "$WORK/driver-binary.sh") || exit 1
ENTRYPOINT="$SUBJECT"

cat >"$WORK/drive-driver-wait.sh" <<'DRIVER'
#!/usr/bin/env bash
set -u
PIDFILE_POLL_MAX=2
PIDFILE_POLL_INTERVAL=0.01
. "$WAIT_FOR_PIDFILE"
. "$DRIVER_PIDFILE"
. "$DRIVER_BINARY"
start_nut_daemon() { :; }
read_pidfile() { [ "$DRIVER_UP" = 1 ] && printf '4242'; }
pid_matches_binary() { [ "$DRIVER_UP" = 1 ]; }
user_override_present() { [ "$1" = ups.conf ] && [ "$OVERRIDE" = 1 ]; }
teardown_all() { :; }
. "$DRIVER_WAIT"
DRIVER
chmod +x "$WORK/drive-driver-wait.sh"

# run_driver_wait <override 0|1> <driver up 0|1> <ups name> <driver>
run_driver_wait() {
  if env OVERRIDE="$1" DRIVER_UP="$2" UPS_NAME="$3" UPS_DRIVER="$4" \
    WAIT_FOR_PIDFILE="$WAIT_FOR_PIDFILE" DRIVER_PIDFILE="$DRIVER_PIDFILE" \
    DRIVER_BINARY="$DRIVER_BINARY" DRIVER_WAIT="$DRIVER_WAIT" \
    bash "$WORK/drive-driver-wait.sh" >"$WORK/stdout" 2>"$WORK/stderr"; then
    RUN_RC=0
  else
    RUN_RC=$?
  fi
}

stderr_one_line() {
  tr '\n' '|' <"$WORK/stderr"
}

while IFS='|' read -r _label _ups _driver; do
  run_driver_wait 1 0 "$_ups" "$_driver"
  [ "$RUN_RC" -eq 1 ] \
    && ! grep -Fq "$CANARY" "$WORK/stderr" \
    && ! grep -Fq '/var/run/nut/' "$WORK/stderr" \
    && grep -Fq 'level=error msg="UPS driver did not confirm a live PID for the expected binary in time"' "$WORK/stderr" \
    && grep -Fqx 'level=error msg="the UPS driver PID file did not appear; the mounted ups.conf.user section name and driver directive must equal UPS_NAME and UPS_DRIVER" file=ups.conf.user' "$WORK/stderr" \
    && ok "a mounted ups.conf.user mismatch with $_label names the settings without their values or the PID-file path" \
    || no "override mismatch with $_label" "rc=$RUN_RC stderr=$(stderr_one_line)"
done <<CASES
a pasted UPS_NAME|$CANARY|usbhid-ups
a pasted UPS_DRIVER|ups|$CANARY
CASES

run_driver_wait 0 0 "$CANARY" usbhid-ups
[ "$RUN_RC" -eq 1 ] \
  && ! grep -Fq "$CANARY" "$WORK/stderr" \
  && ! grep -Fq 'ups.conf.user' "$WORK/stderr" \
  && grep -Fq 'level=error msg="UPS driver did not confirm a live PID for the expected binary in time"' "$WORK/stderr" \
  && ok 'a generated ups.conf leaves the override record out and keeps the value out of the timeout' \
  || no 'generated ups.conf timeout' "rc=$RUN_RC stderr=$(stderr_one_line)"

# The positive control: a confirmed driver opens the wait, and only then is the
# UPS name in the log.
run_driver_wait 1 1 ups usbhid-ups
[ "$RUN_RC" -eq 0 ] \
  && [ "$(cat "$WORK/stderr")" = 'level=info msg="UPS driver started" ups=ups' ] \
  && ok 'a confirmed driver PID logs the UPS name it confirmed' \
  || no 'confirmed driver' "rc=$RUN_RC stderr=$(stderr_one_line)"

report
