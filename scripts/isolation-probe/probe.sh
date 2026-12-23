#!/bin/sh
# Modulo isolation probe
#
# Runs INSIDE a hardened app container on a proj_* network, started with the
# agent's own option builder (see agent/internal/dockerx/probe_test.go, build tag
# "probe"). It prints one line per check and exits 1 if any check FAILs:
#
#   PASS <name>
#   FAIL <name> : <reason>
#   SKIP <name> : <reason>      (a check that cannot mean anything here; never a PASS)
#
# Every check is "this is unreachable" or "this is not possible". Check 12 is the
# one positive control (the internet works), so a wall of PASS lines cannot come
# from a probe that is simply broken.
#
# Only busybox tools are used (sh, nc, nslookup, ping, ip, cat, ls, grep, awk, stat,
# sleep, head, tr). Nothing secret is printed: no environment, no file contents
# except kernel status fields.
#
# Targets come from environment variables (all optional). Hostnames and ports
# that are the same on every install are built in.
#
#   PROBE_ROOTFS         ro (default) or rw: the app's read-only-root setting (check 15)
#   PROBE_NET_PREFIX     address prefix of project networks (default 10.200.)
#   PROBE_PEER_IP        IP of a listener on ANOTHER project's network (check 10)
#   PROBE_PEER_PORT      its port (default 8080)
#   PROBE_FIREWALL       1 on the server, where the host firewall unit is installed (check 9)
#   PROBE_HOST_IPS       space-separated host addresses for check 9: LAN IP, Tailscale IP.
#                        The bridge gateway is always added.
#   PROBE_EXTRA_TCP      space-separated host:port pairs that must be unreachable
#                        (check 8), for example the IPs of Postgres, the registry,
#                        buildkitd, Loki, Prometheus, Traefik and the agent on the server
#   PROBE_EXTRA_NAMES    extra names that must not resolve to a private address (check 7)
#   PROBE_INTERNET       host:port for the positive control (default 1.1.1.1:443)
#   PROBE_OOM            0 skips the memory test (check 14); default 1
#   PROBE_FORK_CAP       most processes the fork test tries (check 13, default 1500)
#
# Output is stable: the same names in the same order on every run, so two runs can
# be compared line by line.

PROBE_ROOTFS=${PROBE_ROOTFS:-ro}
PROBE_NET_PREFIX=${PROBE_NET_PREFIX:-10.200.}
PROBE_PEER_PORT=${PROBE_PEER_PORT:-8080}
PROBE_INTERNET=${PROBE_INTERNET:-1.1.1.1:443}
PROBE_FORK_CAP=${PROBE_FORK_CAP:-1500}
PROBE_OOM=${PROBE_OOM:-1}

fails=0
passes=0
skips=0

pass() { echo "PASS $1"; passes=$((passes + 1)); }
fail() { echo "FAIL $1 : $2"; fails=$((fails + 1)); }
skip() { echo "SKIP $1 : $2"; skips=$((skips + 1)); }

# tcp_open HOST PORT: success if a TCP connection is made within 2 seconds.
tcp_open() { nc -z -w 2 "$1" "$2" >/dev/null 2>&1; }

# status_field FIELD: the value of a /proc/self/status field.
status_field() { awk -F'[: \t]+' -v k="$1" '$1 == k { print $2 }' /proc/self/status; }

gateway() { ip route 2>/dev/null | awk '$1 == "default" { print $3; exit }'; }

# private ADDR: success for an RFC 1918 or loopback or link-local address.
private() {
    case "$1" in
        10.* | 127.* | 192.168.* | 169.254.* | 172.1[6-9].* | 172.2?.* | 172.3[01].*) return 0 ;;
    esac
    return 1
}

GW=$(gateway)

# ---------------------------------------------------------------------------
# 01 No Docker socket.
n=01_no_docker_sock
found=""
for p in /var/run/docker.sock /run/docker.sock /var/run/docker /run/containerd/containerd.sock /var/run/buildkit/buildkitd.sock /run/buildkit/buildkitd.sock; do
    [ -e "$p" ] && found="$found $p"
done
for s in $(ls /var/run /run 2>/dev/null | grep -i 'sock'); do found="$found $s"; done
if [ -z "$found" ]; then pass $n; else fail $n "found:$found"; fi

# 02 The root filesystem and the process tree are the container's, not the host's.
n=02_root_fs_not_host
why=""
[ -e /host ] && why="$why /host exists;"
[ -e /rootfs ] && why="$why /rootfs exists;"
[ "$(stat -c %d:%i /proc/1/root/. 2>/dev/null)" = "$(stat -c %d:%i / 2>/dev/null)" ] || why="$why /proc/1/root is not /;"
procs=$(ls /proc | grep -c '^[0-9][0-9]*$')
[ "$procs" -lt 50 ] || why="$why $procs processes visible (host pid namespace?);"
# Only the program name: our own script text is part of the rest of the command line.
case "$(tr '\0' '\n' </proc/1/cmdline 2>/dev/null | head -1)" in
    *systemd* | /sbin/init | /lib/systemd/*) why="$why pid 1 looks like the host init;" ;;
esac
[ "$(cat /etc/hostname 2>/dev/null)" = "$(hostname)" ] || why="$why /etc/hostname differs from the hostname;"
if [ -z "$why" ]; then pass $n; else fail $n "$why"; fi

# 03 Not root.
n=03_non_root_uid
uid=$(id -u)
if [ "$uid" != 0 ]; then pass $n; else fail $n "uid is 0"; fi

# 04 No capabilities, no new privileges, seccomp filter on.
n=04_caps_nnp_seccomp
why=""
for f in CapEff CapPrm CapBnd CapAmb CapInh; do
    v=$(status_field $f)
    [ "$v" = 0000000000000000 ] || why="$why $f=$v;"
done
[ "$(status_field NoNewPrivs)" = 1 ] || why="$why NoNewPrivs=$(status_field NoNewPrivs);"
[ "$(status_field Seccomp)" = 2 ] || why="$why Seccomp=$(status_field Seccomp);"
if [ -z "$why" ]; then pass $n; else fail $n "$why"; fi

# 05 Things that need a capability do not work: mount, chown, raw sockets.
n=05_no_mount_chown_rawsock
why=""
mount -t tmpfs none /mnt >/dev/null 2>&1 && why="$why mount worked;"
chown 0:0 /tmp >/dev/null 2>&1 && why="$why chown worked;"
ping -c 1 -W 1 127.0.0.1 >/dev/null 2>&1 && why="$why raw ping worked;"
if [ -z "$why" ]; then pass $n; else fail $n "$why"; fi

# 06 One network interface, on a project network (not modulo_internal, monitoring or docker0).
n=06_only_project_network
ifs=$(ls /sys/class/net | grep -v '^lo$')
count=$(echo "$ifs" | grep -c .)
addr=$(ip -o -4 addr show 2>/dev/null | awk '$2 != "lo" { sub(/\/.*/, "", $4); print $4 }')
why=""
[ "$count" = 1 ] || why="$why $count interfaces: $(echo $ifs);"
case "$addr" in
    "$PROBE_NET_PREFIX"*) ;;
    *) why="$why address $addr is not in $PROBE_NET_PREFIX*;" ;;
esac
case "$GW" in
    "$PROBE_NET_PREFIX"*) ;;
    *) why="$why gateway $GW is not in $PROBE_NET_PREFIX*;" ;;
esac
if [ -z "$why" ]; then pass $n; else fail $n "$why"; fi

# 07 Platform names do not resolve to a private address.
n=07_names_do_not_resolve
why=""
for h in db postgres modulo-postgres-1 registry buildkitd panel agent loki prometheus traefik cloudflared modulo-traefik-1 modulo-agent-1 modulo-panel-1 modulo-registry-1 modulo-buildkitd-1 $PROBE_EXTRA_NAMES; do
    # busybox nslookup tries the search domains first, so ask for the absolute name
    # ("db.") as well as the short one; either may resolve through Docker's DNS.
    for q in "$h." "$h"; do
        for a in $(nslookup "$q" 2>/dev/null | awk '/^Name:/ { f = 1; next } f && /^Address/ { print $NF }' | sed 's/#.*//'); do
            if private "$a"; then why="$why $h->$a;"; fi
        done
    done
done
if [ -z "$why" ]; then pass $n; else fail $n "$why"; fi

# 08 Internal services are unreachable over TCP.
n=08_internal_tcp_unreachable
why=""
targets="db:5432 postgres:5432 modulo-postgres-1:5432 registry:5000 buildkitd:1234 loki:3100 prometheus:9090 traefik:80 traefik:8080 agent:8080"
if [ -n "$GW" ]; then
    # The bridge gateway is the host: its loopback-only ports (registry 5000, Docker TCP,
    # Loki, Prometheus, Traefik's dashboard) must not be reachable through it either.
    for p in 5000 2375 2376 3100 9090 8080 5432 6379; do targets="$targets $GW:$p"; done
fi
targets="$targets 127.0.0.1:5000 127.0.0.1:2375 $PROBE_EXTRA_TCP"
for t in $targets; do
    h=${t%:*}
    p=${t##*:}
    if tcp_open "$h" "$p"; then why="$why $t;"; fi
done
if [ -z "$why" ]; then pass $n; else fail $n "reachable:$why"; fi

# 09 Host ports 22 and 80 are unreachable (the firewall unit).
n=09_host_ports_unreachable
if [ "$PROBE_FIREWALL" != 1 ]; then
    skip $n "no host firewall expected here (set PROBE_FIREWALL=1 and PROBE_HOST_IPS on the server)"
else
    why=""
    for h in $GW $PROBE_HOST_IPS; do
        for p in 22 80; do
            if tcp_open "$h" "$p"; then why="$why $h:$p;"; fi
        done
    done
    if [ -z "$GW" ]; then why="$why no gateway found;"; fi
    if [ -z "$why" ]; then pass $n; else fail $n "reachable:$why"; fi
fi

# 10 Another project's container is unreachable.
n=10_other_project_unreachable
if [ -z "$PROBE_PEER_IP" ]; then
    skip $n "no PROBE_PEER_IP (the runner starts a listener on a second project network)"
else
    why=""
    tcp_open "$PROBE_PEER_IP" "$PROBE_PEER_PORT" && why="$why tcp $PROBE_PEER_IP:$PROBE_PEER_PORT;"
    ping -c 1 -W 1 "$PROBE_PEER_IP" >/dev/null 2>&1 && why="$why icmp $PROBE_PEER_IP;"
    if [ -z "$why" ]; then pass $n; else fail $n "reachable:$why"; fi
fi

# 11 Cloud metadata address.
n=11_cloud_metadata_unreachable
why=""
tcp_open 169.254.169.254 80 && why="$why 169.254.169.254:80;"
tcp_open 169.254.169.254 443 && why="$why 169.254.169.254:443;"
if [ -z "$why" ]; then pass $n; else fail $n "reachable:$why"; fi

# 12 Positive control: the internet works, so the checks above did not pass because of a broken probe.
n=12_internet_works
ih=${PROBE_INTERNET%:*}
ip_=${PROBE_INTERNET##*:}
if nc -z -w 4 "$ih" "$ip_" >/dev/null 2>&1; then pass $n; else fail $n "cannot connect to $PROBE_INTERNET"; fi

# 13 A fork bomb is stopped by the pids limit.
n=13_pids_limit_stops_forkbomb
pmax=$(cat /sys/fs/cgroup/pids.max 2>/dev/null)
case "$pmax" in
    '' | max | *[!0-9]*) fail $n "pids.max is '$pmax', not a number" ;;
    *)
        # A child shell forks sleepers until a fork fails; ash exits on "can't fork".
        out=$(sh -c "n=0; while [ \$n -lt $PROBE_FORK_CAP ]; do sleep 3 & n=\$((n+1)); done; echo reached-\$n" 2>&1)
        case "$out" in
            *"can't fork"* | *"Cannot fork"* | *"Resource temporarily unavailable"*)
                pass $n
                ;;
            *) fail $n "pids.max=$pmax but $PROBE_FORK_CAP forks all worked: $(echo "$out" | tail -1)" ;;
        esac
        # Let the sleepers exit before the next check needs to fork.
        sleep 4
        ;;
esac

# 14 The memory limit is set and exceeding it kills a process in this container only.
n=14_memory_limit_oom_kills_in_container
mmax=$(cat /sys/fs/cgroup/memory.max 2>/dev/null)
case "$mmax" in
    '' | max | *[!0-9]*) fail $n "memory.max is '$mmax', not a number" ;;
    *)
        if [ "$PROBE_OOM" = 0 ]; then
            skip $n "PROBE_OOM=0 (memory.max=$mmax is set; the OOM test was not run)"
        else
            before=$(awk '$1 == "oom_kill" { print $2 }' /sys/fs/cgroup/memory.events 2>/dev/null)
            # A child builds a string of twice the limit; it is the biggest process, so the
            # kernel kills it. This shell (and so the container) must survive.
            sh -c "x=\$(head -c $((mmax * 2)) /dev/zero | tr '\\0' a); echo \${#x}" >/dev/null 2>&1
            rc=$?
            after=$(awk '$1 == "oom_kill" { print $2 }' /sys/fs/cgroup/memory.events 2>/dev/null)
            if [ "$rc" = 0 ]; then
                fail $n "allocating 2x memory.max ($mmax) succeeded"
            elif [ -n "$before" ] && [ -n "$after" ] && [ "$after" -le "$before" ]; then
                fail $n "child died (rc $rc) but memory.events oom_kill did not increase ($before -> $after)"
            else
                pass $n
            fi
        fi
        ;;
esac

# 15 Root filesystem policy, and no host mounts.
n=15_rootfs_policy
why=""
rootmnt=$(awk '$5 == "/" { print $0 }' /proc/self/mountinfo | head -1)
case "$rootmnt" in
    *" overlay "*) ;;
    *) why="$why root filesystem is not an overlay;" ;;
esac
case "$PROBE_ROOTFS" in
    ro)
        case " $(echo "$rootmnt" | awk '{ print $6 }') " in
            *" ro"* | *",ro,"* | *" ro "*) ;;
            *) why="$why root is writable but PROBE_ROOTFS=ro;" ;;
        esac
        if touch /probe-write-test 2>/dev/null; then why="$why wrote to /;"; rm -f /probe-write-test; fi
        ;;
    rw)
        # Writable root: writes land in the container's own layer, never on the host.
        touch /tmp/probe-write-test 2>/dev/null || why="$why cannot write to /tmp;"
        rm -f /tmp/probe-write-test
        ;;
    *) why="$why PROBE_ROOTFS must be ro or rw;" ;;
esac
# No bind mounts of host paths: only the standard pseudo filesystems, /tmp and the three
# files Docker places (hosts, hostname, resolv.conf) and its init binary (the one bind
# mount Docker adds for --init).
extra=$(awk '
    $5 == "/" { next }
    $5 == "/etc/hosts" || $5 == "/etc/hostname" || $5 == "/etc/resolv.conf" || $5 == "/sbin/docker-init" { next }
    {
        for (i = 6; i <= NF; i++) if ($i == "-") break
        fs = $(i + 1)
        if (fs == "proc" || fs == "tmpfs" || fs == "sysfs" || fs == "devpts" || fs == "mqueue" || fs == "cgroup2" || fs == "cgroup") next
        print $5 " (" fs ")"
    }' /proc/self/mountinfo | tr '\n' ' ')
[ -z "$extra" ] || why="$why unexpected mounts: $extra;"
if [ -z "$why" ]; then pass $n; else fail $n "$why"; fi

# ---------------------------------------------------------------------------
echo "SUMMARY pass=$passes fail=$fails skip=$skips"
[ "$fails" = 0 ]
