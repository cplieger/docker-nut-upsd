#!/usr/bin/env bash
# load_password_file(): API_PASSWORD_FILE and ADMIN_PASSWORD_FILE each decide alone
# once they are set, the password is what the file holds less one line ending, and no
# refusal shows the value or the path, which a mistake can fill with the password.

# Lint:
#   SC2015: lib.sh's ok/no return 0, so `[ c ] && ok || no` cannot misfire.
#   SC2034: the extracted function reads the *_PASSWORD_FILE variables through eval.
# shellcheck disable=SC2015,SC2034
set -u

# shellcheck source-path=SCRIPTDIR
. "$(dirname -- "$0")/lib.sh"
new_workdir >/dev/null

ENTRYPOINT="$REPO_ROOT/validate.sh"
load_function log_value
ENTRYPOINT="$REPO_ROOT/secrets.sh"
load_function load_password_file

umask 077
FILE=$WORK/secretpath

# load -- sets RC, LOG and GOT: the password with an x behind it, and the name the
# checks give it.
load() {
  RC=0
  GOT=$(
    load_password_file API_PASSWORD 2>"$WORK/log" || exit
    printf '%sx %s' "$API_PASSWORD" "${API_PASSWORD_NAME:-API_PASSWORD}"
  ) || RC=$?
  LOG=$(cat "$WORK/log")
}

API_PASSWORD=from-env
load
[ "$RC$GOT$LOG" = '0from-envx API_PASSWORD' ] && ok 'without the file the variable stays' || no 'without the file the variable stays' "rc=$RC got=$GOT log=$LOG"

API_PASSWORD=''
API_PASSWORD_FILE=$FILE
while IFS='|' read -r name content want; do
  # shellcheck disable=SC2059
  printf "$content" >"$FILE"
  load
  [ "$RC" -eq 0 ] && [ "$GOT" = "${want}x API_PASSWORD_FILE" ] && [ -z "$LOG" ] && ok "$name" || no "$name" "rc=$RC got=$GOT log=$LOG"
done <<'CASES'
a file without a line ending|wxyz abcd|wxyz abcd
one line ending is the file's|wxyz abcd\n|wxyz abcd
a Windows line ending is the file's|wxyz abcd\r\n|wxyz abcd
blanks at both ends are the password's| wxyz | wxyz 
a percent sign and a dollar are the password's|50%% $HOME\n|50% $HOME
CASES

printf 'filepass' >"$FILE"
API_PASSWORD=envpass
load
[ "$RC$GOT" = '0filepassx API_PASSWORD_FILE' ] && printf '%s' "$LOG" | grep -q 'level=warn msg="API_PASSWORD is ignored' \
  && ok 'the file wins over the variable, with a warning' || no 'the file wins over the variable' "rc=$RC got=$GOT log=$LOG"
got=$(
  export API_PASSWORD
  load_password_file API_PASSWORD 2>/dev/null
  env | grep -c filepass
)
[ "$got" = 0 ] && ok 'the password from the file is in no child' || no 'the password from the file is in no child' "found $got times"

API_PASSWORD=''
for want in '600 0' '640 0' '644 1' '604 1'; do
  mode=${want% *} want=${want#* }
  chmod "$mode" "$FILE"
  load
  got=$(printf '%s' "$LOG" | grep -c 'level=warn msg="everyone can read the password file".*hint="run chmod o= on it"')
  [ "$RC" -eq 0 ] && [ "$got" -eq "$want" ] && { [ "$want" -eq 1 ] || [ -z "$LOG" ]; } \
    && ok "a password file at mode $mode logs $want warnings" || no "a password file at mode $mode logs $want warnings" "rc=$RC log=$LOG"
done
chmod 600 "$FILE"
API_PASSWORD=envpass

# refused NAME WANT -- the start stops with WANT and shows neither path nor value,
# also when API_PASSWORD would have done.
refused() {
  load
  [ "$RC" -eq 1 ] && printf '%s' "$LOG" | grep -q "level=error msg=\"$2" \
    && ! printf '%s' "$LOG" | grep -q 'secretpath\|envpass\|wxyz' \
    && ok "$1" || no "$1" "rc=$RC log=$LOG"
}

for content in 'wxyz\n\n' 'wxyz\nabcd\n' 'wxyz\r'; do
  # shellcheck disable=SC2059
  printf "$content" >"$FILE"
  refused "a file with '$content' stops the start" 'the file API_PASSWORD_FILE names must hold the password alone'
done
printf ' \n' >"$FILE"
refused 'a blank file stops the start' 'the file API_PASSWORD_FILE names is blank'
printf 'a\000b\000' >"$FILE"
refused 'a UTF-16 file stops the start' 'the file API_PASSWORD_FILE names is not plain text'
head -c 5000 /dev/zero | tr '\000' a >"$FILE"
refused 'a file far too large stops the start' 'the file API_PASSWORD_FILE names is larger than 4096 bytes'
rm "$FILE"
refused 'a missing file stops the start' 'API_PASSWORD_FILE does not name a readable file'
mkdir "$FILE"
refused 'a folder stops the start' 'API_PASSWORD_FILE does not name a readable file'
API_PASSWORD_FILE=' '
refused 'a blank name stops the start' 'API_PASSWORD_FILE is set and names no file'

# The other setting goes the same way, and the generated one is not made for it.
printf 'adminpass' >"$WORK/admin"
ADMIN_PASSWORD='' ADMIN_PASSWORD_FILE=$WORK/admin
load_password_file ADMIN_PASSWORD 2>/dev/null
[ "$ADMIN_PASSWORD" = adminpass ] && ok 'ADMIN_PASSWORD_FILE sets ADMIN_PASSWORD' || no 'ADMIN_PASSWORD_FILE' "got=$ADMIN_PASSWORD"

report
