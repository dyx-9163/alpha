#!/usr/bin/env bash
# Lab only. Run once as root on the BIOS-based openEuler oe03 guest.
set -euo pipefail
umask 077
[[ $(id -u) == 0 && $(hostname -s) == oe03 && $(systemd-detect-virt) == vmware ]]
grep -Fxq 'openEuler release 24.03 (LTS-SP3)' /etc/openEuler-release
[[ ! -d /sys/firmware/efi && -c /dev/tty0 && -c /dev/tty1 ]]
[[ $(readlink -f /etc/grub2.cfg) == /boot/grub2/grub.cfg ]]
defaults=/etc/default/grub
cfg=/boot/grub2/grub.cfg
[[ -f $defaults && ! -L $defaults && -f $cfg && ! -L $cfg ]]
if grep -q 'console=tty0' "$defaults" && ! grep -q 'console=ttyS0' "$cfg"; then
  grub2-script-check "$cfg"
  exit 0
fi
grep -qw 'console=ttyS0,115200n8' /proc/cmdline
grep -q '^0: uart:unknown ' /proc/tty/driver/serial
grep -q '^GRUB_CMDLINE_LINUX=.*console=ttyS0,115200n8' "$defaults"
grep -Fxq 'GRUB_TERMINAL="serial console"' "$defaults"
backup=$(mktemp -d /root/oe03-console.XXXXXXXX)
cp -a "$defaults" "$cfg" "$backup/"
echo "Original files saved in $backup"
restore() {
  cp -a "$backup/grub" "$defaults"
  cp -a "$backup/grub.cfg" "$cfg"
}
trap restore EXIT
trap 'exit 1' HUP INT TERM
sed -i -e '/^GRUB_CMDLINE_LINUX=/s/console=ttyS0,115200n8/console=tty0/' \
  -e 's/^GRUB_TERMINAL="serial console"$/GRUB_TERMINAL="console"/' \
  -e '/^GRUB_SERIAL_COMMAND=/d' "$defaults"
restorecon "$defaults"
grub2-mkconfig -o "$backup/new.cfg"
grub2-script-check "$backup/new.cfg"
# Only the console arguments may change on the existing kernel lines.
kernel_lines() {
  awk '$1 == "linux" || $1 == "linux16" { $1=$1; print }' "$1"
}
kernel_lines "$cfg" | sed 's/console=ttyS0,115200n8/console=tty0/g' > "$backup/expected"
kernel_lines "$backup/new.cfg" > "$backup/actual"
grep -q "vmlinuz-$(uname -r) .*console=tty0" "$backup/actual"
cmp "$backup/expected" "$backup/actual"
if grep -q 'console=ttyS0' "$backup/new.cfg"; then exit 1; fi
tmp=$(mktemp /boot/grub2/oe03.cfg.XXXXXXXX)
cp --preserve=mode,ownership,context "$cfg" "$tmp"
cat "$backup/new.cfg" > "$tmp"
mv -T "$tmp" "$cfg"
restorecon "$cfg"
grub2-script-check "$cfg"
trap - EXIT HUP INT TERM
echo 'Console set to tty0 for next boot'
