#!/bin/bash
# Copyright 2026 YugabyteDB, Inc.
# SPDX-License-Identifier: MPL-2.0
#
# GCP startup script: creates the YBA installer's SSH user, then mounts the
# persistent data disk at /opt/yugabyte/data. The data disk is the only state
# that survives OS upgrades; the yba-ctl binary, its config, and the YBA
# software all live on the boot disk and are recreated by the yba_installer
# provider after each VM replacement.
#
# On first boot the disk is formatted as XFS and mounted into a freshly
# created empty /opt/yugabyte/data. On subsequent boots the mountpoint
# guard exits early. fstab persists the mount across reboots.

set -euxo pipefail

# WORKAROUND: YBA's embedded postgres won't start on this AlmaLinux image under
# SELinux enforcing — its data dir lands in unlabeled_t and the daemon is
# denied. Drop SELinux to permissive so the install proceeds. setenforce takes
# effect immediately (no reboot); the config edit persists it across reboots.
# Runs ahead of the mount logic so it still applies on the already-mounted
# early-exit path. Guarded to no-op on images without SELinux (e.g. Ubuntu).
# Remove once the base image ships a working YBA SELinux policy.
if command -v setenforce >/dev/null 2>&1; then
  setenforce 0 || true
fi
if [ -f /etc/selinux/config ]; then
  sed -i 's/^SELINUX=enforcing/SELINUX=permissive/' /etc/selinux/config
fi

# YBA 2025.2.x requires Python 3.10-3.12; AlmaLinux 9 ships 3.9 by default, so
# yba-ctl's python preflight check fails. Install 3.11 from the base repos.
# Guarded so this no-ops on images without dnf (e.g. Ubuntu).
if command -v dnf >/dev/null 2>&1; then
  dnf install -y python3.11 || true
fi

# The account the YBA installer logs in as. The VM runs OS Login, under which
# sshd ignores the ssh-keys metadata and the guest agent
# creates no user from it. sshd still reads a local authorized_keys, so this
# step creates the user named in the yba-ssh-user attribute, installs the key
# from yba-ssh-public-key as its only key and gives it passwordless sudo. A VM
# without both attributes skips it. Ahead of the mount logic, which exits
# early once the disk is mounted.
metadata_attribute() {
  curl -sSf --connect-timeout 10 --retry 3 --retry-delay 2 --retry-connrefused \
    -H 'Metadata-Flavor: Google' \
    "http://metadata.google.internal/computeMetadata/v1/instance/attributes/$1" || true
}
SSH_USER="$(metadata_attribute yba-ssh-user)"
SSH_PUBLIC_KEY="$(metadata_attribute yba-ssh-public-key)"
if [ -n "$SSH_USER" ] && [ -n "$SSH_PUBLIC_KEY" ]; then
  if id -u "$SSH_USER" >/dev/null 2>&1; then
    echo "User $SSH_USER already exists"
  else
    echo "Creating user $SSH_USER"
    useradd --create-home --shell /bin/bash "$SSH_USER"
  fi
  SSH_HOME="$(getent passwd "$SSH_USER" | cut -d: -f6)"
  SSH_GROUP="$(id -gn "$SSH_USER")"
  install -d -m 700 -o "$SSH_USER" -g "$SSH_GROUP" "$SSH_HOME/.ssh"
  # Overwritten, so an image that carries a key from its own build cannot open
  # the account. With OS Login on, the guest agent no longer prunes such keys.
  echo "Authorizing the provisioning key for $SSH_USER, and no other"
  echo "$SSH_PUBLIC_KEY" >"$SSH_HOME/.ssh/authorized_keys"
  chown "$SSH_USER:$SSH_GROUP" "$SSH_HOME/.ssh/authorized_keys"
  chmod 600 "$SSH_HOME/.ssh/authorized_keys"
  # The guest agent used to grant sudo through its google-sudoers group. The
  # file name has no dot because sudo skips any name containing one.
  echo "$SSH_USER ALL=(ALL) NOPASSWD:ALL" >/etc/sudoers.d/90-yba-installer
  chmod 440 /etc/sudoers.d/90-yba-installer
  # Files root creates under a home directory lack the label sshd needs.
  if command -v restorecon >/dev/null 2>&1; then
    restorecon -R "$SSH_HOME/.ssh"
  fi
else
  echo "No yba-ssh-user or yba-ssh-public-key attribute, skipping the SSH user"
fi

DEVICE="/dev/disk/by-id/google-$(hostname -s)"
MOUNT="/opt/yugabyte/data"

echo "Starting data disk mount: DEVICE=$DEVICE MOUNT=$MOUNT"

if mountpoint -q "$MOUNT"; then
  echo "$MOUNT is already mounted, nothing to do"
  exit 0
fi

if [ ! -b "$DEVICE" ]; then
  echo "ERROR: Cannot find data disk at $DEVICE" >&2
  exit 1
fi

if blkid "$DEVICE"; then
  echo "Disk already formatted: $(blkid "$DEVICE")"
else
  echo "Formatting new disk $DEVICE with xfs"
  mkfs.xfs -L yba-data "$DEVICE"
fi

echo "Mounting $DEVICE to $MOUNT"
mkdir -p /opt/yugabyte
mkdir -p "$MOUNT"
mount -o defaults,nofail "$DEVICE" "$MOUNT"

if ! grep -q "$DEVICE" /etc/fstab; then
  echo "Adding $DEVICE to /etc/fstab"
  echo "$DEVICE $MOUNT xfs defaults,nofail 0 2" >> /etc/fstab
fi

echo "Data disk mount completed successfully"
