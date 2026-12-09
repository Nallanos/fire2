#!/usr/bin/env bash
# Builds a sandbox root filesystem that runs the fire2 agent: a copy of BASE (an
# ext4 image with systemd, like Firecracker's Ubuntu 24.04 image) with
#   /usr/local/bin/fire2-agent   the agent (cmd/agent), a static binary
#   fire2-agent.service          its systemd unit, started as soon as the file systems
#                                are mounted (enabled for sysinit.target)
#   /home/user                   the directory the agent runs commands in by default
#   the units of rootfs/masked-units masked, and multi-user.target as the default
#   target: what a sandbox does not need, and that the agent would wait for or
#   the boot would spend time on
#
# and without what must not be shared by every VM, or leave the machine that
# built the base image: its SSH host keys (a VM would impersonate all the others)
# and root's authorized_keys (the builder's key).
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
masked_list="$(dirname "$0")/masked-units"

for f in "$base" "$agent" "$unit" "$masked_list"; do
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

# Units to mask, from masked-units: "UNIT justification", blank lines and # lines
# ignored. A unit without a justification is refused.
masked=()
while read -r name why; do
	[[ -z $name || $name == \#* ]] && continue
	[[ -n $why ]] || { echo "install-agent: $masked_list: $name has no justification" >&2; exit 1; }
	[[ $name =~ ^[A-Za-z0-9@._:-]+$ ]] || { echo "install-agent: $masked_list: bad unit name $name" >&2; exit 1; }
	masked+=("$name")
done <"$masked_list"
((${#masked[@]} > 0)) || { echo "install-agent: $masked_list lists no unit" >&2; exit 1; }
default_target=/usr/lib/systemd/system/multi-user.target

# Per-image secrets of the base: removed, never regenerated here (an image holding
# keys is an image every VM shares them from).
secrets=(
	/etc/ssh/ssh_host_ecdsa_key /etc/ssh/ssh_host_ecdsa_key.pub
	/etc/ssh/ssh_host_ed25519_key /etc/ssh/ssh_host_ed25519_key.pub
	/etc/ssh/ssh_host_rsa_key /etc/ssh/ssh_host_rsa_key.pub
	/root/.ssh/authorized_keys
)

tmp=$(mktemp "$out.XXXXXX")
trap 'rm -f "$tmp" "$tmp.cmds" "$tmp.log"' EXIT
cp --sparse=always "$base" "$tmp"

# debugfs does not stop at a failing command: the rm below fails when there is
# nothing to remove, which is fine, and the result is checked afterwards. Its
# mkdir is not harmless when the directory exists: it leaves an orphan inode
# behind, so it only runs for a directory that is missing.
{
	for dir in /etc/systemd/system/sysinit.target.wants /home/user; do
		debugfs -R "stat $dir" "$tmp" 2>/dev/null | grep -q 'Type: directory' || echo "mkdir $dir"
	done
	# rm frees a file's blocks without erasing them: zero the first block first (all
	# of these files fit in one), or the image would still hold the secret.
	for f in "${secrets[@]}"; do
		echo "zap_block -f $f 0"
		echo "rm $f"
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
rm /etc/systemd/system/sysinit.target.wants/fire2-agent.service
symlink /etc/systemd/system/sysinit.target.wants/fire2-agent.service /etc/systemd/system/fire2-agent.service
rm /etc/systemd/system/default.target
symlink /etc/systemd/system/default.target $default_target
CMDS
	# A mask is a symlink to /dev/null that takes precedence over the unit in /usr/lib.
	for name in "${masked[@]}"; do
		echo "rm /etc/systemd/system/$name"
		echo "symlink /etc/systemd/system/$name /dev/null"
	done
	cat <<CMDS
set_inode_field /home/user mode 040755
set_inode_field /home/user uid 0
set_inode_field /home/user gid 0
CMDS
} >"$tmp.cmds"
debugfs -w -f "$tmp.cmds" "$tmp" >"$tmp.log" 2>&1 || { cat "$tmp.log" >&2; exit 1; }

fail() { echo "install-agent: $1" >&2; cat "$tmp.log" >&2; exit 1; }
debugfs -R "cat /usr/local/bin/fire2-agent" "$tmp" 2>/dev/null | cmp -s - "$agent" || fail "the agent in the image differs from $agent"
debugfs -R "cat /etc/systemd/system/fire2-agent.service" "$tmp" 2>/dev/null | cmp -s - "$unit" || fail "the unit in the image differs from $unit"
debugfs -R "stat /etc/systemd/system/sysinit.target.wants/fire2-agent.service" "$tmp" 2>/dev/null | grep -q 'Type: symlink' || fail "the unit is not enabled for sysinit.target"
! debugfs -R "stat /etc/systemd/system/multi-user.target.wants/fire2-agent.service" "$tmp" 2>/dev/null | grep -q 'Type:' || fail "the unit is still enabled for multi-user.target"
# Where a (short) symlink points, as debugfs prints it.
link_dest() { debugfs -R "stat $1" "$tmp" 2>/dev/null | sed -n 's/^Fast link dest: "\(.*\)"$/\1/p'; }
[[ $(link_dest /etc/systemd/system/default.target) == "$default_target" ]] || fail "the default target is not $default_target"
for name in "${masked[@]}"; do
	[[ $(link_dest "/etc/systemd/system/$name") == /dev/null ]] || fail "$name is not masked"
done
debugfs -R "stat /home/user" "$tmp" 2>/dev/null | grep -q 'Type: directory' || fail "/home/user is missing"
debugfs -R "stat /usr/local/bin/fire2-agent" "$tmp" 2>/dev/null | grep -q 'User:     0   Group:     0' || fail "the agent is not owned by root"
for f in "${secrets[@]}"; do
	# debugfs answers "File not found" with a success status: look for an inode.
	! debugfs -R "stat $f" "$tmp" 2>/dev/null | grep -q 'Type:' || fail "$f is still in the image"
	# Gone from the filesystem is not gone from the image: look for what the base
	# held, in the blocks too. (Its longest line; a base without the file has none.)
	secret=$(debugfs -R "cat $f" "$base" 2>/dev/null | awk 'length($0) > length(m) { m = $0 } END { print m }')
	[[ -z $secret ]] || ! grep -a -q -F -- "$secret" "$tmp" || fail "the content of $f is still in the image's blocks"
done

# A broken filesystem would only show up when a VM boots from it.
e2fsck -fn "$tmp" >"$tmp.log" 2>&1 || fail "e2fsck found errors in the new image"

chmod 0644 "$tmp"
mv -f "$tmp" "$out"
echo "$out: $base + $(basename "$agent")"
