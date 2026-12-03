#!/usr/bin/env bash
# Builds a sandbox root filesystem that runs the fire2 agent: a copy of BASE (an
# ext4 image with systemd, like Firecracker's Ubuntu 24.04 image) with
#   /usr/local/bin/fire2-agent   the agent (cmd/agent), a static binary
#   fire2-agent.service          its systemd unit, enabled for multi-user.target
#   /home/user                   the directory the agent runs commands in by default
#
# It needs no root and mounts nothing: it edits the copy with debugfs, as root
# of the image. BASE is not touched.
#
# usage: install-agent.sh BASE_ROOTFS AGENT_BINARY OUTPUT_ROOTFS
#   make rootfs ROOTFS_BASE=/path/to/base.ext4
set -euo pipefail

if (($# != 3)); then
	echo "usage: $0 BASE_ROOTFS AGENT_BINARY OUTPUT_ROOTFS" >&2
	exit 2
fi
base=$1 agent=$2 out=$3
unit="$(dirname "$0")/fire2-agent.service"

for f in "$base" "$agent" "$unit"; do
	[[ -f $f ]] || { echo "install-agent: $f: no such file" >&2; exit 1; }
done
for tool in debugfs e2fsck cp cmp; do
	command -v "$tool" >/dev/null || { echo "install-agent: $tool not found (e2fsprogs)" >&2; exit 1; }
done
# The agent runs on the image's userland, not on this machine's: a binary linked
# against this machine's libc may not start there.
if ! file -L "$agent" | grep -q 'statically linked'; then
	echo "install-agent: $agent is not a static binary (build it with: make agent)" >&2
	exit 1
fi

tmp=$(mktemp "$out.XXXXXX")
trap 'rm -f "$tmp" "$tmp.cmds" "$tmp.log"' EXIT
cp --sparse=always "$base" "$tmp"

# debugfs does not stop at a failing command: the rm below fails when there is
# nothing to remove, which is fine, and the result is checked afterwards. Its
# mkdir is not harmless when the directory exists: it leaves an orphan inode
# behind, so it only runs for a directory that is missing.
{
	for dir in /etc/systemd/system/multi-user.target.wants /home/user; do
		debugfs -R "stat $dir" "$tmp" 2>/dev/null | grep -q 'Type: directory' || echo "mkdir $dir"
	done
	cat <<CMDS
rm /usr/local/bin/fire2-agent
write $agent /usr/local/bin/fire2-agent
set_inode_field /usr/local/bin/fire2-agent mode 0100755
set_inode_field /usr/local/bin/fire2-agent uid 0
set_inode_field /usr/local/bin/fire2-agent gid 0
rm /etc/systemd/system/fire2-agent.service
write $unit /etc/systemd/system/fire2-agent.service
set_inode_field /etc/systemd/system/fire2-agent.service mode 0100644
set_inode_field /etc/systemd/system/fire2-agent.service uid 0
set_inode_field /etc/systemd/system/fire2-agent.service gid 0
rm /etc/systemd/system/multi-user.target.wants/fire2-agent.service
symlink /etc/systemd/system/multi-user.target.wants/fire2-agent.service /etc/systemd/system/fire2-agent.service
set_inode_field /home/user mode 040755
set_inode_field /home/user uid 0
set_inode_field /home/user gid 0
CMDS
} >"$tmp.cmds"
debugfs -w -f "$tmp.cmds" "$tmp" >"$tmp.log" 2>&1 || { cat "$tmp.log" >&2; exit 1; }

fail() { echo "install-agent: $1" >&2; cat "$tmp.log" >&2; exit 1; }
debugfs -R "cat /usr/local/bin/fire2-agent" "$tmp" 2>/dev/null | cmp -s - "$agent" || fail "the agent in the image differs from $agent"
debugfs -R "cat /etc/systemd/system/fire2-agent.service" "$tmp" 2>/dev/null | cmp -s - "$unit" || fail "the unit in the image differs from $unit"
debugfs -R "stat /etc/systemd/system/multi-user.target.wants/fire2-agent.service" "$tmp" 2>/dev/null | grep -q 'Type: symlink' || fail "the unit is not enabled"
debugfs -R "stat /home/user" "$tmp" 2>/dev/null | grep -q 'Type: directory' || fail "/home/user is missing"
debugfs -R "stat /usr/local/bin/fire2-agent" "$tmp" 2>/dev/null | grep -q 'User:     0   Group:     0' || fail "the agent is not owned by root"

# A broken filesystem would only show up when a VM boots from it.
e2fsck -fn "$tmp" >"$tmp.log" 2>&1 || fail "e2fsck found errors in the new image"

chmod 0644 "$tmp"
mv -f "$tmp" "$out"
echo "$out: $base + $(basename "$agent")"
