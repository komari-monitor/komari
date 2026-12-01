#!/usr/bin/env bash
# Exercise the URL and service failure paths without a network request or a systemd unit.
set -eu
source <(sed '/^# Main execution/,$d' install-komari.sh | tr -d '\r')
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
BINARY_PATH="$work/komari"
for name in progress_reset log_step is_installed check_systemd select_edition select_channel progress_add ui_msgbox log_error; do
    eval "$name() { :; }"
done
detect_arch() { echo amd64; }
systemctl() { [[ $1 != is-active ]]; }
get_download_url() { return 1; }
download_file() { touch "$work/downloaded"; echo new > "$BINARY_PATH"; }
echo old > "$BINARY_PATH"
if upgrade_komari || [[ -e "$work/downloaded" ]]; then exit 1; fi
get_download_url() { echo fixture; }
if upgrade_komari || [[ $(cat "$BINARY_PATH") != old ]]; then exit 1; fi
