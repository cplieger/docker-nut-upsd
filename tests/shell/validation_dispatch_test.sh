#!/usr/bin/env bash
# The validation row dispatch: _check(), _check_optional(), and
# _dispatch_check().
#
# tests/smoke.sh drives every shipped row through check_required_vars and
# check_optional_vars. This file covers direct dispatch, optional empty-value
# handling, cross-field validation, inventory parity, and credential secrecy.
#
# _check exits on refusal (the entrypoint's fail-closed path), so every direct
# call that can fail runs in a subshell used as the condition.
#
# Lint directives for this whole file, each against a stated guarantee:
#   SC2015 - ok/no return 0 unconditionally, so `[ cond ] && ok || no` cannot mis-fire.
#   SC2034 - the env vars assigned here are inputs to code extracted and
#     sourced at runtime, so shellcheck cannot see the reads.
#   SC1090/SC1091 - the sourced paths are produced by extraction, so there is
#     nothing on disk for shellcheck to follow at lint time.
# shellcheck disable=SC2015,SC2034,SC1090,SC1091
set -u

# shellcheck source-path=SCRIPTDIR
. "$(dirname -- "$0")/lib.sh"
new_workdir >/dev/null

# The file under test; a caller who SET ENTRYPOINT wins (the red-check):
#   ENTRYPOINT=/tmp/mut-validate.sh bash tests/shell/validation_dispatch_test.sh
[ "$ENTRYPOINT" = "$REPO_ROOT/entrypoint.sh" ] && ENTRYPOINT="$REPO_ROOT/validate.sh"

# The dispatch layer plus every validator the rows below route to. Loaded, not
# stubbed: a dispatch test whose validators are fakes proves only that the fakes
# ran.
for fn in log_value strip_leading_zeros validate_no_control_chars validate_identifier \
  validate_no_hash validate_no_quotes validate_no_backslash validate_no_whitespace \
  nut_stored_word validate_nut_word validate_no_brackets validate_numeric validate_positive validate_port \
  validate_port_or_zero \
  validate_percent _dispatch_check _check _check_optional check_required_vars \
  check_optional_vars driver_transport run_validations; do
  load_function "$fn"
done

ERR="$WORK/err.log"
UPS_NAME=ups
LOWBATT_PERCENT=""

# --- 1. an unknown CHECK name fails closed ---------------------------------------
#
# A typo'd check name must not mean "this variable is now unvalidated".
if (_dispatch_check UPS_NAME ups notacheck) 2>"$ERR"; then
  no 'unknown check refused' 'a misspelled check name was silently accepted'
else
  grep -q 'unknown validation check' "$ERR" \
    && ok 'a row naming an unknown check fails with the unknown-check error' \
    || no 'unknown check refused' "refused without the unknown-check line: $(head -c 200 "$ERR")"
fi

# NUT's atoi-consumed timing values accept INT_MAX and refuse INT_MAX+1.
if validate_numeric DEADTIME 2147483647 2>"$ERR"; then
  ok 'the largest value representable by the NUT C-int consumer is accepted'
else
  no 'NUT C-int upper boundary accepted' "INT_MAX was rejected: $(head -c 200 "$ERR")"
fi

: >"$ERR"
if validate_numeric DEADTIME 2147483648 2>"$ERR"; then
  no 'NUT C-int overflow refused' 'INT_MAX+1 was accepted'
elif grep -Fq 'msg="env var must not exceed 2147483647" var=DEADTIME' "$ERR" \
  && ! grep -Fq 2147483648 "$ERR"; then
  ok 'the first value above the NUT C-int boundary is refused by the ceiling arm'
else
  no 'NUT C-int overflow refused' "wrong refusal: $(head -c 200 "$ERR")"
fi

: >"$ERR"
if validate_numeric DEADTIME 000000000000000001 2>"$ERR" && [ ! -s "$ERR" ]; then
  ok 'an 18-digit zero-padded value is accepted at the raw digit ceiling'
else
  no '18-digit raw numeric boundary accepted' "rejected or emitted a diagnostic: $(head -c 200 "$ERR")"
fi

# --- 9b. jointly disabled low-battery thresholds fail closed ---------------------
#
# Each row accepts zero because zero disables only that axis; the pair is
# unsafe together because ignorelb discards the UPS low-battery flag while
# both derived paths can never assert. Drives run_validations so this
# exercises the cross-field boundary.
# run_validation_with NAME=VALUE...: run_validations over a valid
# configuration with the given settings replaced.
run_validation_with() (
  UPS_NAME=ups
  UPS_DESC='Test UPS'
  UPS_DRIVER=usbhid-ups
  UPS_PORT=auto
  API_USER=monuser
  API_PASSWORD=secret
  API_ADDRESS=0.0.0.0
  API_PORT=3493
  API_TLS=true
  METRICS_PORT=9199
  METRICS_ADDRESS=0.0.0.0
  ADMIN_PASSWORD=adminpass
  SHUTDOWN_ON_BATTERY_CRITICAL=false
  DBUS_PROBE_INTERVAL=300
  POLLFREQ=5
  POLLFREQALERT=5
  DEADTIME=15
  FINALDELAY=5
  HOSTSYNC=15
  NOCOMMWARNTIME=300
  RBWARNTIME=43200
  COMMS_WATCHDOG=true
  COMMS_CHECK_INTERVAL=15
  COMMS_RECOVERY_TIMEOUT=90
  COMMS_FAST_RETRIES=3
  COMMS_BACKOFF_FACTOR=5
  LOWBATT_PERCENT=""
  LOWBATT_RUNTIME=""
  for _assignment in "$@"; do
    printf -v "${_assignment%%=*}" '%s' "${_assignment#*=}"
  done
  run_validations
)

run_lowbatt_validation() {
  run_validation_with "LOWBATT_PERCENT=$1" "LOWBATT_RUNTIME=$2"
}

for zero in 0 00 000; do
  if run_lowbatt_validation "$zero" "$zero" 2>"$ERR"; then
    ok "both low-battery thresholds at $zero are accepted as the hardware default"
  else
    no "both low-battery thresholds at $zero accepted" "the hardware-default configuration was refused: $(head -c 200 "$ERR")"
  fi
done

if run_lowbatt_validation 0 300 2>"$ERR" \
  && run_lowbatt_validation 20 0 2>"$ERR"; then
  ok 'a zero threshold stays valid when the other low-battery axis is active'
else
  no 'single disabled low-battery axis accepted' "a coherent single-axis configuration was refused: $(head -c 200 "$ERR")"
fi

# --- 10. the two hand-maintained inventories agree -------------------------------
#
# The variable list appears in validation rows and assignments in
# canonicalize_validated_values. Omitting one leaves the variable validated
# but written with its raw bytes, with nothing failing anywhere. Read both
# inventories from the production file rather than restating expected names.
row_vars=$(awk '
  /^[[:space:]]+_check(_optional|_or_default)? [A-Z_][A-Z0-9_]* / { print $2 }
' "$ENTRYPOINT" | sort)
unchecked_rows=$(awk '
  /^[[:space:]]+_check(_optional|_or_default)? [A-Z_][A-Z0-9_]* / && NF < 4 { print NR ":" $0 }
' "$ENTRYPOINT")
if [ -z "$unchecked_rows" ]; then
  ok 'every validation row names at least one check'
else
  no 'validation rows carry checks' "rows with no check names: $unchecked_rows"
fi

canonical_vars=$(awk '
  /^canonicalize_validated_values\(\)/ { in_canonical = 1; next }
  in_canonical && /^}/ { exit }
  in_canonical && /^[[:space:]]+[A-Z_][A-Z0-9_]*=/ {
    name = $1
    sub(/=.*/, "", name)
    print name
  }
' "$ENTRYPOINT" | sort)

if [ -z "$row_vars" ] || [ -z "$canonical_vars" ]; then
  printf 'harness error: could not extract both validation inventories\n' >&2
  exit 1
fi

if [ "$row_vars" = "$canonical_vars" ]; then
  ok 'validation rows and canonicalizer carry the same variable inventory'
else
  no 'validation inventory parity' \
    "rows: $row_vars; canonicalizer: $canonical_vars"
fi

# --- 11. normalize_bool's canonical OUTPUT, not just its refusal ------------------
#
# Every production consumer compares the output with the literal `true`, so
# the spelling table is the implementation and swapping an accepted spelling
# between the two arms would reverse a safety toggle while smoke.sh stays green.
load_function normalize_bool

if [ "$(normalize_bool API_TLS true)" = "true" ] \
  && [ "$(normalize_bool API_TLS TRUE)" = "true" ] \
  && [ "$(normalize_bool API_TLS 1)" = "true" ] \
  && [ "$(normalize_bool API_TLS yes)" = "true" ] \
  && [ "$(normalize_bool API_TLS On)" = "true" ] \
  && [ "$(normalize_bool API_TLS false)" = "false" ] \
  && [ "$(normalize_bool API_TLS FALSE)" = "false" ] \
  && [ "$(normalize_bool API_TLS 0)" = "false" ] \
  && [ "$(normalize_bool API_TLS no)" = "false" ] \
  && [ "$(normalize_bool API_TLS Off)" = "false" ]; then
  ok 'normalize_bool maps every accepted spelling to its canonical true or false output'
else
  no 'normalize_bool canonical outputs' 'an accepted boolean spelling mapped to the wrong canonical value'
fi

# Credentials retain trailing LF for fail-closed validation; presentation values strip it.
load_function canonicalize_validated_values
credential_lf=$(printf 'filesecret\nx')
credential_lf=${credential_lf%x}

credential_lf_refused() (
  case "$1" in
    API_PASSWORD)
      API_PASSWORD="$credential_lf"
      canonicalize_validated_values
      _dispatch_check API_PASSWORD "$API_PASSWORD" control
      ;;
    ADMIN_PASSWORD)
      ADMIN_PASSWORD="$credential_lf"
      canonicalize_validated_values
      _dispatch_check ADMIN_PASSWORD "$ADMIN_PASSWORD" control
      ;;
  esac
)

for credential_name in API_PASSWORD ADMIN_PASSWORD; do
  : >"$ERR"
  if credential_lf_refused "$credential_name" 2>"$ERR"; then
    no "$credential_name trailing LF refused" 'the credential was silently canonicalized and accepted'
  elif grep -Fq "msg=\"env var contains control characters\" var=$credential_name" "$ERR"; then
    ok "$credential_name retains a trailing LF for the named fail-closed refusal"
  else
    no "$credential_name trailing LF refused" "wrong refusal: $(head -c 200 "$ERR")"
  fi
done

if (
  UPS_DESC="$credential_lf"
  canonicalize_validated_values
  [ "$UPS_DESC" = filesecret ]
  _dispatch_check UPS_DESC "$UPS_DESC" control
); then
  ok 'the same trailing LF remains canonicalized for a presentation value'
else
  no 'presentation trailing LF canonicalized' 'UPS_DESC did not strip to filesecret and pass validation'
fi

empty_nut_word=$(printf '\303\244\303\266')
: >"$ERR"
if validate_nut_word API_PASSWORD "$empty_nut_word" 2>"$ERR"; then
  no 'empty stored NUT word refused' 'a credential with no preserved byte was accepted'
elif grep -Fq 'msg="env var becomes an empty NUT word after parsing" var=API_PASSWORD' "$ERR"; then
  ok 'a credential with no preserved byte is refused before it becomes an empty stored word'
else
  no 'empty stored NUT word refused' "wrong refusal: $(head -c 200 "$ERR")"
fi

nut_word_501=$(head -c 501 /dev/zero | tr '\0' A)
nut_word_502="${nut_word_501}A"
if ! validate_nut_word API_PASSWORD "$nut_word_501" 2>"$ERR"; then
  no 'bundled NUT client password boundary accepted' "501 bytes were refused: $(head -c 200 "$ERR")"
elif validate_nut_word API_PASSWORD "$nut_word_502" 2>"$ERR"; then
  no 'bundled NUT client password overflow refused' '502 bytes were accepted'
elif grep -Fq 'limit=501' "$ERR"; then
  ok 'the bundled NUT client password boundary accepts 501 bytes and refuses 502'
else
  no 'bundled NUT client password overflow refused' "wrong refusal: $(head -c 200 "$ERR")"
fi

# --- 12. every refusal names the setting and never its value --------------
#
# An operator who pastes a credential into the wrong variable must not find it
# in the container log. Every row's every check is driven with a value that
# fails that check, and each refusal arm of a check gets its own probe.
CANARY=pasted-credential-canary
row_table=$(awk '
  /^[[:space:]]+_check(_optional|_or_default)? [A-Z_][A-Z0-9_]* / {
    printf "%s:", $2
    for (i = 4; i <= NF; i++) {
      printf "%s%s", (i == 4 ? "" : ","), $i
    }
    print ""
  }
' "$ENTRYPOINT")
if [ "$(printf '%s\n' "$row_table" | grep -c .)" -lt 20 ]; then
  printf 'harness error: could not extract the validation rows\n' >&2
  exit 1
fi

# rejected_probes CHECK: one value per refusal arm of CHECK, each holding the
# canary or, for a digits-only arm, a digit string as distinctive.
rejected_probes() {
  case "$1" in
    control) printf '%s\r\n' "$CANARY" ;;
    quotes) printf '%s"\n' "$CANARY" ;;
    backslash) printf '%s\\\n' "$CANARY" ;;
    hash) printf '%s#\n' "$CANARY" ;;
    nospace) printf '%s x\n' "$CANARY" ;;
    nut_word)
      for _ in $(seq 21); do printf '%s' "$CANARY"; done
      printf '\n'
      ;;
    brackets) printf '%s]\n' "$CANARY" ;;
    identifier) printf '%s!\n-%s\n' "$CANARY" "$CANARY" ;;
    numeric) printf '%s\n4242424242424\n' "$CANARY" ;;
    positive) printf '%s\n4242424242424\n0000000000000\n' "$CANARY" ;;
    port) printf '%s\n4242424242424\n0000000000000\n4242424\n' "$CANARY" ;;
    bool) printf '%s\n' "$CANARY" ;;
    port_or_zero | percent) printf '%s\n4242424242424\n4242424\n' "$CANARY" ;;
    *) return 1 ;;
  esac
}

while IFS=: read -r row_name row_checks; do
  IFS=, read -r -a row_check_list <<<"$row_checks"
  for row_check in "${row_check_list[@]}"; do
    if ! row_probes=$(rejected_probes "$row_check"); then
      printf 'harness error: no rejected-value probe for validation check %s\n' "$row_check" >&2
      exit 1
    fi
    while IFS= read -r row_value; do
      case "$row_value" in
        *"$CANARY"*) row_needle=$CANARY ;;
        *) row_needle=$row_value ;;
      esac
      : >"$ERR"
      if (_dispatch_check "$row_name" "$row_value" "$row_check") 2>"$ERR"; then
        no "$row_name $row_check refusal" "the probe $row_needle was accepted"
      elif grep -Fq "var=$row_name" "$ERR" && ! grep -Fq "$row_needle" "$ERR"; then
        ok "$row_name $row_check refuses $row_needle naming the setting, without its value"
      else
        no "$row_name $row_check refusal" "wrong or value-bearing diagnostic: $(head -c 300 "$ERR")"
      fi
    done <<<"$row_probes"
  done
done <<<"$row_table"

for bool_name in SHUTDOWN_ON_BATTERY_CRITICAL COMMS_WATCHDOG API_TLS; do
  : >"$ERR"
  if (normalize_bool "$bool_name" "$CANARY" >/dev/null) 2>"$ERR"; then
    no "$bool_name boolean refusal" 'the canary was accepted as a boolean'
  elif grep -Fq "var=$bool_name" "$ERR" && ! grep -Fq "$CANARY" "$ERR"; then
    ok "$bool_name refuses a non-boolean naming the setting, without its value"
  else
    no "$bool_name boolean refusal" "wrong or value-bearing diagnostic: $(head -c 300 "$ERR")"
  fi
done

# The cross-field refusals name the settings and print none of their values.
while IFS='|' read -r cross_label cross_msg cross_needles cross_a cross_b; do
  : >"$ERR"
  if run_validation_with "$cross_a" "$cross_b" 2>"$ERR"; then
    no "$cross_label refusal" "accepted $cross_a $cross_b"
    continue
  fi
  cross_leaked=""
  for cross_needle in $cross_needles; do
    grep -Fq "$cross_needle" "$ERR" && cross_leaked="$cross_leaked $cross_needle"
  done
  if grep -Fq "msg=\"$cross_msg\"" "$ERR" && [ -z "$cross_leaked" ]; then
    ok "$cross_label refusal names the settings, without their values"
  else
    no "$cross_label refusal" "leaked:${cross_leaked:- none} stderr: $(head -c 300 "$ERR")"
  fi
done <<CASES
DEADTIME poll floor|DEADTIME must be at least the larger of POLLFREQ and POLLFREQALERT|4241 4242424|DEADTIME=4241|POLLFREQ=4242424
network driver UPS_PORT|UPS_PORT must be a host or host:port endpoint for a network driver|$CANARY snmp-ups|UPS_DRIVER=snmp-ups|UPS_PORT=/dev/$CANARY
METRICS_PORT and API_PORT|METRICS_PORT must differ from API_PORT|4243|METRICS_PORT=4243|API_PORT=4243
CASES

# --- 12b. nine wrong values take their default ------------------------------------
#
# The boot's own block, from the canonicalizer to the last default, so the order of
# the three steps is under test too. Loading the passwords is not the subject.
for fn in normalize_bool _check_or_default drop_unusable_tuning warn_defaulted; do
  load_function "$fn"
done
VALIDATE_SH=$ENTRYPOINT
ENTRYPOINT="${BOOT_SH:-$REPO_ROOT/entrypoint.sh}"
boot_defaults=$(extract_range '^canonicalize_validated_values$' '^warn_defaulted$' "$WORK/boot-defaults.sh") || exit 1
ENTRYPOINT=$VALIDATE_SH

# after_boot NAME VALUE: what NAME is once the boot has filled its defaults.
after_boot() (
  set -euf
  # shellcheck disable=SC2329 # the sourced block calls it
  load_password_file() { :; }
  unset "$1"
  [ "$2" = UNSET ] || eval "$1=\$2"
  . "$boot_defaults"
  eval "printf '%s' \"\$$1\""
)

# falls_back NAME DEFAULT VALUE...: each VALUE gives way to DEFAULT, with one warning.
falls_back() {
  local tuned=$1 default=$2 value got
  shift 2
  for value in "$@"; do
    got=$(after_boot "$tuned" "$value" 2>"$ERR")
    if [ "$got" = "$default" ] && [ "$(cat "$ERR")" = "level=warn msg=\"env var has a value that cannot be used, so its default counts\" var=$tuned default=\"$default\"" ]; then
      ok "$tuned takes $default for a value it cannot use, with one warning"
    else
      no "$tuned default for a wrong value" "value=$value got=$got stderr: $(head -c 300 "$ERR")"
    fi
  done
}

# stays NAME WANT VALUE: VALUE, or UNSET, ends as WANT without a word.
stays() {
  local got
  got=$(after_boot "$1" "$3" 2>"$ERR")
  if [ "$got" = "$2" ] && [ ! -s "$ERR" ]; then
    ok "$1 is $2 for '$3', without a word"
  else
    no "$1 for '$3'" "got=$got stderr: $(head -c 300 "$ERR")"
  fi
}

while read -r tuned default good bad; do
  read -r -a bad_values <<<"$bad"
  falls_back "$tuned" "$default" "${bad_values[@]}" "$CANARY" '*' 99999999999999999999 \
    "$(printf '7\rx')" "$(printf '7\nx')"
  stays "$tuned" "$default" UNSET
  stays "$tuned" "$default" ''
  for value in ${good//,/ }; do
    stays "$tuned" "$value" "$value"
  done
done <<'ROWS'
DBUS_PROBE_INTERVAL 300 0,2147483647 -1 5m 2147483648
NOCOMMWARNTIME 300 0,2147483647 -1 5m 2147483648
RBWARNTIME 43200 0,2147483647 -1 12h 2147483648
COMMS_WATCHDOG true OFF,false,yes offf 2
COMMS_CHECK_INTERVAL 15 0,2147483647 -1 15s 2147483648
COMMS_RECOVERY_TIMEOUT 90 1,2147483647 0 90s 2147483648
COMMS_FAST_RETRIES 3 1,2147483647 0 1.5 2147483648
COMMS_BACKOFF_FACTOR 5 1,2147483647 0 x5 2147483648
ROWS
falls_back UPS_DESC 'My UPS' 'the "rack" UPS' 'rack #2' 'rack\2' "$(printf 'a\rb')" "$(printf 'a\nb')"
stays UPS_DESC 'Rack UPS, 2nd floor (left)' 'Rack UPS, 2nd floor (left)'
stays UPS_DESC 'My UPS' UNSET

# What NUT times a shutdown by still stops the start.
for kept in POLLFREQ POLLFREQALERT DEADTIME FINALDELAY HOSTSYNC LOWBATT_PERCENT LOWBATT_RUNTIME; do
  if run_validation_with "$kept=$CANARY" 2>"$ERR"; then
    no "$kept refusal" 'a wrong value started the container'
  else
    grep -q "^level=error .* var=$kept" "$ERR" \
      && ok "a wrong $kept still stops the start" \
      || no "$kept refusal" "wrong refusal: $(head -c 300 "$ERR")"
  fi
done

# --- 13. the documented and the validated inventories agree ----------------------
#
# docs/configuration.md's environment table is the operator-facing contract; the shipped
# `_check <NAME>` rows, the password files the entrypoint loads, and the variables the
# exporter reads itself with `os.Getenv`, are what gets validated. Documenting a new
# generated variable without adding its validation row, or retiring a row
# while leaving the variable documented, puts an unchecked value into a NUT
# config file with every other test green. Read both sides out of the tracked
# files at run time and compare as sets so reordering either does not matter.
documented="$WORK/documented-vars"
validated="$WORK/validated-vars"

# The sed program matches literal Markdown backticks around environment names.
# shellcheck disable=SC2016
sed -n 's/^| `\([A-Z][A-Z0-9_]*\)` |.*/\1/p' "$REPO_ROOT/docs/configuration.md" \
  | sort -u >"$documented"
{
  awk '/^[[:space:]]+_check(_optional|_or_default)? [A-Z][A-Z0-9_]* / { print $2 }' "$ENTRYPOINT"
  sed -n 's/^load_password_file \([A-Z_]*\) .*/\1_FILE/p' "$REPO_ROOT/entrypoint.sh"
  for go_file in "$REPO_ROOT"/*.go; do
    case "$go_file" in *_test.go) continue ;; esac
    sed -n 's/.*os\.Getenv("\([A-Z][A-Z0-9_]*\)").*/\1/p' "$go_file"
  done
} | sort -u >"$validated"

if [ ! -s "$documented" ] || [ ! -s "$validated" ]; then
  no 'validation inventory parsed' 'docs/configuration.md or the shipped validation rows produced an empty inventory'
elif diff -u "$documented" "$validated" >"$WORK/inventory.diff"; then
  ok 'every documented environment variable has a shipped validation row, and every row is documented'
else
  no 'documented and validated environment inventories match' "$(cat "$WORK/inventory.diff")"
fi

# --- 13b. published defaults match shipped assignments ---------------------------
documented_defaults="$WORK/documented-defaults"
shipped_defaults="$WORK/shipped-defaults"
documented_default_names="$WORK/documented-default-names"
shipped_default_names="$WORK/shipped-default-names"

# The separator is a detached argument (`-t '='`, never `-t=`) here and in the
# join below: uutils coreutils, the default sort on ubuntu-26.04 runners, reads
# the `=` of `-t=` as the flag/value delimiter and gets an EMPTY separator —
# sort exits 2 ("separator must be exactly one character long"), and join
# silently emits nothing at exit 0. GNU sort takes either form.
# The sed program matches literal Markdown backticks in the final table cell.
# shellcheck disable=SC2016
sed -n 's/^| `\([A-Z][A-Z0-9_]*\)` |.*| `\([^`]*\)` |$/\1=\2/p' \
  "$REPO_ROOT/docs/configuration.md" | sort -t '=' -k1,1 >"$documented_defaults"
# The sed program matches literal shell parameter expansion in entrypoint.sh.
# shellcheck disable=SC2016
sed -n 's/^: "${\([A-Z][A-Z0-9_]*\):=\(.*\)}"$/\1=\2/p' \
  "$REPO_ROOT/entrypoint.sh" | sort -t '=' -k1,1 >"$shipped_defaults"

cut -d= -f1 "$documented_defaults" | sort -u >"$documented_default_names"
cut -d= -f1 "$shipped_defaults" | sort -u >"$shipped_default_names"

if [ ! -s "$documented_defaults" ] || [ ! -s "$shipped_defaults" ]; then
  no 'default inventories parsed' 'docs/configuration.md or entrypoint.sh produced an empty default inventory'
elif ! diff -u "$documented_default_names" "$shipped_default_names" >"$WORK/default-inventory.diff"; then
  no 'documented and shipped default inventories match' "$(cat "$WORK/default-inventory.diff")"
else
  default_mismatches=$(join -t '=' -j1 "$documented_defaults" "$shipped_defaults" \
    -o 0,1.2,2.2 | awk -F= '
      $2 != $3 {
        printf "%s: docs=%s shipped=%s\n", $1, $2, $3
      }
    ')
  if [ -z "$default_mismatches" ]; then
    ok 'every literal documented default matches its shipped entrypoint assignment'
  else
    no 'documented defaults match shipped assignments' "$default_mismatches"
  fi
fi

report
