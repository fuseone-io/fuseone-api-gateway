// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! Trust for the TLS clients plugins open with OpenSSL (tcp-logger,
//! rocketmq-logger): the public web roots, the same ones the plugins' rustls
//! and reqwest clients trust, plus roots a caller adds.

use openssl::error::ErrorStack;
use openssl::ssl::{SslConnector, SslMethod, SslVerifyMode};
use openssl::x509::store::X509StoreBuilder;
use openssl::x509::X509;
use std::sync::LazyLock;

/// The public web roots (webpki), parsed once.
static PUBLIC_ROOTS: LazyLock<Vec<X509>> = LazyLock::new(|| {
    webpki_root_certs::TLS_SERVER_ROOT_CERTS
        .iter()
        .filter_map(|c| X509::from_der(c).ok())
        .collect()
});

/// A client connector. With `verify`, the server's chain must lead to a
/// public root or one of `extra`; the caller checks the name through
/// `ConnectConfiguration::set_verify_hostname`. Without it, any certificate
/// is accepted.
pub fn connector(verify: bool, extra: &[X509]) -> Result<SslConnector, ErrorStack> {
    let mut b = SslConnector::builder(SslMethod::tls_client())?;
    if verify {
        let mut store = X509StoreBuilder::new()?;
        for cert in PUBLIC_ROOTS.iter().chain(extra) {
            // a root listed twice is not an error worth refusing the plugin
            let _ = store.add_cert(cert.clone());
        }
        b.set_cert_store(store.build());
        b.set_verify(SslVerifyMode::PEER);
    } else {
        b.set_verify(SslVerifyMode::NONE);
    }
    Ok(b.build())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn the_public_roots_are_loaded() {
        assert!(PUBLIC_ROOTS.len() > 100, "{}", PUBLIC_ROOTS.len());
    }
}
