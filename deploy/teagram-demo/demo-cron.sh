#!/usr/bin/env bash
# Root crontab helpers for the demo installers. Sourced only.
#
# Each job is one crontab line tagged with a marker comment. Installing a job
# replaces only its own line, so reinstalling keeps exactly one entry and the
# rest of the root crontab is left as it was.

DEMO_CRON_REPO=/opt/teagram-demo
DEMO_CRON_PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin

demo_cron_fail() {
  printf 'teagram-demo: %s\n' "$1" >&2
  return 1
}

demo_cron_require_daemon() {
  command -v crontab >/dev/null 2>&1 || { demo_cron_fail 'crontab is not installed'; return 1; }
  command -v pgrep >/dev/null 2>&1 || { demo_cron_fail 'pgrep is required to check the cron daemon'; return 1; }
  if pgrep -x crond >/dev/null 2>&1 || pgrep -x cron >/dev/null 2>&1; then
    return 0
  fi
  demo_cron_fail 'the cron daemon (crond) is not running; start it and rerun the installer'
}

demo_cron_require_utc() {
  [[ "$(date +%z)" == +0000 ]] || demo_cron_fail 'the host clock must be UTC for the demo cron schedule'
}

demo_cron_read_is_absent() {
  local error_file=$1 message
  message=$(<"$error_file")
  case "$message" in
    'no crontab for root'|\
    "crontab: can't open 'root': No such file or directory"|\
    "crontab: can't open '/var/spool/cron/crontabs/root': No such file or directory"|\
    "crontab: can't open '/var/spool/cron/root': No such file or directory")
      return 0
      ;;
    *)
      return 1
      ;;
  esac
}

demo_cron_read_current() {
  local allow_absent=$1 tmp_dir
  tmp_dir=$(mktemp -d "${TMPDIR:-/tmp}/teagram-demo-crontab.XXXXXXXX") || {
    demo_cron_fail 'could not prepare a private temporary directory to read the root crontab'
    return 1
  }

  if crontab -l >"$tmp_dir/current" 2>"$tmp_dir/error"; then
    if ! cat "$tmp_dir/current"; then
      rm -rf -- "$tmp_dir"
      demo_cron_fail 'could not read the root crontab output'
      return 1
    fi
  elif [[ "$allow_absent" == true ]] && demo_cron_read_is_absent "$tmp_dir/error"; then
    :
  else
    if ! cat "$tmp_dir/error" >&2; then
      if ! rm -rf -- "$tmp_dir"; then
        demo_cron_fail 'could not remove the temporary root crontab read files'
        return 1
      fi
      demo_cron_fail 'could not report the root crontab read error'
      return 1
    fi
    if ! rm -rf -- "$tmp_dir"; then
      demo_cron_fail 'could not remove the temporary root crontab read files'
      return 1
    fi
    demo_cron_fail 'could not read the root crontab; leaving it unchanged'
    return 1
  fi

  if ! rm -rf -- "$tmp_dir"; then
    demo_cron_fail 'could not remove the temporary root crontab read files'
    return 1
  fi
  return 0
}

demo_cron_lock_installers() {
  local lock="${ACTIVITY_STATE_DIR:-/var/lib/teagram-demo-activity}/cron-install.lock" owner
  command -v flock >/dev/null 2>&1 || {
    demo_cron_fail 'flock is required to serialize root crontab updates'
    return 1
  }
  owner=$(id -u) || {
    demo_cron_fail 'could not identify the crontab installer owner'
    return 1
  }
  [[ ! -L "$lock" ]] || {
    demo_cron_fail 'root crontab installer lock must not be a symlink'
    return 1
  }
  if [[ ! -e "$lock" ]]; then
    if ! (umask 077 && set -o noclobber && : >"$lock") 2>/dev/null; then
      [[ -e "$lock" || -L "$lock" ]] || {
        demo_cron_fail 'could not create the root crontab installer lock'
        return 1
      }
    fi
  fi
  [[ -f "$lock" && ! -L "$lock" && "$(stat -c '%u:%a' -- "$lock")" == "$owner:600" ]] || {
    demo_cron_fail 'root crontab installer lock must be a regular mode 0600 file owned by the installer'
    return 1
  }
  if ! exec 7>>"$lock"; then
    demo_cron_fail 'could not open the root crontab installer lock'
    return 1
  fi
  if ! flock -x 7; then
    exec 7>&-
    demo_cron_fail 'could not acquire the root crontab installer lock'
    return 1
  fi
}

demo_cron_shell_quote() {
  local value=$1
  value=${value//\'/\'\\\'\'}
  printf "'%s'" "$value"
}

demo_cron_install_entry_locked() {
  local tag=$1 schedule=$2 script=$3 log=$4 assignment runtime_env=''
  shift 4
  while (($#)); do
    assignment=$1
    [[ "$assignment" =~ ^[A-Za-z_][A-Za-z0-9_]*= ]] || {
      demo_cron_fail 'cron environment entries must be NAME=value assignments'
      return 1
    }
    [[ "$assignment" != *'%'* && "$assignment" != *$'\n'* && "$assignment" != *$'\r'* ]] || {
      demo_cron_fail 'cron environment entries cannot contain percent or line-break characters'
      return 1
    }
    runtime_env+=" $(demo_cron_shell_quote "$assignment")"
    shift
  done
  local marker="# teagram-demo:$tag"
  local job="cd $DEMO_CRON_REPO && env PATH=$DEMO_CRON_PATH$runtime_env $script >>$log 2>&1 $marker"
  local existing kept verified marker_count

  existing=$(demo_cron_read_current true) || return 1
  kept=$(printf '%s\n' "$existing" | grep -Fv -- "$marker") || true
  {
    [[ -z "$kept" ]] || printf '%s\n' "$kept"
    printf '%s %s\n' "$schedule" "$job"
  } | crontab - || { demo_cron_fail "could not write the root crontab for $tag"; return 1; }

  verified=$(demo_cron_read_current false) || return 1
  marker_count=$(printf '%s\n' "$verified" | grep -Fc -- "$marker") || marker_count=0
  [[ "$marker_count" == 1 ]] ||
    { demo_cron_fail "root crontab does not hold exactly one $tag entry"; return 1; }
}

demo_cron_install_entry() {
  local status
  demo_cron_lock_installers || return 1
  if demo_cron_install_entry_locked "$@"; then
    exec 7>&-
    return 0
  else
    status=$?
    exec 7>&-
    return "$status"
  fi
}
