#!/bin/sh
# Build-time test of docker-nut-upsd, in the Dockerfile's test stage: the
# programs built from source are there and load, the alert rules match what
# upsmon says, and the program that leads NUT refuses a bad setting. The
# finished container is tests/image-smoke.sh's.
set -eu

fail=0
err() {
  printf 'FAIL: %s\n' "$*" >&2
  fail=1
}

# The rule on upsmon's raw line holds the text of the pinned source.
alerts=${ALERTS:-/tmp/alerts/logql.yaml}
upsmon=${NUT_UPSMON_SOURCE:-/tmp/nut-source/clients/upsmon.c}
pattern=$(awk '
  /^[[:space:]]*- alert: NutUpsdHostSyncExpired$/ { inrule = 1; next }
  inrule && /^[[:space:]]*- alert:/ { exit }
  inrule { print }
' "$alerts" | sed -n "s/.*|~ \`\([^\`]*\)\\$\` \[[^]]*\].*/\1/p")
if [ -z "$pattern" ] || ! grep -Fq "\"$pattern\"" "$upsmon"; then
  err "NutUpsdHostSyncExpired does not match upsmon's own words: pattern=${pattern:-<empty>}"
fi

# upsmon calls wall for its own notices, and the poweroff goes through dbus-send.
for b in upsd upsc upsmon upsdrvctl dbus-send wall; do
  command -v "$b" >/dev/null 2>&1 || err "$b is missing"
done
for driver in usbhid-ups snmp-ups apc_modbus dummy-ups; do
  [ -x "/usr/lib/nut/$driver" ] || err "the driver $driver is missing"
done
# 0.54 also says that libusb-exit-reconnect-deadlock.patch is in.
/usr/lib/nut/usbhid-ups -V 2>&1 | grep -q 'libusb 1.0) 0.54' || err 'usbhid-ups is not the patched libusb-1.0 driver'

# Only the loader sees a library that is gone or renamed.
for bin in /usr/sbin/upsd /usr/bin/upsc /usr/sbin/upsmon /usr/sbin/upsdrvctl /usr/lib/nut/*; do
  [ -x "$bin" ] || continue
  if ! out=$(ldd "$bin" 2>&1) || printf '%s\n' "$out" | grep -qE 'not found|Error loading'; then
    err "$bin does not load: $out"
  fi
done

# upsmon calls the program under three names, which an operator's own
# upsmon.conf can name too.
for name in nut-notify.sh nut-shutdown.sh nut-shutdown-noop.sh; do
  [ "$(readlink -f "/usr/local/bin/$name")" = /usr/local/bin/nut-upsd ] || err "$name is not the program"
done
line=$(NOTIFYTYPE=ONBATT UPSNAME=ups@localhost nut-notify.sh 'on battery' 2>&1)
[ "$line" = 'level=warn msg="UPS event" event="ONBATT" ups="ups" detail="on battery"' ] || err "nut-notify.sh wrote: $line"
if out=$(API_PORT=http nut-upsd 2>&1); then
  err "a bad setting did not stop the start: $out"
elif ! printf '%s\n' "$out" | grep -q '^level=error .*API_PORT'; then
  err "a bad setting was not named: $out"
fi

# BusyBox has no jq, so the shape of the parts list is checked by hand.
sbom=/usr/share/sbom/nut-upsd.cdx.json
[ "$(head -c 1 "$sbom")" = "{" ] && [ "$(tail -c 2 "$sbom")" = "}" ] || err "$sbom is no JSON object"
for part in nut libmodbus net-snmp; do
  grep -A1 "\"name\": \"$part\"" "$sbom" | grep -q '"version": "[0-9][0-9.]*"' || err "$sbom has no version of $part"
done

[ "$fail" -eq 0 ] && printf 'nut-upsd smoke: ok\n'
exit "$fail"
