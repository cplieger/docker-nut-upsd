#!/usr/bin/env bash
# _resolve_cached_password(): the engine behind ADMIN_PASSWORD and the internal
# LOCAL_UPSMON_PASSWORD -- the two credentials this container generates itself.
#
# What it returns is written into upsd.users, where [admin] holds actions=set,
# actions=fsd and instcmds=all. So "the cache is trusted when it should not be"
# means upsd boots with FSD authority behind a truncated or all-whitespace
# password, re-served on every restart.
#
# tests/smoke.sh covers the happy path and the directory-at-the-cache-path
# refusal. This file covers the cache VALIDATION and short-generation refusal
# that nothing else reaches: a wrong-size cache, an all-whitespace cache of the
# right size, a generation pipeline yielding fewer than PASSWORD_LENGTH
# characters, and resolve_admin_password propagating that refusal.
#
# Lint directives for this whole file, each against a stated guarantee:
#   SC2015 - ok/no return 0 unconditionally, so `[ cond ] && ok || no` cannot mis-fire.
#   SC2034 - ADMIN_PASSWORD_CACHE and PASSWORD_* are inputs to code extracted
#     and sourced at runtime, so shellcheck cannot see the reads.
#   SC1090/SC1091 - the sourced paths are produced by extraction, so there is
#     nothing on disk for shellcheck to follow at lint time.
# shellcheck disable=SC2015,SC2034,SC1090,SC1091
set -u

# shellcheck source-path=SCRIPTDIR
. "$(dirname -- "$0")/lib.sh"
new_workdir >/dev/null

# The file under test; a caller who SET ENTRYPOINT wins (the red-check):
#   ENTRYPOINT=/tmp/mut-secrets.sh bash tests/shell/credential_cache_test.sh
SUBJECT="$REPO_ROOT/secrets.sh"
[ "$ENTRYPOINT" = "$REPO_ROOT/entrypoint.sh" ] || SUBJECT="$ENTRYPOINT"

# log_value lives in validate.sh, sourced alongside secrets.sh by the entrypoint.
ENTRYPOINT="$REPO_ROOT/validate.sh"
load_function log_value

ENTRYPOINT="$SUBJECT"
consts=$(extract_range '^readonly PASSWORD_RAW_BYTES=' '^readonly PASSWORD_MIN_LENGTH=') || exit 1
. "$consts"
load_function _replace_file
load_function _resolve_cached_password
load_function resolve_admin_password

CACHE_INVALID_MESSAGE=$(awk '
  /if \[ -s "\$_rcp_file" \]/ { next_printf = 1; next }
  next_printf && /printf .*level=warn msg=/ {
    line = $0
    sub(/^.*msg="/, "", line)
    sub(/" path=.*$/, "", line)
    print line
    exit
  }
' "$SUBJECT")
CACHE_INVALID_MESSAGE=${CACHE_INVALID_MESSAGE/\%s/ADMIN_PASSWORD}
if [ -z "$CACHE_INVALID_MESSAGE" ]; then
  printf 'harness error: could not read the invalid-cache diagnostic from secrets.sh\n' >&2
  exit 1
fi

CACHE="$WORK/admin_password"
ERR="$WORK/err.log"
ADMIN_PASSWORD_CACHE="$CACHE"

# resolve <cache-content-writer...>: plants a cache, resolves, and leaves the
# result in $PW / the log in $ERR. Returns the function's own status.
resolve() {
  : >"$ERR"
  PW=$(_resolve_cached_password ADMIN_PASSWORD "$CACHE" 2>"$ERR")
}

regenerated() {
  [ "${#PW}" -eq "$PASSWORD_LENGTH" ] && [ "$PW" != "$1" ] \
    && grep -Fq "$CACHE_INVALID_MESSAGE" "$ERR"
}

# n_chars <count> <char>: a repeated-byte string built without seq.
n_chars() {
  head -c "$1" /dev/zero | tr '\0' "$2"
}

# --- 1. the positive control: a good cache IS reused -----------------------------
#
# Every rejection case below would also pass against a function that regenerates
# unconditionally, which would silently rotate upsd's admin credential on every
# restart. This case is what makes the rest mean something.
GOOD=$(n_chars "$PASSWORD_LENGTH" A)
printf '%s' "$GOOD" >"$CACHE"
resolve
[ "$PW" = "$GOOD" ] && grep -q 'reusing ADMIN_PASSWORD from container FS' "$ERR" \
  && ok 'a cache of exactly PASSWORD_LENGTH printable bytes is reused verbatim' \
  || no 'valid cache reused' "got a different value (len ${#PW}) or no reuse log line"

# --- 2. an OVERSIZED cache is not silently truncated -----------------------------
#
# Isolates the `stat -Lc %s` clause: the read is capped at PASSWORD_LENGTH, so
# without the size test a grown or corrupted cache yields a well-formed
# PASSWORD_LENGTH-character prefix and is trusted. This fixture is not a symlink.
BIG=$(n_chars $((PASSWORD_LENGTH * 3)) A)
printf '%s' "$BIG" >"$CACHE"
resolve
regenerated "$GOOD" \
  && ok 'an oversized cache is rejected, not truncated to a usable-looking prefix' \
  || no 'oversized cache' "PW=[$PW] len=${#PW}; log: $(head -c 200 "$ERR")"

# --- 3. an all-WHITESPACE cache of the right size is treated as absent -----------
#
# Isolates the alphabet clause (`tr -d 'A-Za-z0-9'`): exactly PASSWORD_LENGTH
# space bytes passes the size AND length checks, so this clause is the only
# thing between a corrupted writable layer and a spaces-only [admin] password.
printf "%${PASSWORD_LENGTH}s" '' >"$CACHE"
resolve
regenerated "$GOOD" && [ -n "$(printf '%s' "$PW" | tr -d '[:space:]')" ] \
  && ok 'an all-whitespace cache of exactly PASSWORD_LENGTH bytes is regenerated, not served' \
  || no 'whitespace-only cache' "PW=[$PW] len=${#PW}; log: $(head -c 200 "$ERR")"

# --- 3b. ...and so is one whose trailing newline hides a truncated value ---------
#
# Isolates the `${#_rcp_pw} -eq PASSWORD_LENGTH` clause: PASSWORD_LENGTH-1
# printable bytes plus a newline is PASSWORD_LENGTH bytes on disk, and command
# substitution strips the newline before the alphabet clause sees it, so only
# the length check stands between a truncated value and upsd's [admin] account.
SHORT_BY_LF=$(n_chars $((PASSWORD_LENGTH - 1)) A)
printf '%s\n' "$SHORT_BY_LF" >"$CACHE"
resolve
regenerated "$SHORT_BY_LF" \
  && ok 'a right-sized cache shortened by command substitution is regenerated at full length' \
  || no 'command-substitution-shortened cache' "PW=[$PW] len=${#PW}; log: $(head -c 200 "$ERR")"

# --- 3c. a symlink is measured through the same target that head reads -----------
#
# The relative link text is exactly PASSWORD_LENGTH bytes. Plain `stat -c`
# therefore accepts the link itself while `head` follows it into a longer file.
SYMLINK_NAME=$(n_chars "$PASSWORD_LENGTH" s)
SYMLINK_TARGET="$WORK/$SYMLINK_NAME"
FOREIGN_PREFIX=$(n_chars "$PASSWORD_LENGTH" F)
printf '%s%s%s' "$FOREIGN_PREFIX" "$FOREIGN_PREFIX" "$FOREIGN_PREFIX" >"$SYMLINK_TARGET"
rm -f "$CACHE"
ln -s "$SYMLINK_NAME" "$CACHE"
if [ "${#SYMLINK_NAME}" -ne "$PASSWORD_LENGTH" ] \
  || [ "$(stat -c %s "$CACHE")" -ne "$PASSWORD_LENGTH" ] \
  || [ "$(stat -Lc %s "$CACHE")" -le "$PASSWORD_LENGTH" ]; then
  no 'symlink-cache fixture' 'the link text and target do not isolate follow-vs-lstat size'
else
  resolve
  [ "${#PW}" -eq "$PASSWORD_LENGTH" ] && [ "$PW" != "$FOREIGN_PREFIX" ] \
    && [ ! -L "$CACHE" ] && [ "$(cat "$CACHE")" = "$PW" ] \
    && grep -q 'cached ADMIN_PASSWORD invalid' "$ERR" \
    && ok 'a symlink to a longer credential is rejected, regenerated, and replaced' \
    || no 'symlinked credential cache' "PW=[$PW] link=$([ -L "$CACHE" ] && printf yes || printf no); log: $(head -c 200 "$ERR")"
fi

# --- 4. an undersized cache is rejected ------------------------------------------
#
# The truncated-write shape an interrupted write actually produces; cases 2 and
# 3b isolate the size and generated-value length clauses independently.
printf 'short' >"$CACHE"
resolve
regenerated "$GOOD" \
  && ok 'a truncated cache is rejected and regenerated' \
  || no 'undersized cache' "PW=[$PW] len=${#PW}; log: $(head -c 200 "$ERR")"

# --- 5. the self-heal is real: the new value replaces the bad cache -------------
[ "$(head -c "$PASSWORD_LENGTH" "$CACHE")" = "$PW" ] \
  && ok 'the regenerated password replaces the rejected cache (stable across the next restart)' \
  || no 'cache self-heal' 'the cache still holds the rejected value'

# --- 6. a SHORT generated password is refused, never used -----------------------
#
# base64 is the one stub -- the rest of the pipeline (head, tr, the length
# test) runs for real. Asserts status AND the absence of a cached weak value,
# not just the log line.
rm -f "$CACHE"
# Invoked by the extracted credential generator.
# shellcheck disable=SC2329
base64() {
  printf 'abc'
}
if resolve; then
  no 'short generation refused' "returned rc=0 with a ${#PW}-char password"
else
  [ -z "$PW" ] && [ ! -e "$CACHE" ] \
    && grep -q 'generated ADMIN_PASSWORD has unexpected length; refusing weak credentials' "$ERR" \
    && ok 'a short generated password returns non-zero, prints nothing, and caches nothing' \
    || no 'short generation refused' "PW=[$PW] cache_exists=$([ -e "$CACHE" ] && echo yes || echo no)"
fi

# --- 7. resolve_admin_password PROPAGATES the refusal ----------------------------
#
# A refused credential must fail the boot rather than continue with an empty
# ADMIN_PASSWORD. base64 is still stubbed short here, so the inner refusal is
# real.
if (
  ADMIN_PASSWORD=""
  resolve_admin_password 2>/dev/null
); then
  no 'refusal propagated' 'resolve_admin_password returned 0 after a refused generation'
else
  ok 'resolve_admin_password propagates the weak-credential refusal to the boot'
fi
unset -f base64

# --- 8. a fresh cache is generated without a corruption warning -----------------
rm -f "$CACHE"
: >"$ERR"
ADMIN_PASSWORD=""
if resolve_admin_password 2>"$ERR"; then
  [ "${#ADMIN_PASSWORD}" -eq "$PASSWORD_LENGTH" ] && [ -f "$CACHE" ] \
    && grep -q 'generated ADMIN_PASSWORD; cached for intra-container restarts' "$ERR" \
    && ! grep -q 'cached ADMIN_PASSWORD invalid' "$ERR" \
    && ok 'a missing cache generates ADMIN_PASSWORD without claiming corruption' \
    || no 'fresh-cache generation' "value_len=${#ADMIN_PASSWORD} cache_exists=$([ -e "$CACHE" ] && printf yes || printf no); log: $(head -c 200 "$ERR")"
else
  no 'fresh-cache generation' "resolve_admin_password returned non-zero: $(head -c 200 "$ERR")"
fi

# --- 9. an operator-supplied password bypasses generation -----------------------
rm -f "$CACHE"
: >"$ERR"
ADMIN_PASSWORD='operator supplied 123'
if resolve_admin_password 2>"$ERR"; then
  [ "$ADMIN_PASSWORD" = 'operator supplied 123' ] && [ ! -e "$CACHE" ] \
    && ok 'a non-empty ADMIN_PASSWORD passes through byte-for-byte without creating a cache' \
    || no 'operator password pass-through' "value=[$ADMIN_PASSWORD] cache_exists=$([ -e "$CACHE" ] && printf yes || printf no)"
else
  no 'operator password pass-through' "resolver returned non-zero: $(head -c 200 "$ERR")"
fi

# --- 10. credential-cache diagnostics never disclose credential bytes ---------
leak_failed=0
leak_generated=$(n_chars "$PASSWORD_LENGTH" G)
# Invoked by the extracted credential generator.
# shellcheck disable=SC2329
base64() {
  printf '%s' "$leak_generated"
}
log_omits() {
  ! grep -Fq "$1" "$ERR"
}

leak_reused=$(n_chars "$PASSWORD_LENGTH" R)
rm -rf "$CACHE"
printf '%s' "$leak_reused" >"$CACHE"
if ! resolve || ! grep -q 'reusing ADMIN_PASSWORD from container FS' "$ERR" \
  || ! log_omits "$leak_reused"; then
  leak_failed=1
fi

leak_rejected=$(n_chars "$PASSWORD_LENGTH" '!')
printf '%s' "$leak_rejected" >"$CACHE"
if ! resolve \
  || ! grep -q 'cached ADMIN_PASSWORD invalid' "$ERR" \
  || ! grep -q 'generated ADMIN_PASSWORD; cached for intra-container restarts' "$ERR" \
  || ! log_omits "$leak_rejected" || ! log_omits "$PW"; then
  leak_failed=1
fi

leak_generated=shortsecret
rm -f "$CACHE"
if resolve \
  || ! grep -q 'generated ADMIN_PASSWORD has unexpected length; refusing weak credentials' "$ERR" \
  || ! log_omits "$leak_generated"; then
  leak_failed=1
fi

leak_generated=$(n_chars "$PASSWORD_LENGTH" H)
rm -f "$CACHE"
mkdir "$CACHE"
if ! resolve \
  || ! grep -q 'generated ADMIN_PASSWORD but failed to cache' "$ERR" \
  || ! log_omits "$leak_generated"; then
  leak_failed=1
fi
rm -rf "$CACHE"
unset -f base64 log_omits

[ "$leak_failed" -eq 0 ] \
  && ok 'credential-cache diagnostics omit reused, rejected, and generated credential bytes' \
  || no 'credential-cache diagnostic secrecy' 'a diagnostic arm was not reached or disclosed its credential bytes'

ENTRYPOINT="$SUBJECT"
load_function _install_nut_config
INSTALL_SRC="$WORK/install-staging"
INSTALL_DST="$WORK/install-destination"
CHOWN_ARGS="$WORK/chown.args"
CHMOD_ARGS="$WORK/chmod.args"
# shellcheck disable=SC2329
chown() {
  printf '%s\n' "$*" >"$CHOWN_ARGS"
  if [ "$_inst_case" = chown ]; then
    printf 'simulated chown failure\n' >&2
    return 1
  fi
  return 0
}
# shellcheck disable=SC2329
chmod() {
  printf '%s\n' "$*" >"$CHMOD_ARGS"
  if [ "$_inst_case" = chmod ]; then
    printf 'simulated chmod failure\n' >&2
    return 1
  fi
  return 0
}
for _inst_case in chown chmod; do
  printf 'staged bytes\n' >"$INSTALL_SRC"
  printf 'old bytes\n' >"$INSTALL_DST"
  : >"$CHOWN_ARGS"
  : >"$CHMOD_ARGS"
  : >"$ERR"
  case "$_inst_case" in
    chown)
      _inst_args_file="$CHOWN_ARGS"
      _inst_expected_args="root:nut $INSTALL_SRC"
      ;;
    chmod)
      _inst_args_file="$CHMOD_ARGS"
      _inst_expected_args="640 $INSTALL_SRC"
      ;;
  esac
  INSTALL_CAUSE=
  if _install_nut_config "$INSTALL_SRC" "$INSTALL_DST" INSTALL_CAUSE 2>"$ERR"; then
    no "staged install refuses $_inst_case failure before rename" "returned success after $_inst_case failed"
  else
    [ "$(cat "$INSTALL_DST")" = 'old bytes' ] \
      && [ "$(cat "$INSTALL_SRC")" = 'staged bytes' ] \
      && [ "$(cat "$_inst_args_file")" = "$_inst_expected_args" ] \
      && [ -n "$INSTALL_CAUSE" ] \
      && printf '%s' "$INSTALL_CAUSE" | grep -Fq "simulated $_inst_case failure" \
      && [ ! -s "$ERR" ] \
      && ok "staged install refuses $_inst_case failure before rename" \
      || no "staged install refuses $_inst_case failure before rename" "dst=[$(cat "$INSTALL_DST")] log=[$(head -c 200 "$ERR")]"
  fi
done
unset -f chown chmod

CACHE="$WORK/missing-parent/admin_password"
if resolve \
  && [ "${#PW}" -eq "$PASSWORD_LENGTH" ] \
  && grep -Eq 'level=warn msg="generated ADMIN_PASSWORD but failed to cache; a new value will be generated on next restart" path=.* err="[^"]+"$' "$ERR"; then
  ok 'a cache mktemp failure returns its cause in the structured warning'
else
  no 'cache mktemp failure cause' "value_len=${#PW} log=[$(head -c 200 "$ERR")]"
fi

CACHE="$WORK/admin_password"
WRITE_TARGET="$WORK/cache-write-target"
mkdir "$WRITE_TARGET"
# Invoked by the extracted credential generator.
# shellcheck disable=SC2329
mktemp() {
  printf '%s\n' "$WRITE_TARGET"
}
if resolve \
  && [ "${#PW}" -eq "$PASSWORD_LENGTH" ] \
  && grep -Eq 'level=warn msg="generated ADMIN_PASSWORD but failed to cache; a new value will be generated on next restart" path=.* err="[^"]+"$' "$ERR"; then
  ok 'a cache staging-write failure returns its cause in the structured warning'
else
  no 'cache staging-write failure cause' "value_len=${#PW} log=[$(head -c 200 "$ERR")]"
fi
unset -f mktemp

RENAME_SRC="$WORK/missing-staging"
RENAME_DST="$WORK/rename-destination"
printf 'old bytes\n' >"$RENAME_DST"
RENAME_CAUSE=
if _replace_file "$RENAME_SRC" "$RENAME_DST" RENAME_CAUSE; then
  no 'failed atomic rename' 'returned success after mv failed'
else
  [ "$(cat "$RENAME_DST")" = 'old bytes' ] \
    && [ -n "$RENAME_CAUSE" ] \
    && printf '%s' "$RENAME_CAUSE" | grep -Fq "$RENAME_SRC" \
    && ok 'a failed atomic rename preserves the destination and returns mv cause' \
    || no 'failed atomic rename' "dst=[$(cat "$RENAME_DST")] cause=[$RENAME_CAUSE]"
fi

report
