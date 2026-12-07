#!/usr/bin/env bash
set -Eeuo pipefail
umask 077

readonly EGRESS_SOURCE_CIDR=198.18.132.0/29
readonly BACKEND_SOURCE_CIDR=198.18.130.253/32
readonly RULE_SCRIPT=/usr/local/sbin/teagram-demo-egress-input-firewall
readonly UNIT_FILE=/etc/systemd/system/teagram-demo-egress-input-firewall.service
readonly RULE_BODY='#!/usr/bin/env bash
set -Eeuo pipefail
for source in 198.18.132.0/29 198.18.130.253/32; do
  while /usr/sbin/iptables -w 10 -D INPUT -s "$source" -j DROP 2>/dev/null; do :; done
done
/usr/sbin/iptables -w 10 -I INPUT 1 -s 198.18.132.0/29 -j DROP
/usr/sbin/iptables -w 10 -I INPUT 1 -s 198.18.130.253/32 -j DROP'
readonly UNIT_BODY='[Unit]
Description=Block demo server bridge access to the host
Wants=network-pre.target
After=network-pre.target
Before=docker.service

[Service]
Type=oneshot
ExecStart=/usr/local/sbin/teagram-demo-egress-input-firewall
RemainAfterExit=yes

[Install]
WantedBy=multi-user.target'

fail() {
  printf 'demo egress firewall: %s\n' "$1" >&2
  exit 1
}

check() {
  local rules rule_count expected_rule first_rules
  local -a expected_rules=(
    "-A INPUT -s $BACKEND_SOURCE_CIDR -j DROP"
    "-A INPUT -s $EGRESS_SOURCE_CIDR -j DROP"
  )
  [[ -f "$RULE_SCRIPT" && ! -L "$RULE_SCRIPT" ]] || fail 'persistent firewall rule script is missing or unsafe'
  [[ "$(stat -c '%u:%a' "$RULE_SCRIPT")" == '0:700' ]] || fail 'firewall rule script must be root-owned mode 0700'
  [[ "$(cat "$RULE_SCRIPT")" == "$RULE_BODY" ]] || fail 'persistent firewall rule script differs from the reviewed policy'
  [[ -f "$UNIT_FILE" && ! -L "$UNIT_FILE" ]] || fail 'systemd firewall unit is missing or unsafe'
  [[ "$(stat -c '%u:%a' "$UNIT_FILE")" == '0:644' ]] || fail 'systemd firewall unit must be root-owned mode 0644'
  [[ "$(cat "$UNIT_FILE")" == "$UNIT_BODY" ]] || fail 'systemd firewall unit differs from the reviewed policy'
  systemctl is-enabled --quiet teagram-demo-egress-input-firewall.service || fail 'firewall unit is not enabled'
  systemctl is-active --quiet teagram-demo-egress-input-firewall.service || fail 'firewall unit is not active'
  rules=$(/usr/sbin/iptables -w 10 -S INPUT) || fail 'host INPUT rules could not be inspected'
  for expected_rule in "${expected_rules[@]}"; do
    rule_count=$(awk -v expected="$expected_rule" '$0 == expected { count++ } END { print count + 0 }' <<< "$rules")
    [[ "$rule_count" == 1 ]] || fail 'host INPUT drop rule is missing or duplicated'
  done
  first_rules=$(awk '$1 == "-A" { print; count++; if (count == 2) exit }' <<< "$rules")
  [[ "$first_rules" == "${expected_rules[0]}"$'\n'"${expected_rules[1]}" ]] ||
    fail 'host INPUT drop rules are not first'
}

[[ "$EUID" -eq 0 ]] || fail 'operation must run as root'
[[ "$#" -eq 1 ]] || fail 'usage: install-demo-egress-input-firewall.sh <check|apply>'
case "$1" in
  check)
    check
    printf 'demo egress firewall=verified backend=%s egress=%s hook=INPUT action=DROP persistent=true\n' \
      "$BACKEND_SOURCE_CIDR" "$EGRESS_SOURCE_CIDR"
    ;;
  apply)
    command -v systemctl >/dev/null 2>&1 || fail 'systemd is required to persist the host firewall rule'
    [[ -x /usr/sbin/iptables ]] || fail 'iptables is required to install the host firewall rule'
    [[ ! -L /usr/local/sbin && -d /usr/local/sbin ]] || fail '/usr/local/sbin is unavailable or unsafe'
    [[ ! -L /etc/systemd/system && -d /etc/systemd/system ]] || fail 'systemd unit directory is unavailable or unsafe'
    [[ ! -L "$RULE_SCRIPT" && ! -L "$UNIT_FILE" ]] || fail 'existing firewall policy path is a symlink'
    RULE_TMP=
    UNIT_TMP=
    RULE_TMP=$(mktemp /usr/local/sbin/.teagram-demo-egress-input-firewall.XXXXXXXX)
    trap 'rm -f -- "${RULE_TMP:-}" "${UNIT_TMP:-}"' EXIT
    UNIT_TMP=$(mktemp /etc/systemd/system/.teagram-demo-egress-input-firewall.XXXXXXXX)
    printf '%s\n' "$RULE_BODY" > "$RULE_TMP"
    chown root:root "$RULE_TMP"
    chmod 0700 "$RULE_TMP"
    printf '%s\n' "$UNIT_BODY" > "$UNIT_TMP"
    chown root:root "$UNIT_TMP"
    chmod 0644 "$UNIT_TMP"
    mv -f -- "$RULE_TMP" "$RULE_SCRIPT"
    RULE_TMP=
    mv -f -- "$UNIT_TMP" "$UNIT_FILE"
    UNIT_TMP=
    "$RULE_SCRIPT"
    systemctl daemon-reload
    systemctl enable --now teagram-demo-egress-input-firewall.service
    check
    printf 'demo egress firewall=installed backend=%s egress=%s hook=INPUT action=DROP persistent=true\n' \
      "$BACKEND_SOURCE_CIDR" "$EGRESS_SOURCE_CIDR"
    ;;
  *) fail 'mode must be check or apply' ;;
esac
