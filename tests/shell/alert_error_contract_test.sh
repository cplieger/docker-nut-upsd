#!/usr/bin/env bash
# Holds NutUpsdContainerError's anchored prefix and event exclusion against the
# structured records emitted by the shipped shell.
# shellcheck disable=SC2016  # backticks below are literal LogQL delimiters.
set -u

# shellcheck source-path=SCRIPTDIR
. "$(dirname -- "$0")/lib.sh"

ALERTS="${ALERTS:-$REPO_ROOT/alerts/logql.yaml}"
SHELL_ROOT="${SHELL_ROOT:-$REPO_ROOT}"
RULE=$(awk '
  /- alert: NutUpsdContainerError$/ { inrule = 1; next }
  inrule && /- alert: / { exit }
  inrule { print }
' "$ALERTS")
PREFIX_PATTERN=$(printf '%s\n' "$RULE" | sed -n 's/.*|~ `\([^`]*\)`.*/\1/p' | head -1)
EXCLUSION=$(printf '%s\n' "$RULE" | sed -n 's/.*!= `\([^`]*\)`.*/\1/p' | head -1)
case "$PREFIX_PATTERN|$EXCLUSION" in
  '^level=(error |warn msg="env var has a value that cannot be used)|msg="UPS event"') ;;
  *)
    printf 'harness error: unexpected NutUpsdContainerError matcher: prefix=%s exclusion=%s\n' \
      "${PREFIX_PATTERN:-<empty>}" "${EXCLUSION:-<empty>}" >&2
    exit 1
    ;;
esac

exclusion_owners=$(grep -oHF -- "$EXCLUSION" "$SHELL_ROOT"/*.sh || true)
expected_exclusion_owner="$SHELL_ROOT/nut-notify.sh:$EXCLUSION"
if [ "$exclusion_owners" = "$expected_exclusion_owner" ]; then
  ok 'only nut-notify owns the NutUpsdContainerError event-exclusion literal'
else
  no 'NutUpsdContainerError event-exclusion owner' \
    "expected exactly one hit in nut-notify.sh, got: $exclusion_owners"
fi

PREFIX='level=error '
bad=""
seen=0
while IFS= read -r record; do
  source_line=${record#*:*:}
  format=${source_line#*printf \'}
  format=${format%%\'*}
  seen=$((seen + 1))
  case "$format" in
    "$PREFIX"*) ;;
    *) bad="$bad ${record%%:*}:${record#*:}" ;;
  esac
done < <(grep -nHE "printf '[^']*level=error" "$SHELL_ROOT"/*.sh)

if [ "$seen" -gt 0 ] && [ -z "$bad" ]; then
  ok "every literal structured error format opens with the prefix NutUpsdContainerError reads from alerts/logql.yaml"
else
  no 'NutUpsdContainerError anchored prefix' "checked=$seen formats; nonmatching:$bad"
fi

notify_line=$(NOTIFYTYPE=FSD UPSNAME=ups sh "$REPO_ROOT/nut-notify.sh" 'forced shutdown' 2>&1)
container_line=$(SHUTDOWN_ON_BATTERY_CRITICAL=false sh "$REPO_ROOT/nut-shutdown-noop.sh" 2>&1)
if printf '%s\n' "$notify_line" | grep -Eq -- "$PREFIX_PATTERN" \
  && printf '%s\n' "$notify_line" | grep -Fq -- "$EXCLUSION" \
  && printf '%s\n' "$container_line" | grep -Eq -- "$PREFIX_PATTERN" \
  && ! printf '%s\n' "$container_line" | grep -Fq -- "$EXCLUSION"; then
  ok 'the forced-shutdown event is excluded while a container-owned error remains matched'
else
  no 'NutUpsdContainerError event exclusion' "notify=[$notify_line] container=[$container_line]"
fi

new_workdir >/dev/null
ENTRYPOINT="$SHELL_ROOT/validate.sh"
load_function warn_defaulted
ignored_line=$(_defaulted=' RBWARNTIME' RBWARNTIME=43200 warn_defaulted 2>&1)
other_warning='level=warn msg="battery percentage threshold disabled; low battery uses the runtime threshold" low_pct=0 low_rt=300'
if printf '%s\n' "$ignored_line" | grep -Eq -- "$PREFIX_PATTERN" \
  && ! printf '%s\n' "$other_warning" | grep -Eq -- "$PREFIX_PATTERN"; then
  ok 'a setting that takes its default rings NutUpsdContainerError, and another warning does not'
else
  no 'NutUpsdContainerError and an ignored setting' "line=[$ignored_line]"
fi

HOSTSYNC_RULE=$(awk '
  /^[[:space:]]*- alert: NutUpsdHostSyncExpired$/ { inrule = 1; next }
  inrule && /^[[:space:]]*- alert:/ { exit }
  inrule { print }
' "$ALERTS")
HOSTSYNC_PATTERN=$(printf '%s\n' "$HOSTSYNC_RULE" \
  | sed -n 's/.*|~ `\([^`]*\)` \[[^]]*\].*/\1/p')
if [ "$(printf '%s\n' "$HOSTSYNC_PATTERN" | grep -c .)" -ne 1 ]; then
  printf 'harness error: NutUpsdHostSyncExpired must carry one regex line filter\n' >&2
  exit 1
fi

hostsync_bare='Host sync timer expired, forcing shutdown'
hostsync_structured='level=warn msg="UPS event" event="ALARM" ups="ups" detail="Host sync timer expired, forcing shutdown"'
if printf '%s\n' "$hostsync_bare" | grep -Eq "$HOSTSYNC_PATTERN" \
  && ! printf '%s\n' "$hostsync_structured" | grep -Eq "$HOSTSYNC_PATTERN"; then
  ok 'NutUpsdHostSyncExpired accepts the bare upsmon record and rejects the phrase inside a structured detail field'
else
  no 'NutUpsdHostSyncExpired raw-record boundary' \
    "pattern=$HOSTSYNC_PATTERN"
fi

NOTIFY_EXEC_RULE=$(awk '
  /^[[:space:]]*- alert: NutUpsdNotifyExecFailed$/ { inrule = 1; next }
  inrule && /^[[:space:]]*- alert:/ { exit }
  inrule { print }
' "$ALERTS")
mapfile -t NOTIFY_EXEC_INCLUDES < <(
  printf '%s\n' "$NOTIFY_EXEC_RULE" \
    | grep -oE '\|= `[^`]+`' \
    | sed 's/^|= `//; s/`$//'
)
NOTIFY_EXEC_EXCLUSION=$(printf '%s\n' "$NOTIFY_EXEC_RULE" \
  | sed -n 's/.*!= `\([^`]*\)`.*/\1/p')
if [ "${#NOTIFY_EXEC_INCLUDES[@]}" -ne 2 ] || [ -z "$NOTIFY_EXEC_EXCLUSION" ]; then
  printf 'harness error: NutUpsdNotifyExecFailed must carry two include filters and one exclusion\n' >&2
  exit 1
fi

notify_exec_matches() {
  local line=$1 filter
  for filter in "${NOTIFY_EXEC_INCLUDES[@]}"; do
    printf '%s\n' "$line" | grep -Fq -- "$filter" || return 1
  done
  ! printf '%s\n' "$line" | grep -Fq -- "$NOTIFY_EXEC_EXCLUSION"
}

notify_exec_bare='notify: execvp(/usr/local/bin/nut-notify.sh) failed: No such file or directory'
notify_exec_structured='level=warn msg="UPS event" event="ALARM" ups="ups" detail="UPS ups: one or more active alarms: [execvp(/x) failed]"'
if notify_exec_matches "$notify_exec_bare" \
  && ! notify_exec_matches "$notify_exec_structured"; then
  ok 'NutUpsdNotifyExecFailed accepts the bare upsmon diagnostic and rejects the tokens inside a structured event record'
else
  no 'NutUpsdNotifyExecFailed raw-record boundary' \
    "includes=${NOTIFY_EXEC_INCLUDES[*]} exclusion=$NOTIFY_EXEC_EXCLUSION"
fi

report
