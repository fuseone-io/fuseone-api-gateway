// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! Upstream certificates for nodes given as an address. Pingora checks the
//! node as a host name (`X509_VERIFY_PARAM_add1_host`), which never matches
//! a certificate's IP SANs, so a certificate valid for the address was
//! refused (#138). For such a node Pingora checks only the chain; the
//! handshake keeps the certificate's IP SANs with the connection, and the
//! proxy refuses it before sending anything unless the address is among
//! them. Nodes given by name keep Pingora's check.

use pingora::protocols::tls::HandshakeCompleteHook;
use pingora::protocols::Digest;
use std::any::Any;
use std::net::IpAddr;
use std::sync::{Arc, LazyLock};

/// The IP SANs of a connection's certificate, kept by [`keep_ip_sans`].
struct IpSans(Vec<IpAddr>);

impl IpSans {
    /// Compared as written, as OpenSSL does: an IPv4-mapped IPv6 address
    /// is not its IPv4 address.
    fn allow(&self, address: IpAddr) -> bool {
        self.0.contains(&address)
    }
}

/// The address a node is checked against: the node's, when it is given as
/// one and its certificate is verified.
pub fn checked_address(tls: bool, verify: bool, host: &str) -> Option<IpAddr> {
    (tls && verify).then(|| host.parse().ok()).flatten()
}

/// The handshake hook keeping the certificate's IP SANs. Runs only after
/// the chain was verified.
pub fn keep_ip_sans() -> HandshakeCompleteHook {
    static HOOK: LazyLock<HandshakeCompleteHook> = LazyLock::new(|| {
        Arc::new(|ssl| {
            let sans = ssl
                .peer_certificate()
                .and_then(|c| c.subject_alt_names())
                .map(|names| names.iter().filter_map(|n| ip(n.ipaddress()?)).collect())
                .unwrap_or_default();
            Some(Arc::new(IpSans(sans)) as Arc<dyn Any + Send + Sync>)
        })
    });
    HOOK.clone()
}

fn ip(bytes: &[u8]) -> Option<IpAddr> {
    match bytes.len() {
        4 => Some(IpAddr::from(<[u8; 4]>::try_from(bytes).ok()?)),
        16 => Some(IpAddr::from(<[u8; 16]>::try_from(bytes).ok()?)),
        _ => None,
    }
}

/// Whether the connection's certificate is valid for `address`. False when
/// its IP SANs were not kept: the connection is refused.
pub fn valid_for(digest: Option<&Digest>, address: IpAddr) -> bool {
    digest
        .and_then(|d| d.ssl_digest.as_ref())
        .and_then(|s| s.extension.get::<IpSans>())
        .is_some_and(|s| s.allow(address))
}

#[cfg(test)]
mod tests {
    use super::*;
    use pingora::protocols::tls::SslDigest;

    #[test]
    fn only_verified_addresses_are_checked() {
        let v4 = "127.0.0.1".parse().ok();
        assert_eq!(checked_address(true, true, "127.0.0.1"), v4);
        assert_eq!(
            checked_address(true, true, "::1"),
            "::1".parse().ok(),
            "IPv6, as config keeps it: without brackets"
        );
        assert_eq!(checked_address(true, true, "backend.test"), None);
        assert_eq!(checked_address(true, false, "127.0.0.1"), None);
        assert_eq!(checked_address(false, true, "127.0.0.1"), None);
    }

    #[test]
    fn san_addresses_are_four_or_sixteen_bytes() {
        assert_eq!(ip(&[10, 0, 0, 1]), "10.0.0.1".parse().ok());
        let mut v6 = [0u8; 16];
        v6[15] = 1;
        assert_eq!(ip(&v6), "::1".parse().ok());
        assert_eq!(ip(&[10, 0, 0]), None);
        assert_eq!(ip(&[]), None);
    }

    #[test]
    fn addresses_are_compared_as_written() {
        let a: IpAddr = "127.0.0.1".parse().unwrap();
        let b: IpAddr = "127.0.0.2".parse().unwrap();
        assert!(IpSans(vec![b, a]).allow(a));
        assert!(!IpSans(vec![b]).allow(a));
        assert!(!IpSans(vec![]).allow(a));
        assert!(!IpSans(vec![a]).allow("::ffff:127.0.0.1".parse().unwrap()));
    }

    // The handshake keeps the SANs (see the proxy tests); without them the
    // connection is refused.
    #[test]
    fn refused_without_the_kept_sans() {
        let a: IpAddr = "127.0.0.1".parse().unwrap();
        let tls = Digest {
            ssl_digest: Some(Arc::new(SslDigest::new("", "", None, None, vec![]))),
            ..Default::default()
        };
        assert!(!valid_for(Some(&tls), a), "TLS, no SANs kept");
        assert!(!valid_for(Some(&Digest::default()), a), "no TLS");
        assert!(!valid_for(None, a));
    }
}
