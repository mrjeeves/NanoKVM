#!/bin/sh
# Keep the gadget's identity across updates and USB modes.
managed_kvm_serial() (
    # The USB data volume can be exFAT, read-only, or exported to the host.
    serial_file=/etc/nanokvm-usb-serial
    if [ ! -e "$serial_file" ]; then
        uuid=$(tr -d '-' </proc/sys/kernel/random/uuid) || exit 1
        candidate=CEC$(printf '%s' "$uuid" | tr 'a-f' 'A-F')
        printf '%s\n' "$candidate" | grep -Eq '^CEC[0-9A-F]{32}$' || exit 1
        umask 077
        tmp=$(mktemp "${serial_file}.XXXXXX") || exit 1
        trap 'rm -f "$tmp"' EXIT
        printf '%s\n' "$candidate" >"$tmp" || exit 1
        # Another gadget startup may have installed the serial first.
        ln "$tmp" "$serial_file" 2>/dev/null || [ -f "$serial_file" ] || exit 1
    fi
    serial=$(cat "$serial_file") || exit 1
    [ "${#serial}" -eq 35 ] || exit 1
    printf '%s\n' "$serial" | grep -Eq '^CEC[0-9A-F]{32}$' || exit 1
    printf '%s\n' "$serial"
)
