#!/usr/bin/env bash
# A throwaway virtual machine for hive's end-to-end tests: plain QEMU, a fresh
# Debian 13 each time, no VM manager.
#
#     test/vm/vm.sh base       build the base image, once (a few minutes)
#     test/vm/vm.sh start      start a clean machine from it (seconds)
#     test/vm/vm.sh reboot     restart the guest and confirm a new boot
#     test/vm/vm.sh ssh [command...]    a root shell, or one command, in it
#     test/vm/vm.sh push <file> <path in the machine>
#     test/vm/vm.sh stop       stop the machine and throw its disk away
#     test/vm/vm.sh status
#     test/vm/vm.sh registry   the registry program for a test machine: its path here
#
# The tests (vm_test.go) call these; they are also for exploring by hand.
#
# What is kept, all of it under ~/.cache/hive-vm (HIVE_VM_CACHE):
#   images/   the official Debian cloud image, downloaded once and checked,
#             and the registry program of the chain that updates from a
#             registry, the same way
#   base.qcow2    that image with the packages a hive machine needs
#   key/      an SSH key pair made for this harness, used for nothing else
#   run/      the machine that runs now: its disk (the differences from
#             base.qcow2 only), QEMU's process ID, the SSH port, the console
#
# Several machines can run at once, each under a name: HIVE_VM_NAME=two
# test/vm/vm.sh start, and the same name for ssh, push and stop. Its folder
# is run-two/. Each test of each run names its own machine, so the tests of
# a run do not stop each other, nor two runs. Without a name there is one
# machine, in run/.
#
# The machine has the time of the computer that runs it. HIVE_VM_CLOCK=<seconds
# since 1970> starts it with another: its hardware clock begins there, and
# its system takes the time from that clock at every boot. The tests use it
# (vm_test.go, start, says for what).
#
# Nothing runs between tests. "start" first stops and removes whatever an
# earlier run of the same name left behind, a crashed one included, and
# removes the folder of any other machine that no longer runs.
#
# The machine is on QEMU's user-mode network: no bridge, no tap device, no
# firewall rule on the computer that runs it. SSH is forwarded from one port
# of 127.0.0.1, taken free between 3000 and 9999.
#
# Know this: from inside the machine, the gateway address is this computer's
# own loopback (that is how QEMU's user-mode network works). The tests need
# the internet to pull images, so this cannot be switched off. Run only what
# you would run on this computer.

set -eu

CACHE=${HIVE_VM_CACHE:-$HOME/.cache/hive-vm}
IMAGES=$CACHE/images
BASE=$CACHE/base.qcow2
KEY=$CACHE/key/id_ed25519
NAME=${HIVE_VM_NAME:-}
if [[ -n $NAME && ! $NAME =~ ^[a-z0-9][a-z0-9-]*$ ]]; then
	echo 'vm.sh: HIVE_VM_NAME takes small letters, digits and "-".' >&2
	exit 1
fi
RUN=$CACHE/run${NAME:+-$NAME}

# The Debian 13 cloud image, one dated build, with the checksum that Debian
# publishes next to it (SHA512SUMS). To move to a newer build, change both.
DEBIAN_BUILD=20261209-2687
DEBIAN_IMAGE=debian-13-generic-amd64-$DEBIAN_BUILD.qcow2
DEBIAN_URL=https://cloud.debian.org/images/cloud/trixie/$DEBIAN_BUILD/$DEBIAN_IMAGE
DEBIAN_SHA512=57c43b80ddfa1d097bbc97d4cade1b13e6804bbd292e529354a5abe492e43a4f9b215f38ec6229cd517621caa2970fba7905a3df5b7869de26faa42e5ad77795

# The web proxy comes from Caddy's own package repository, not from Debian,
# whose package is an older line. One version, so that every run tests the
# same Caddy; to move to a newer one, change it here.
CADDY_VERSION=2.11.9
CADDY_REPO=https://dl.cloudsmith.io/public/caddy/stable

# The registry that one chain of the tests runs in its machine
# (registry_test.go): the program of the distribution project, one release,
# with the checksum that the project publishes next to its archive. It is
# downloaded once, kept in images/ and sent to the machine by the test, so a
# run needs the internet for it the first time only.
REGISTRY_VERSION=2.8.3
REGISTRY_ARCHIVE=registry_${REGISTRY_VERSION}_linux_amd64.tar.gz
REGISTRY_URL=https://github.com/distribution/distribution/releases/download/v$REGISTRY_VERSION/$REGISTRY_ARCHIVE
REGISTRY_SHA256=b1f750ecbe09f38e2143e22c61a25e3da2afe1510d9522859230b480e642ceff

# The machine is kept small: the computer that runs it has other work.
CPUS=${HIVE_VM_CPUS:-2}
MEMORY_MB=${HIVE_VM_MEMORY_MB:-2048}
DISK=8G

here=$(dirname "$(readlink -f "${BASH_SOURCE[0]}")")
repo=$(dirname "$(dirname "$here")")

die() {
	printf '%s\n' "$@" >&2
	exit 1
}

# /dev/kvm belongs to the group kvm. A user added to it is in it from the
# next login on; until then "sg" gives this one script the group.
if [[ ! -w /dev/kvm ]]; then
	if [[ -z ${HIVE_VM_SG:-} ]] && id -nG "$(id -un)" | grep -qw kvm; then
		export HIVE_VM_SG=1
		exec sg kvm -c "$(printf '%q ' "$0" "$@")"
	fi
	die '/dev/kvm cannot be opened. Add yourself to the group kvm: sudo usermod --append --groups kvm "$USER"'
fi
for tool in qemu-system-x86_64 qemu-img ssh ssh-keygen curl sha512sum sha256sum tar; do
	command -v "$tool" >/dev/null || die "$tool is missing. Install: sudo apt-get install --no-install-recommends qemu-system-x86 qemu-utils"
done

# The machine's network is the one QEMU's user-mode network has when nothing
# is said, written out because the tests name its addresses: the gateway is
# .2, QEMU's own DNS forwarder .3, and the machine itself .15 of 10.0.2.0/24.
# The forwarder is the machine's only resolver. All three are private
# addresses, which the zones' firewall table refuses: "hive setup" takes the
# resolver from /etc/resolv.conf as the setting "dns", and that alone lets
# zones ask it, on port 53.
net=10.0.2
GATEWAY=$net.2
resolver=$net.3
ADDRESS=$net.15
# A private IPv6 network too, so that the IPv6 rules have something to refuse.
NET6=fd00:68:69:76::

# One connection per machine, which every command of this script then goes
# through (ControlMaster): a command costs 20 ms that way, and 130 ms with a
# connection of its own, and a chain of the tests has hundreds. The
# connection ends with the machine, or five minutes after its last command.
ssh_options=(-i "$KEY" -o IdentitiesOnly=yes -o IdentityAgent=none -o BatchMode=yes
	-o UserKnownHostsFile="$CACHE/known_hosts" -o StrictHostKeyChecking=accept-new
	-o ConnectTimeout=5 -o LogLevel=ERROR -F none
	-o ServerAliveInterval=4 -o ServerAliveCountMax=4
	-o ControlMaster=auto -o ControlPath="$RUN/ssh" -o ControlPersist=300)

port() {
	[[ -f $RUN/port ]] || die 'No machine is running. Start one: test/vm/vm.sh start'
	cat "$RUN/port"
}

in_vm() {
	ssh "${ssh_options[@]}" -p "$(port)" root@127.0.0.1 "$@"
}

# Ends the connection that the commands share, if there is one: before the
# machine is stopped, and after a reboot, when what is left of it leads to a
# machine that is gone.
hang_up() {
	[[ -S $RUN/ssh ]] || return 0
	ssh "${ssh_options[@]}" -p "$(cat "$RUN/port" 2>/dev/null || echo 0)" -O exit root@127.0.0.1 2>/dev/null || true
	rm -f "$RUN/ssh"
}

# The first port between 3000 and 9999 on which nothing listens.
free_port() {
	local candidate
	for candidate in $(seq 7822 9999) $(seq 3000 7821); do
		if ! ss -Htln "sport = :$candidate" | grep -q .; then
			echo "$candidate"
			return
		fi
	done
	die 'No port is free between 3000 and 9999.'
}

# A zombie still has a /proc entry but no command line. Match the complete
# pidfile argument from boot, including when a pid has been reused.
same_vm() {
	[[ $1 =~ ^[0-9]+$ ]] && grep -qsFxz -- "$RUN/qemu.pid" "/proc/$1/cmdline"
}

# Stops the machine of an earlier run, if one is left, and removes its disk.
# Only a QEMU that was started from this cache folder is ever stopped.
stop() {
	local pid
	hang_up
	if [[ -f $RUN/qemu.pid ]]; then
		pid=$(cat "$RUN/qemu.pid")
		if same_vm "$pid"; then
			kill "$pid" 2>/dev/null || true
			for _ in $(seq 50); do
				same_vm "$pid" || break
				sleep 0.1
			done
			if same_vm "$pid" && ! kill -KILL "$pid" 2>/dev/null && same_vm "$pid"; then
				die "Could not stop QEMU (pid $pid)."
			fi
		fi
	fi
	# A QEMU whose pid file was lost.
	pkill -f -- "-pidfile $RUN/qemu.pid" 2>/dev/null || true
	rm -rf "$RUN"
}

# boot <disk> [extra QEMU arguments...]
boot() {
	local disk=$1 ssh_port
	shift
	ssh_port=$(free_port)
	echo "$ssh_port" >"$RUN/port"
	qemu-system-x86_64 \
		-name hive-vm -machine q35,accel=kvm -cpu host -smp "$CPUS" -m "$MEMORY_MB" \
		-display none -monitor none -serial "file:$RUN/console.log" \
		-drive "file=$disk,if=virtio,format=qcow2,discard=unmap" \
		-netdev "user,id=net0,net=$net.0/24,host=$GATEWAY,dns=$resolver,dhcpstart=$ADDRESS,ipv6-net=$NET6/64,hostfwd=tcp:127.0.0.1:$ssh_port-:22" \
		-device virtio-net-pci,netdev=net0 \
		-device virtio-rng-pci \
		${HIVE_VM_CLOCK:+-rtc "base=$(date -u -d "@$HIVE_VM_CLOCK" +%Y-%m-%dT%H:%M:%S)"} \
		-pidfile "$RUN/qemu.pid" -daemonize "$@" 9>&-
}

# One start at a time: two would build the base image together, or take the
# same free port. The lock is held until QEMU runs, not while it boots.
lock() {
	mkdir -p "$CACHE"
	exec 9>"$CACHE/lock"
	flock 9
}

unlock() {
	exec 9>&-
}

# Removes the folder of every machine that no longer runs.
sweep() {
	local folder
	for folder in "$CACHE"/run "$CACHE"/run-*; do
		[[ -d $folder && $folder != "$RUN" ]] || continue
		[[ -d /proc/$(cat "$folder/qemu.pid" 2>/dev/null || echo x) ]] || rm -rf "$folder"
	done
}

wait_for_ssh() {
	local tries=${1:-120} before=${2:-} boot
	for _ in $(seq "$tries"); do
		if boot=$(in_vm 'cat /proc/sys/kernel/random/boot_id' 2>/dev/null) && [[ -n $boot && $boot != "$before" ]]; then
			if [[ -n $before ]]; then
				echo "rebooted $before -> $boot"
			fi
			return 0
		fi
		[[ -d /proc/$(cat "$RUN/qemu.pid" 2>/dev/null || echo x) ]] || die "QEMU stopped. Its console: $RUN/console.log"
		sleep 1
	done
	die "No new boot answered on SSH. Its console: $RUN/console.log"
}

make_key() {
	[[ -f $KEY ]] && return
	mkdir -p "$(dirname "$KEY")"
	chmod 700 "$(dirname "$KEY")"
	ssh-keygen -q -t ed25519 -N '' -C hive-vm -f "$KEY"
}

download() {
	local file=$IMAGES/$DEBIAN_IMAGE
	if [[ ! -f $file ]]; then
		mkdir -p "$IMAGES"
		echo "Downloading $DEBIAN_URL"
		curl -fsSL -o "$file.part" "$DEBIAN_URL" || die 'The download failed.'
		mv "$file.part" "$file"
	fi
	echo "$DEBIAN_SHA512  $file" | sha512sum --check --quiet ||
		die "$file does not have the checksum written in this script. Delete it and try again."
}

# Prints the path of the registry program, which is downloaded and checked
# when it is not there yet.
registry() {
	local program=$IMAGES/registry-$REGISTRY_VERSION archive=$IMAGES/$REGISTRY_ARCHIVE
	if [[ ! -x $program ]]; then
		mkdir -p "$IMAGES"
		echo "Downloading $REGISTRY_URL" >&2
		curl -fsSL -o "$archive.part" "$REGISTRY_URL" || die 'The download failed.'
		echo "$REGISTRY_SHA256  $archive.part" | sha256sum --check --quiet ||
			die "$archive.part does not have the checksum written in this script."
		tar -xzf "$archive.part" -C "$IMAGES" --transform "s/^registry\$/registry-$REGISTRY_VERSION.part/" registry
		chmod 755 "$program.part"
		mv "$program.part" "$program"
		rm -f "$archive.part"
	fi
	echo "$program"
}

# What makes a Debian a hive machine, and what the tests need on top. A
# change to this text builds the base image again.
provision() {
	cat <<PROVISION
set -eu
export DEBIAN_FRONTEND=noninteractive
apt-get update -q
# The packages hive names when one is missing (internal/execute).
apt-get install -y -q --no-install-recommends \\
	podman uidmap passt crun aardvark-dns catatonit dbus-user-session nftables
# The web proxy, from Caddy's own repository.
apt-get install -y -q --no-install-recommends ca-certificates curl
curl -fsSL -o /usr/share/keyrings/caddy-stable-archive-keyring.asc $CADDY_REPO/gpg.key
echo 'deb [signed-by=/usr/share/keyrings/caddy-stable-archive-keyring.asc] $CADDY_REPO/deb/debian any-version main' \\
	>/etc/apt/sources.list.d/caddy-stable.list
apt-get update -q
apt-get install -y -q --no-install-recommends caddy=$CADDY_VERSION
apt-mark hold caddy
apt-get clean
# The sites of the tests have certificates from Caddy's own authority, which
# no machine trusts. Caddy makes that authority here, once, and this machine
# is told to trust it: hive then checks a test site's certificate exactly as
# it checks any other, against the authorities the machine trusts.
cp /etc/caddy/Caddyfile /root/Caddyfile.package
printf 'seed.hive.test {\\n\\ttls internal\\n\\trespond seed\\n}\\n' >/etc/caddy/Caddyfile
systemctl restart caddy
ca=/var/lib/caddy/.local/share/caddy/pki/authorities/local
for _ in \$(seq 30); do [ -f \$ca/root.crt ] && break; sleep 1; done
cp \$ca/root.crt /usr/local/share/ca-certificates/caddy-local.crt
update-ca-certificates
# Keep the trusted root. A cached intermediate expires after seven days
# and can sign the first site before Caddy renews it. Each guest creates
# its own intermediate when the first test site is loaded.
systemctl stop caddy
rm -f \$ca/intermediate.crt \$ca/intermediate.key
mv /root/Caddyfile.package /etc/caddy/Caddyfile
# /etc/resolv.conf as a plain file that names the network's resolver. The
# image has a link into /run there, to a resolver on the machine's own
# loopback. A zone has a /run of its own and may not reach the loopback, so
# it would find no resolver at all and could not pull an image.
systemctl disable --now systemd-resolved
rm -f /etc/resolv.conf
echo 'nameserver $resolver' >/etc/resolv.conf
# The first boot is done: the next ones change nothing and wait for nothing.
touch /etc/cloud/cloud-init.disabled
PROVISION
}

base_stamp() {
	{
		echo "$DEBIAN_SHA512 $DISK"
		provision
	} | sha512sum | cut -c1-32
}

base() {
	local seed stamp
	stamp=$(base_stamp)
	if [[ -f $BASE && $(cat "$BASE.stamp" 2>/dev/null) == "$stamp" && ${1:-} != --rebuild ]]; then
		return
	fi
	echo 'Building the base image. This takes a few minutes, once.'
	stop
	make_key
	download
	mkdir -p "$RUN"
	rm -f "$BASE" "$BASE.stamp" "$CACHE/known_hosts"
	cp "$IMAGES/$DEBIAN_IMAGE" "$RUN/base.qcow2"
	qemu-img resize -q "$RUN/base.qcow2" "$DISK"

	# What cloud-init reads on the first boot: a disk named "cidata" with two
	# files. QEMU makes that disk from a folder, so no other tool is needed.
	seed=$RUN/seed
	mkdir -p "$seed"
	printf 'instance-id: hive-vm\nlocal-hostname: hive-vm\n' >"$seed/meta-data"
	cat >"$seed/user-data" <<EOF
#cloud-config
disable_root: false
ssh_pwauth: false
users:
  - name: root
    ssh_authorized_keys:
      - $(cat "$KEY.pub")
EOF
	boot "$RUN/base.qcow2" \
		-drive "file.driver=vvfat,file.dir=$seed,file.label=cidata,file.rw=off,format=raw,if=virtio,readonly=on"
	wait_for_ssh 180
	in_vm 'cloud-init status --wait >/dev/null 2>&1 || true'
	provision | in_vm bash -s || die "Preparing the base image failed. Its console: $RUN/console.log"
	in_vm 'sync; systemctl poweroff' || true
	for _ in $(seq 60); do
		[[ -d /proc/$(cat "$RUN/qemu.pid" 2>/dev/null || echo x) ]] || break
		sleep 1
	done
	[[ -d /proc/$(cat "$RUN/qemu.pid" 2>/dev/null || echo x) ]] && die 'The machine did not power off.'
	mv "$RUN/base.qcow2" "$BASE"
	echo "$stamp" >"$BASE.stamp"
	rm -rf "$RUN"
	echo "Built $BASE."
}

start() {
	lock
	base
	stop
	sweep
	mkdir -p "$RUN"
	qemu-img create -q -f qcow2 -b "$BASE" -F qcow2 "$RUN/disk.qcow2"
	boot "$RUN/disk.qcow2"
	unlock
	wait_for_ssh
}

case ${1:-} in
base)
	lock
	base "${2:-}"
	;;
start)
	start
	echo "The machine runs. SSH: 127.0.0.1 port $(port). Address $ADDRESS, gateway $GATEWAY, resolver $resolver."
	;;
reboot)
	before=$(in_vm 'cat /proc/sys/kernel/random/boot_id')
	[[ -n $before ]] || die 'Cannot identify the current boot.'
	in_vm 'systemctl reboot' || true
	hang_up
	wait_for_ssh 180 "$before"
	;;
ssh)
	shift
	in_vm "$@"
	;;
push)
	[[ $# -eq 3 ]] || die 'usage: vm.sh push <file> <path in the machine>'
	scp -q "${ssh_options[@]}" -P "$(port)" "$2" "root@127.0.0.1:$3"
	;;
wait)
	# After a reboot: the connection of before is not waited for.
	hang_up
	wait_for_ssh "${2:-120}"
	;;
stop)
	stop
	;;
status)
	if [[ -f $RUN/qemu.pid && -d /proc/$(cat "$RUN/qemu.pid") ]]; then
		echo "A machine runs. SSH: 127.0.0.1 port $(port). Address $ADDRESS, gateway $GATEWAY, resolver $resolver."
	else
		echo 'No machine runs.'
	fi
	;;
registry)
	lock
	registry
	;;
addresses)
	# For the tests: the machine's network and its console, one per line.
	printf 'ADDRESS=%s\nGATEWAY=%s\nRESOLVER=%s\nNET6=%s\nCONSOLE=%s\n' "$ADDRESS" "$GATEWAY" "$resolver" "$NET6" "$RUN/console.log"
	;;
*)
	die 'usage: test/vm/vm.sh base | start | reboot | ssh [command...] | push <file> <path> | stop | status | registry'
	;;
esac
