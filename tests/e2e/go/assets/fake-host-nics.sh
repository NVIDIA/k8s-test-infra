#!/usr/bin/env bash
# Copyright 2026 NVIDIA CORPORATION
# SPDX-License-Identifier: Apache-2.0
#
# Runs inside a Kind node container for the host-nics e2e scenario. It makes
# the node look as if it had ConnectX NICs of its own by laying a generated
# sysfs tree (internal/agent/hostnic/fakehost, synthetic IDs) over the node's
# /sys. Everything that reads the node's /sys through a hostPath sees them:
# the node agent, dranet and any pod that mounts the node's /sys. A pod's own
# /sys is a fresh sysfs instance and does not.
#
#   fake-host-nics.sh parent           print the directory below /sys/devices
#                                      that holds pci0000:00, empty when it is
#                                      at the top or the node has none
#   fake-host-nics.sh install <dir>    lay <dir>/src, the generated /sys, over
#                                      the node's
#   fake-host-nics.sh remove <dir>     undo install
#
# Each merged directory is a tmpfs, not an overlay: a Kind node's root is an
# overlay already, and another one here would leave the NRI plugin's own /sys
# overlays past the kernel's stacking depth. The tmpfs holds the fake entries
# and, for each of the node's own, a bind of it (directories and files) or a
# copy of its link, so the node's devices stay live. A link the kernel adds
# later, such as a new veth's, is not seen until the next install.
set -euo pipefail

mode=$1
rc_link=/sys/bus/pci/devices/0000:00:00.0

# root_complex prints the node's pci0000:00 directory, or nothing.
root_complex() {
  if [ -e "$rc_link" ]; then
    readlink -f "$rc_link/.."
  fi
}

case $mode in
parent)
  rc=$(root_complex)
  parent=${rc#/sys/devices/}
  parent=${parent%pci0000:00}
  echo "${parent%/}"
  ;;

install)
  dir=$2
  src=$dir/src

  # merge <real dir> <fake dir>: a tmpfs over real with real's entries
  # (links copied, everything else bound back) and fake's.
  merge() {
    local real=$1 fake=$2 stage e n
    stage=$(mktemp -d "$dir/stage.XXXX")
    mount -t tmpfs fake-host-nics "$stage"
    mount --make-private "$stage"
    for e in "$real"/*; do
      [ -e "$e" ] || [ -L "$e" ] || continue
      n=${e##*/}
      if [ -L "$e" ]; then cp -P "$e" "$stage/$n"
      elif [ -d "$e" ]; then mkdir "$stage/$n"
      else touch "$stage/$n"; fi
    done
    cp -a "$fake"/. "$stage"/
    for e in "$real"/*; do
      [ -e "$e" ] || [ -L "$e" ] || continue
      n=${e##*/}
      [ -L "$e" ] && continue
      [ -e "$fake/$n" ] && continue
      mount --rbind "$e" "$stage/$n"
    done
    # The stage stays mounted: detaching it would take the binds with it.
    mount --rbind "$stage" "$real"
    echo "$real" >> "$dir/merged"
  }

  : > "$dir/merged"
  merge /sys/bus/pci/devices "$src/bus/pci/devices"
  rc=$(root_complex)
  if [ -n "$rc" ]; then
    merge "$rc" "$src/devices/${rc#/sys/devices/}"
  else
    # No pci0000:00 on this node: the fake one is new.
    merge /sys/devices "$src/devices"
  fi
  merge /sys/class/net "$src/class/net"
  # infiniband and infiniband_verbs replace the node's own, if it has any.
  mkdir -p "$dir/classes"
  cp -a "$src/class/infiniband" "$src/class/infiniband_verbs" "$dir/classes/"
  merge /sys/class "$dir/classes"

  # The verbs device files, on the numbers the fake class says (no driver
  # behind them). Only files the node lacks are made, and recorded.
  mkdir -p /dev/infiniband
  : > "$dir/devfiles"
  for v in "$src"/class/infiniband_verbs/*; do
    name=${v##*/}
    [ -e "/dev/infiniband/$name" ] && continue
    IFS=: read -r major minor < "$v/dev"
    mknod "/dev/infiniband/$name" c "$major" "$minor"
    echo "/dev/infiniband/$name" >> "$dir/devfiles"
  done
  ;;

remove)
  dir=$2
  [ -d "$dir" ] || exit 0
  # Every unmount is tried; a fixture mount still there afterwards fails the
  # step, and the directory stays, since removing below a mount would
  # remove the node's own files.
  if [ -f "$dir/merged" ]; then
    tac "$dir/merged" | while read -r m; do umount -l "$m" || echo "umount $m failed" >&2; done
  fi
  awk '$1 == "fake-host-nics" {print $2}' /proc/mounts | sort -r | while read -r m; do umount -l "$m" || echo "umount $m failed" >&2; done
  left=$(awk '$1 == "fake-host-nics" {print $2}' /proc/mounts)
  if [ -n "$left" ]; then
    echo "fake-host-nics mounts left: $left" >&2
    exit 1
  fi
  if [ -f "$dir/devfiles" ]; then
    xargs -r rm -f < "$dir/devfiles"
  fi
  rm -rf --one-file-system "$dir"
  ;;

*)
  echo "usage: $0 parent | install <dir> | remove <dir>" >&2
  exit 2
  ;;
esac
