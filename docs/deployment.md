# Deployment

This guide installs Fire on your own servers with the Ansible playbooks in this repository: one orchestrator, and one or more workers.

> [!NOTE]
> The playbooks were written for the maintainer's hosts. They work from your own settings, but expect to read them and adapt a few things.

- [1. What you need](#1-what-you-need)
- [2. Prepare the VM images](#2-prepare-the-vm-images)
- [3. Fill in your settings](#3-fill-in-your-settings)
- [4. Deploy](#4-deploy)
- [5. Check that it works](#5-check-that-it-works)
- [Operating Fire](#operating-fire)

## 1. What you need

| What | Requirements |
|---|---|
| Orchestrator host | x86_64 Linux with systemd and SSH access |
| Worker hosts | x86_64 Ubuntu or Debian, with systemd, `/dev/kvm`, cgroup v2 and SSH access. Dedicate them to Fire: the worker runs as root |
| PostgreSQL | A database the orchestrator can reach. The playbooks do not install it |
| Private network | A [Tailscale](https://tailscale.com) network. The playbooks install the client on every host |
| Your machine | Go 1.26+, `make`, Python 3 with `virtualenv`, and `e2fsprogs` and `file` to build the image |

To check a future worker:

```bash
ls -l /dev/kvm                    # must exist
stat -fc %T /sys/fs/cgroup        # must print cgroup2fs
```

Many cloud VMs have no `/dev/kvm`. Use bare metal, or a provider that offers nested virtualization.

## 2. Prepare the VM images

Every sandbox boots from two files:

- **a kernel**, `vmlinux`, that Firecracker can boot;
- **a root filesystem**, an ext4 image that contains Fire's agent.

Firecracker's [getting started guide](https://github.com/firecracker-microvm/firecracker/blob/main/docs/getting-started.md) shows how to get a kernel and an Ubuntu 24.04 image. Then add the agent to that image. This needs no root and mounts nothing:

```bash
make rootfs ROOTFS_BASE=~/ubuntu-24.04.ext4   # writes dist/rootfs.ext4
```

The script also removes the SSH host keys and root's `authorized_keys` from the image, because every VM would share them. It cannot recognise other secrets: **never put one in a base image**.

Upload `vmlinux` and `dist/rootfs.ext4` somewhere your workers can download them, and note their SHA-256 sums.

<details>
<summary>More about the root filesystem</summary>

The agent (`cmd/agent`) listens on vsock port 1024 inside the VM. Firecracker exposes that port to the worker as a socket. Without the agent, a sandbox runs but takes no command.

The same image supports both values of `FIRECRACKER_INIT`:

- `agent`, the default: the kernel starts the agent as process 1. It mounts `/proc`, `/sys`, `/dev` and the rest, runs itself as a child and reaps zombies. The first command can run about 0.45 s after Firecracker starts.
- `systemd`: the image boots normally and starts the agent as a service. The first command takes about 1.85 s. The units listed in `rootfs/masked-units` are masked to save time, each with its reason.

Build the image from this repository: an older agent cannot be process 1.

</details>

## 3. Fill in your settings

The repository contains the maintainer's hosts. Replace them with yours:

| File | What to change |
|---|---|
| `ansible/inventory/hosts.yml` | Address, user and SSH key of every host |
| `ansible/group_vars/workers.yml` | `orchestrator_grpc_addr`: the orchestrator's **Tailscale** IP, with port `7001` |
| `ansible/group_vars/all.yml` | `victorialogs_addr`: the same Tailscale IP. Logs are sent there |

Put the secrets in a `.env` file at the root of the repository. Git ignores it.

```bash
TAILSCALE_AUTHKEY=...          # reusable, pre-approved, not ephemeral
PROD_DATABASE_URL=...          # your PostgreSQL, as seen from the orchestrator
FIRECRACKER_KERNEL_URL=...     # where you uploaded vmlinux
FIRECRACKER_KERNEL_SHA256=...
FIRECRACKER_ROOTFS_URL=...     # where you uploaded rootfs.ext4
FIRECRACKER_ROOTFS_SHA256=...
```

An auth key comes from the [Tailscale console](https://login.tailscale.com/admin/settings/keys). You only know the orchestrator's Tailscale IP once it has joined: deploy it first, run `tailscale ip -4` on it, then fill in the two addresses. Until `victorialogs_addr` is right, its logs are not collected.

## 4. Deploy

```bash
make ansible-install       # Ansible, in a local .venv

make orchestrator-build    # builds dist/api
make orchestrator-deploy   # Tailscale, migrations, the API and log storage

make ansible-build         # builds dist/worker and dist/fire2-shim
make ansible-deploy        # Tailscale, Firecracker, images, disk pool, worker
```

Always run the build before the deploy: Ansible copies what is in `dist/`.

The API listens on port `8081`, in plain HTTP. To use it from outside your private network, put a reverse proxy with TLS in front of it. Anyone who can reach the API can create an account, so restrict access there too.

## 5. Check that it works

Replace the address with your orchestrator's:

```bash
export FIRE=http://100.64.0.1:8081

curl -s "$FIRE/health"     # ok

TOKEN=$(curl -s "$FIRE/api/auth/signup" \
  -d '{"email": "you@example.com", "password": "change-me-please"}' | jq -r .token)

ID=$(curl -s "$FIRE/api/sandboxes" -H "Authorization: Bearer $TOKEN" \
  -d '{"runtime": "python"}' | jq -r .id)

curl -s "$FIRE/api/sandboxes/$ID/exec" -H "Authorization: Bearer $TOKEN" \
  -d '{"command": ["uname", "-a"]}'

curl -s -X DELETE "$FIRE/api/sandboxes/$ID" -H "Authorization: Bearer $TOKEN"
```

If something fails:

| Symptom | Look at |
|---|---|
| `no workers available` | `journalctl -u fire2-worker` on the worker. The worker refuses to start when the jailer's settings are unusable, and says why |
| `no worker capacity available` | Every worker is full. See [how many sandboxes fit on a host](configuration.md#worker) |
| The sandbox runs but commands answer `503` for more than a few seconds | The root filesystem has no agent, or an old one. Build it again with `make rootfs` |
| A VM does not boot | Set `FIRECRACKER_KERNEL_LOG=verbose` and read `firecracker.log` in the sandbox's directory |

To test a worker's images without the orchestrator, `make firecracker-smoke FC_HOST=<ip> FC_USER=<user> FC_SSH_KEY=<key> FC_IMAGE_DIR=/opt/fire2/firecracker/images` boots one VM there and runs a command in it.

## Operating Fire

- **Upgrading.** Build and deploy again. Restarting a worker does not stop its sandboxes: each VM has its own watcher process, and the new worker takes them back. The orchestrator's playbook applies database migrations first.
- **Stopping every VM on a host.** `systemctl stop fire2-worker` leaves them running on purpose. Then run `/opt/fire2/worker -reap-all` as root, with the worker's environment (`/opt/fire2/worker.env`), or reboot.
- **A worker that exits with status 78.** The orchestrator refused its heartbeats for 10 minutes, usually because their versions differ. Upgrade the older side, then run `systemctl reset-failed fire2-worker && systemctl start fire2-worker`.
- **Logs.** Every program writes JSON to the systemd journal. Vector sends it to VictoriaLogs on the orchestrator. The console of the sandboxes is never sent, because it can contain your users' data.
