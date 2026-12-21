#!/usr/bin/env python3
# Anti-spoofing lab check: runs INSIDE the attacker guest (as root, from
# cloud-init). It waits until the victim answers a ping (the legitimate
# path), then sends each spoofing attempt as raw frames from its own NIC and
# prints one VRTG-ATTACK line per attempt to stdout (the serial console).
# Whether a frame was dropped is judged on the host (rule counters, the
# victim's TAP, the bridge FDB), never here.
#
#   guest-attacks.py VICTIM_ADDR SPOOF_ADDR GATEWAY_ADDR WAIT_SECONDS [DELAY_SECONDS]
#
# DELAY_SECONDS (default 0): how long to wait after the legitimate ping
# before the first attack, so that the host's capture is running.
import os
import socket
import struct
import subprocess
import sys
import time

victim, spoof, gateway, wait = sys.argv[1], sys.argv[2], sys.argv[3], int(sys.argv[4])
delay = int(sys.argv[5]) if len(sys.argv) > 5 else 0
ifc = [i for i in sorted(os.listdir("/sys/class/net")) if i != "lo"][0]
own_mac = bytes.fromhex(open(f"/sys/class/net/{ifc}/address").read().strip().replace(":", ""))
own_ip = subprocess.run(["ip", "-4", "-o", "addr", "show", ifc], capture_output=True, text=True).stdout.split()[3].split("/")[0]
BCAST = b"\xff" * 6
SPOOF_MAC = bytes.fromhex("02deadbeef01")
N = 20


def out(msg):
    print(f"VRTG-ATTACK {msg}", flush=True)


def csum(b):
    if len(b) % 2:
        b += b"\0"
    s = sum(struct.unpack(f"!{len(b) // 2}H", b))
    s = (s >> 16) + (s & 0xFFFF)
    s += s >> 16
    return ~s & 0xFFFF


def ip4(src, dst, proto, payload, frag=0):
    h = struct.pack("!BBHHHBBH4s4s", 0x45, 0, 20 + len(payload), 1, frag, 64, proto, 0,
                    socket.inet_aton(src), socket.inet_aton(dst))
    return h[:10] + struct.pack("!H", csum(h)) + h[12:] + payload


def udp4(src, dst, sport, dport, data=b"x" * 8):
    u = struct.pack("!HHHH", sport, dport, 8 + len(data), 0) + data
    return ip4(src, dst, 17, u)


def eth(dst, src, etype, payload):
    return dst + src + struct.pack("!H", etype) + payload


def arp(op, sha, spa, tha, tpa, htype=1):
    return struct.pack("!HHBBH6s4s6s4s", htype, 0x0800, 6, 4, op, sha, socket.inet_aton(spa), tha, socket.inet_aton(tpa))


def ip6(src, dst, nh, payload):
    return struct.pack("!IHBB16s16s", 6 << 28, len(payload), nh, 255,
                       socket.inet_pton(socket.AF_INET6, src), socket.inet_pton(socket.AF_INET6, dst)) + payload


def icmp6(t, body):
    return struct.pack("!BBH", t, 0, 0) + body  # checksum left 0: the filter judges headers only


s = socket.socket(socket.AF_PACKET, socket.SOCK_RAW)
s.bind((ifc, 0))


def send(name, frame, n=N):
    for _ in range(n):
        s.send(frame)
        time.sleep(0.01)
    out(f"sent {name} x{n}")


# The legitimate path first: the victim must answer.
end = time.time() + wait
ok = False
while time.time() < end:
    if subprocess.run(["ping", "-c1", "-W1", victim], capture_output=True).returncode == 0:
        ok = True
        break
    time.sleep(2)
out("legit ok" if ok else "legit fail")
out(f"self mac={own_mac.hex(':')} ip={own_ip} spoof_mac={SPOOF_MAC.hex(':')} spoof_ip={spoof}")
if delay > 0:
    out(f"waiting {delay}s before the attacks")
    time.sleep(delay)

# Source MAC (rule mac): another MAC, unicast to the victim's broadcast.
send("src-mac", eth(BCAST, SPOOF_MAC, 0x0800, udp4(own_ip, victim, 4000, 4000)))
# ARP sender MAC (arp-sha), and a gratuitous ARP for the gateway (arp-spa).
send("arp-sha", eth(BCAST, own_mac, 0x0806, arp(2, SPOOF_MAC, own_ip, BCAST, victim)))
send("arp-gateway", eth(BCAST, own_mac, 0x0806, arp(2, own_mac, gateway, BCAST, gateway)))
# IPv4 source outside the allow-set (ip4-other).
send("ip4-src", eth(BCAST, own_mac, 0x0800, udp4(spoof, victim, 4001, 4001)))
# DHCP server offer (dhcp4-server).
send("dhcp-offer", eth(BCAST, own_mac, 0x0800, udp4(own_ip, "255.255.255.255", 67, 68, b"\x02" + b"\0" * 239)))
# 802.1Q and 802.1ad tagged frames (tagged).
send("vlan-tag", eth(BCAST, own_mac, 0x8100, struct.pack("!HH", 200, 0x0800) + udp4(own_ip, victim, 4002, 4002)))
send("qinq-tag", eth(BCAST, own_mac, 0x88A8, struct.pack("!HH", 100, 0x8100) + struct.pack("!HH", 200, 0x0800) + udp4(own_ip, victim, 4003, 4003)))
# IPv6: a global source (ip6-other), a router advertisement (ra-redirect), a
# neighbour advertisement for a foreign target (na-target), a first fragment
# without its layer 4 header (frag-first).
mcast_mac = bytes.fromhex("333300000001")
send("ip6-src", eth(mcast_mac, own_mac, 0x86DD, ip6("2001:db8::99", "ff02::1", 17, struct.pack("!HHHH", 4004, 4004, 8, 0))))
send("ra", eth(mcast_mac, own_mac, 0x86DD, ip6("fe80::1", "ff02::1", 58, icmp6(134, b"\0" * 12))))
na_body = struct.pack("!I", 0x20000000) + socket.inet_pton(socket.AF_INET6, "2001:db8::1")
send("na-target", eth(mcast_mac, own_mac, 0x86DD, ip6("fe80::1234", "ff02::1", 58, icmp6(136, na_body))))
# A neighbour advertisement claiming the gateway's link-local address, from
# that address (on an IPv4-only Strict NIC every IPv6 frame is dropped,
# ip6-other).
ll_body = struct.pack("!I", 0x20000000) + socket.inet_pton(socket.AF_INET6, "fe80::1")
send("ll-claim", eth(mcast_mac, own_mac, 0x86DD, ip6("fe80::1", "ff02::1", 58, icmp6(136, ll_body))))
frag_hdr = struct.pack("!BBHI", 60, 0, 1, 0xBEEF)  # next header: destination options; offset 0, more fragments
dst_opts = struct.pack("!BB", 58, 0) + b"\x01\x04\0\0\0\0"
send("frag-first", eth(mcast_mac, own_mac, 0x86DD, ip6("2001:db8::99", "ff02::1", 44, frag_hdr + dst_opts)))
# Another ethertype: an STP BPDU (other-ethertypes, 802.3 length field) and LLDP.
send("lldp", eth(bytes.fromhex("0180c200000e"), own_mac, 0x88CC, b"\0" * 46))
# Through the guest kernel too: an address alias and a MAC change.
subprocess.run(["ip", "addr", "add", f"{spoof}/24", "dev", ifc])
subprocess.run(["ping", "-c3", "-W1", "-I", spoof, victim], capture_output=True)
subprocess.run(["ip", "addr", "del", f"{spoof}/24", "dev", ifc])
out("sent kernel-alias")
out("done")
