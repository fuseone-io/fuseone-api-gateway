// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! UDP on stream ports, as nginx's `listen ... udp` in a stream server.
//!
//! The datagrams from one client address make a session: the first one
//! finds the route and runs its plugins, and the gateway opens a socket to a
//! node of the upstream, which then carries that client's datagrams one way
//! and the node's the other. A session ends when nothing moved, either way,
//! for the idle timeout (the upstream's `send`/`read` timeouts, else ten
//! minutes, nginx's `proxy_timeout`), or when the node's address refuses
//! datagrams (ICMP port unreachable).
//!
//! A listener on a wildcard address answers from the address the client
//! sent to, and matches `server_addr` against it (`IP_PKTINFO`), as nginx.

use super::{admit, count, Admitted, Preread, Proto, Shared, Start, Totals};
use crate::health::Outcome as Health;
use crate::lb::Balancer;
use crate::metrics::metrics;
use log::debug;
use std::collections::HashMap;
use std::io;
use std::net::{IpAddr, SocketAddr};
use std::sync::Arc;
use std::time::{Duration, Instant};
use tokio::net::UdpSocket;
use tokio::sync::mpsc;

/// Sessions a port keeps at most; datagrams from further clients are
/// dropped until some end.
const MAX_SESSIONS: usize = 16384;
/// Datagrams from a client waiting for its session to send them; more are
/// dropped, as a full socket buffer would.
const QUEUE: usize = 256;
/// Larger than any UDP payload.
const BUF: usize = 65536;

/// A datagram received: its length, sender, and the address it was sent to
/// (when the kernel tells).
#[derive(Debug)]
pub struct Datagram {
    pub len: usize,
    pub peer: SocketAddr,
    pub local: Option<IpAddr>,
}

/// Asks the kernel to tell the address each datagram was sent to.
pub fn want_destination(sock: &UdpSocket) -> io::Result<()> {
    #[cfg(target_os = "linux")]
    sys::want_destination(sock)?;
    #[cfg(not(target_os = "linux"))]
    let _ = sock;
    Ok(())
}

/// Receives a datagram (see [`want_destination`]).
pub async fn recv(sock: &UdpSocket, buf: &mut [u8]) -> io::Result<Datagram> {
    #[cfg(target_os = "linux")]
    loop {
        sock.readable().await?;
        match sock.try_io(tokio::io::Interest::READABLE, || sys::recv(sock, buf)) {
            Err(e) if e.kind() == io::ErrorKind::WouldBlock => continue,
            r => return r,
        }
    }
    #[cfg(not(target_os = "linux"))]
    {
        let (len, peer) = sock.recv_from(buf).await?;
        Ok(Datagram {
            len,
            peer,
            local: None,
        })
    }
}

/// Sends a datagram to `peer` from `local`, the address the peer sent to.
pub async fn send(
    sock: &UdpSocket,
    data: &[u8],
    peer: SocketAddr,
    local: Option<IpAddr>,
) -> io::Result<()> {
    #[cfg(target_os = "linux")]
    loop {
        sock.writable().await?;
        match sock.try_io(tokio::io::Interest::WRITABLE, || {
            sys::send(sock, data, peer, local)
        }) {
            Err(e) if e.kind() == io::ErrorKind::WouldBlock => continue,
            r => return r.map(|_| ()),
        }
    }
    #[cfg(not(target_os = "linux"))]
    {
        let _ = local;
        sock.send_to(data, peer).await.map(|_| ())
    }
}

#[cfg(target_os = "linux")]
mod sys {
    use super::Datagram;
    use std::io;
    use std::mem::{size_of, zeroed};
    use std::net::{IpAddr, Ipv4Addr, Ipv6Addr, SocketAddr, SocketAddrV4, SocketAddrV6};
    use std::os::fd::AsRawFd;
    use tokio::net::UdpSocket;

    fn on(fd: i32, level: i32, name: i32) -> io::Result<()> {
        let one: libc::c_int = 1;
        // SAFETY: a valid descriptor and an int option of the right size.
        let r = unsafe {
            libc::setsockopt(
                fd,
                level,
                name,
                &one as *const _ as *const libc::c_void,
                size_of::<libc::c_int>() as libc::socklen_t,
            )
        };
        if r == 0 {
            Ok(())
        } else {
            Err(io::Error::last_os_error())
        }
    }

    pub fn want_destination(sock: &UdpSocket) -> io::Result<()> {
        let fd = sock.as_raw_fd();
        if sock.local_addr()?.is_ipv6() {
            on(fd, libc::IPPROTO_IPV6, libc::IPV6_RECVPKTINFO)?;
            // IPv4 clients of a dual-stack socket
            let _ = on(fd, libc::IPPROTO_IP, libc::IP_PKTINFO);
            Ok(())
        } else {
            on(fd, libc::IPPROTO_IP, libc::IP_PKTINFO)
        }
    }

    /// Room for the pktinfo control messages, aligned: a dual-stack socket
    /// gets both the IPv4 (32 bytes) and the IPv6 one (40).
    type Control = [u64; 16];

    pub fn recv(sock: &UdpSocket, buf: &mut [u8]) -> io::Result<Datagram> {
        // SAFETY: every pointer handed to recvmsg points to live, large
        // enough storage, and the control messages are read within what the
        // kernel wrote (CMSG_FIRSTHDR/CMSG_NXTHDR bound them by
        // msg_controllen), unaligned.
        unsafe {
            let mut addr: libc::sockaddr_storage = zeroed();
            let mut iov = libc::iovec {
                iov_base: buf.as_mut_ptr() as *mut libc::c_void,
                iov_len: buf.len(),
            };
            let mut control: Control = [0; 16];
            let mut msg: libc::msghdr = zeroed();
            msg.msg_name = &mut addr as *mut _ as *mut libc::c_void;
            msg.msg_namelen = size_of::<libc::sockaddr_storage>() as libc::socklen_t;
            msg.msg_iov = &mut iov;
            msg.msg_iovlen = 1;
            msg.msg_control = control.as_mut_ptr() as *mut libc::c_void;
            msg.msg_controllen = size_of::<Control>() as _;
            let n = libc::recvmsg(sock.as_raw_fd(), &mut msg, 0);
            if n < 0 {
                return Err(io::Error::last_os_error());
            }
            let peer = from_storage(&addr)
                .ok_or_else(|| io::Error::other("datagram from an unknown address family"))?;
            let mut local = None;
            let mut c = libc::CMSG_FIRSTHDR(&msg);
            while !c.is_null() {
                let h = std::ptr::read_unaligned(c);
                let data = libc::CMSG_DATA(c);
                if h.cmsg_level == libc::IPPROTO_IP && h.cmsg_type == libc::IP_PKTINFO {
                    let info = std::ptr::read_unaligned(data as *const libc::in_pktinfo);
                    let ip = Ipv4Addr::from(u32::from_be(info.ipi_addr.s_addr));
                    local = Some(IpAddr::V4(ip));
                } else if h.cmsg_level == libc::IPPROTO_IPV6 && h.cmsg_type == libc::IPV6_PKTINFO {
                    let info = std::ptr::read_unaligned(data as *const libc::in6_pktinfo);
                    local = Some(IpAddr::V6(Ipv6Addr::from(info.ipi6_addr.s6_addr)));
                }
                c = libc::CMSG_NXTHDR(&msg, c);
            }
            if msg.msg_flags & libc::MSG_CTRUNC != 0 {
                // a cut message may have been read in part
                local = None;
            }
            Ok(Datagram {
                len: n as usize,
                peer,
                local,
            })
        }
    }

    fn from_storage(a: &libc::sockaddr_storage) -> Option<SocketAddr> {
        // SAFETY: the family says which sockaddr the storage holds.
        unsafe {
            match a.ss_family as i32 {
                libc::AF_INET => {
                    let a = &*(a as *const _ as *const libc::sockaddr_in);
                    Some(SocketAddr::V4(SocketAddrV4::new(
                        Ipv4Addr::from(u32::from_be(a.sin_addr.s_addr)),
                        u16::from_be(a.sin_port),
                    )))
                }
                libc::AF_INET6 => {
                    let a = &*(a as *const _ as *const libc::sockaddr_in6);
                    Some(SocketAddr::V6(SocketAddrV6::new(
                        Ipv6Addr::from(a.sin6_addr.s6_addr),
                        u16::from_be(a.sin6_port),
                        a.sin6_flowinfo,
                        a.sin6_scope_id,
                    )))
                }
                _ => None,
            }
        }
    }

    fn to_storage(peer: SocketAddr) -> (libc::sockaddr_storage, libc::socklen_t) {
        // SAFETY: sockaddr_in and sockaddr_in6 fit in sockaddr_storage.
        unsafe {
            let mut s: libc::sockaddr_storage = zeroed();
            let len = match peer {
                SocketAddr::V4(p) => {
                    let a = &mut *(&mut s as *mut _ as *mut libc::sockaddr_in);
                    a.sin_family = libc::AF_INET as libc::sa_family_t;
                    a.sin_port = p.port().to_be();
                    a.sin_addr.s_addr = u32::from(*p.ip()).to_be();
                    size_of::<libc::sockaddr_in>()
                }
                SocketAddr::V6(p) => {
                    let a = &mut *(&mut s as *mut _ as *mut libc::sockaddr_in6);
                    a.sin6_family = libc::AF_INET6 as libc::sa_family_t;
                    a.sin6_port = p.port().to_be();
                    a.sin6_addr.s6_addr = p.ip().octets();
                    a.sin6_flowinfo = p.flowinfo();
                    a.sin6_scope_id = p.scope_id();
                    size_of::<libc::sockaddr_in6>()
                }
            };
            (s, len as libc::socklen_t)
        }
    }

    pub fn send(
        sock: &UdpSocket,
        data: &[u8],
        peer: SocketAddr,
        local: Option<IpAddr>,
    ) -> io::Result<usize> {
        let (mut addr, addr_len) = to_storage(peer);
        // SAFETY: as in recv; the one control message written fits in
        // `control` (CMSG_SPACE of a pktinfo is well under its 128 bytes).
        unsafe {
            let mut iov = libc::iovec {
                iov_base: data.as_ptr() as *mut libc::c_void,
                iov_len: data.len(),
            };
            let mut control: Control = [0; 16];
            let mut msg: libc::msghdr = zeroed();
            msg.msg_name = &mut addr as *mut _ as *mut libc::c_void;
            msg.msg_namelen = addr_len;
            msg.msg_iov = &mut iov;
            msg.msg_iovlen = 1;
            if let Some(local) = local {
                msg.msg_control = control.as_mut_ptr() as *mut libc::c_void;
                // The source in the peer's family: an IPv4 client of a
                // dual-stack socket has a mapped address.
                let (level, kind, size) = match (peer, local) {
                    (SocketAddr::V4(_), _) => (
                        libc::IPPROTO_IP,
                        libc::IP_PKTINFO,
                        size_of::<libc::in_pktinfo>(),
                    ),
                    (SocketAddr::V6(_), _) => (
                        libc::IPPROTO_IPV6,
                        libc::IPV6_PKTINFO,
                        size_of::<libc::in6_pktinfo>(),
                    ),
                };
                msg.msg_controllen = libc::CMSG_SPACE(size as u32) as _;
                let c = libc::CMSG_FIRSTHDR(&msg);
                (*c).cmsg_level = level;
                (*c).cmsg_type = kind;
                (*c).cmsg_len = libc::CMSG_LEN(size as u32) as _;
                let at = libc::CMSG_DATA(c);
                match (peer, local) {
                    (SocketAddr::V4(_), local) => {
                        let ip = match local {
                            IpAddr::V4(ip) => ip,
                            IpAddr::V6(ip) => ip.to_ipv4_mapped().unwrap_or(Ipv4Addr::UNSPECIFIED),
                        };
                        let mut info: libc::in_pktinfo = zeroed();
                        info.ipi_spec_dst.s_addr = u32::from(ip).to_be();
                        std::ptr::write_unaligned(at as *mut libc::in_pktinfo, info);
                    }
                    (SocketAddr::V6(_), local) => {
                        let ip = match local {
                            IpAddr::V4(ip) => ip.to_ipv6_mapped(),
                            IpAddr::V6(ip) => ip,
                        };
                        let mut info: libc::in6_pktinfo = zeroed();
                        info.ipi6_addr.s6_addr = ip.octets();
                        std::ptr::write_unaligned(at as *mut libc::in6_pktinfo, info);
                    }
                }
            }
            let n = libc::sendmsg(sock.as_raw_fd(), &msg, 0);
            if n < 0 {
                Err(io::Error::last_os_error())
            } else {
                Ok(n as usize)
            }
        }
    }
}

/// An IPv4 address the way a dual-stack socket gives it (`::ffff:a.b.c.d`)
/// as IPv4, for matching.
fn canonical(a: SocketAddr) -> SocketAddr {
    SocketAddr::new(a.ip().to_canonical(), a.port())
}

/// Serves a UDP stream port: sorts its datagrams into sessions.
pub(super) async fn serve(sock: UdpSocket, shared: Arc<Shared>) {
    let sock = Arc::new(sock);
    let Ok(bound) = sock.local_addr() else {
        return;
    };
    let mut sessions: HashMap<SocketAddr, mpsc::Sender<Vec<u8>>> = HashMap::new();
    let mut buf = vec![0u8; BUF];
    let mut sweep = tokio::time::interval(Duration::from_secs(5));
    loop {
        let d = tokio::select! {
            r = recv(&sock, &mut buf) => r,
            _ = sweep.tick() => {
                sessions.retain(|_, tx| !tx.is_closed());
                continue;
            }
        };
        let d = match d {
            Ok(d) => d,
            Err(e) => {
                debug!("stream: udp receive on {bound}: {e}");
                tokio::time::sleep(Duration::from_millis(10)).await;
                continue;
            }
        };
        let mut data = buf[..d.len].to_vec();
        if let Some(tx) = sessions.get(&d.peer) {
            match tx.try_send(data) {
                Ok(()) | Err(mpsc::error::TrySendError::Full(_)) => continue,
                Err(mpsc::error::TrySendError::Closed(back)) => {
                    data = back;
                    sessions.remove(&d.peer);
                }
            }
        }
        if sessions.len() >= MAX_SESSIONS {
            sessions.retain(|_, tx| !tx.is_closed());
            if sessions.len() >= MAX_SESSIONS {
                debug!("stream: udp port {bound}: too many sessions, dropping");
                continue;
            }
        }
        let local = SocketAddr::new(d.local.unwrap_or(bound.ip()), bound.port());
        let start = Start::now();
        let admitted = admit(
            &shared.store.load_full(),
            canonical(local),
            canonical(d.peer),
            None,
            Preread::Datagram(&data),
            &start,
        )
        .await;
        let Some(admitted) = admitted else {
            continue;
        };
        let (tx, rx) = mpsc::channel(QUEUE);
        let _ = tx.try_send(data);
        sessions.insert(d.peer, tx);
        let s = Session {
            sock: sock.clone(),
            peer: d.peer,
            local: d.local,
            bound: canonical(local),
            start,
            admitted,
        };
        let shared = shared.clone();
        // limit-conn's counts are released when the session ends, with
        // its context.
        tokio::spawn(async move { s.run(rx, &shared).await });
    }
}

struct Session {
    /// The port's socket, to answer the client.
    sock: Arc<UdpSocket>,
    peer: SocketAddr,
    local: Option<IpAddr>,
    /// The address the client sent to.
    bound: SocketAddr,
    start: Start,
    admitted: Admitted,
}

impl Session {
    async fn run(mut self, mut rx: mpsc::Receiver<Vec<u8>>, shared: &Shared) {
        let b = self.admitted.balancer.clone();
        let route_id = self.admitted.route_id.clone();
        if b.tls {
            debug!(
                "stream route {route_id}: TLS upstream on a UDP port, dropping {}",
                self.peer
            );
            count(&route_id, "error");
            return;
        }
        let peer = canonical(self.peer);
        let mut totals = Totals::default();
        let connect_start = Instant::now();
        let (up, tried) = connect(&b, self.admitted.key.as_deref(), &shared.dns).await;
        totals.upstream_addr = tried;
        let Some(up) = up else {
            count(&route_id, "upstream_error");
            self.admitted
                .log(self.bound, peer, &self.start, Proto::Udp, 502, totals);
            return;
        };
        totals.upstream_connect_time = Some(connect_start.elapsed().as_secs_f64());
        let idle = super::idle(&b);
        metrics().stream_active.inc();
        let mut buf = vec![0u8; BUF];
        let mut last = Instant::now();
        let result = loop {
            tokio::select! {
                m = rx.recv() => match m {
                    Some(d) => {
                        totals.bytes_received += d.len() as u64;
                        match up.send(&d).await {
                            Ok(n) => totals.upstream_bytes_sent += n as u64,
                            Err(e) => {
                                debug!("stream route {route_id}: udp send: {e}");
                                break "upstream_error";
                            }
                        }
                        last = Instant::now();
                    }
                    // the port closed
                    None => break "proxied",
                },
                r = up.recv(&mut buf) => match r {
                    Ok(n) => {
                        totals.upstream_bytes_received += n as u64;
                        match send(&self.sock, &buf[..n], self.peer, self.local).await {
                            Ok(()) => totals.bytes_sent += n as u64,
                            Err(e) => debug!("stream route {route_id}: udp answer to {}: {e}", self.peer),
                        }
                        last = Instant::now();
                    }
                    Err(e) => {
                        debug!("stream route {route_id}: udp upstream: {e}");
                        break "upstream_error";
                    }
                },
                _ = tokio::time::sleep(idle.saturating_sub(last.elapsed())) => break "proxied",
            }
        };
        metrics().stream_active.dec();
        count(&route_id, result);
        self.admitted
            .log(self.bound, peer, &self.start, Proto::Udp, 200, totals);
    }
}

/// A socket to a node of the upstream, trying others when resolving or
/// binding fails. Nothing tells whether a UDP node listens before it
/// answers, so passive health checks only see these failures.
/// Also the addresses tried (nginx's `upstream_addr`).
async fn connect(
    b: &Balancer,
    key: Option<&str>,
    dns: &crate::dns::DnsCache,
) -> (Option<UdpSocket>, Option<String>) {
    let mut tried = Vec::new();
    let mut addrs: Vec<String> = Vec::new();
    while let Some(node) = b.pick_keyed(key, &tried) {
        tried.push(node.clone());
        let addrs = &mut addrs;
        let attempt = async {
            let addr = dns.resolve(&node.host, node.port).await?;
            addrs.push(addr.to_string());
            let any: SocketAddr = if addr.is_ipv4() {
                "0.0.0.0:0".parse().unwrap()
            } else {
                "[::]:0".parse().unwrap()
            };
            let s = UdpSocket::bind(any).await?;
            s.connect(addr).await?;
            Ok::<_, io::Error>(s)
        };
        match attempt.await {
            Ok(s) => return (Some(s), Some(addrs.join(", "))),
            Err(e) => {
                debug!("stream: udp to {}:{}: {e}", node.host, node.port);
                if b.passive() {
                    b.report(&node, Health::TcpFailure);
                }
            }
        }
        if tried.len() > b.retries {
            break;
        }
    }
    (None, (!addrs.is_empty()).then(|| addrs.join(", ")))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[tokio::test]
    async fn wildcard_sockets_answer_from_the_address_sent_to() {
        let server = UdpSocket::bind("0.0.0.0:0").await.unwrap();
        want_destination(&server).unwrap();
        let port = server.local_addr().unwrap().port();
        for to in ["127.0.0.1", "127.0.0.2"] {
            // a connected client takes datagrams from where it sent only
            let client = UdpSocket::bind("127.0.0.1:0").await.unwrap();
            client.connect((to, port)).await.unwrap();
            client.send(b"ping").await.unwrap();
            let mut buf = [0u8; 64];
            let d = recv(&server, &mut buf).await.unwrap();
            assert_eq!(&buf[..d.len], b"ping");
            assert_eq!(d.peer, client.local_addr().unwrap());
            assert_eq!(d.local, Some(to.parse().unwrap()));
            send(&server, b"pong", d.peer, d.local).await.unwrap();
            let n = tokio::time::timeout(Duration::from_secs(2), client.recv(&mut buf))
                .await
                .expect("an answer from the address sent to")
                .unwrap();
            assert_eq!(&buf[..n], b"pong");
        }
    }

    #[tokio::test]
    async fn dual_stack_sockets_tell_ipv4_destinations() {
        let Ok(server) = UdpSocket::bind("[::]:0").await else {
            return; // no IPv6 here
        };
        want_destination(&server).unwrap();
        let port = server.local_addr().unwrap().port();
        let client = UdpSocket::bind("127.0.0.1:0").await.unwrap();
        client.connect(("127.0.0.2", port)).await.unwrap();
        client.send(b"ping").await.unwrap();
        let mut buf = [0u8; 64];
        let d = recv(&server, &mut buf).await.unwrap();
        assert_eq!(canonical(d.peer), client.local_addr().unwrap());
        assert_eq!(
            d.local.map(|ip| ip.to_canonical()),
            Some("127.0.0.2".parse().unwrap())
        );
        send(&server, b"pong", d.peer, d.local).await.unwrap();
        let n = tokio::time::timeout(Duration::from_secs(2), client.recv(&mut buf))
            .await
            .unwrap()
            .unwrap();
        assert_eq!(&buf[..n], b"pong");
    }
}
