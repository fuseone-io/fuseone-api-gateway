// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! Downstream TLS: certificates chosen per handshake from the SNI, with the
//! same matching rules as APISIX, and the post-quantum hybrid key exchange
//! X25519MLKEM768 preferred over classical groups.

use crate::config::Ssl;
use crate::metrics::metrics;
use crate::provider::Store;
use async_trait::async_trait;
use foreign_types::ForeignTypeRef;
use openssl::pkey::{PKey, Private};
use openssl::ssl::{NameType, SslRef};
use openssl::x509::X509;
use pingora::listeners::TlsAccept;
use pingora::tls::ext::{ssl_add_chain_cert, ssl_use_certificate, ssl_use_private_key};
use std::any::Any;
use std::collections::HashMap;
use std::path::Path;
use std::sync::Arc;

/// Key exchange groups in OpenSSL 3.5 tuple syntax. The hybrid post-quantum
/// group (ML-KEM-768 with X25519) forms the first tuple, so the server picks
/// it whenever the client supports it, asking for its key share with a
/// HelloRetryRequest if the client led with a classical one. Clients without
/// it get the classical groups of the second tuple.
pub const DEFAULT_GROUPS: &str = "X25519MLKEM768/X25519:P-256:P-384";

/// A certificate chain (leaf first) and its private key.
pub struct CertKey {
    pub chain: Vec<X509>,
    pub key: PKey<Private>,
}

/// Certificates by SNI.
#[derive(Default)]
pub struct CertStore {
    exact: HashMap<String, Arc<CertKey>>,
    /// `*.example.com` stored as `example.com`
    wildcard: HashMap<String, Arc<CertKey>>,
    any: Option<Arc<CertKey>>,
}

/// Lowercase, without a trailing dot.
pub fn normalize_sni(sni: &str) -> String {
    sni.trim_end_matches('.').to_ascii_lowercase()
}

impl CertStore {
    /// The certificate for an SNI, as APISIX matches it: exact name first,
    /// then `*.parent` (one label only), then `*`.
    pub fn lookup(&self, sni: &str) -> Option<&Arc<CertKey>> {
        self.exact
            .get(sni)
            .or_else(|| {
                let (_, parent) = sni.split_once('.')?;
                self.wildcard.get(parent)
            })
            .or(self.any.as_ref())
    }

    fn insert(&mut self, sni: &str, cert: &Arc<CertKey>) -> bool {
        let slot = if sni == "*" {
            if self.any.is_some() {
                return false;
            }
            self.any = Some(cert.clone());
            return true;
        } else if let Some(parent) = sni.strip_prefix("*.") {
            self.wildcard.entry(parent.to_string())
        } else {
            self.exact.entry(sni.to_string())
        };
        match slot {
            std::collections::hash_map::Entry::Occupied(_) => false,
            std::collections::hash_map::Entry::Vacant(v) => {
                v.insert(cert.clone());
                true
            }
        }
    }

    pub fn is_empty(&self) -> bool {
        self.exact.is_empty() && self.wildcard.is_empty() && self.any.is_none()
    }

    /// Builds the store from `ssls`; entries that cannot be served are
    /// skipped with a warning.
    pub fn compile(ssls: &[Ssl], warnings: &mut Vec<String>) -> CertStore {
        let mut store = CertStore::default();
        for ssl in ssls {
            if ssl.status == Some(0) || ssl.kind.as_deref().is_some_and(|k| k != "server") {
                continue;
            }
            let cert = match parse(ssl) {
                Ok(c) => Arc::new(c),
                Err(e) => {
                    warnings.push(format!("ssl {}: {e}", ssl.id));
                    continue;
                }
            };
            for sni in ssl.all_snis() {
                let sni = normalize_sni(&sni);
                if !store.insert(&sni, &cert) {
                    warnings.push(format!(
                        "ssl {}: SNI {sni} already has a certificate, keeping the first",
                        ssl.id
                    ));
                }
            }
        }
        store
    }
}

/// Parses and checks one `ssls` entry.
fn parse(ssl: &Ssl) -> Result<CertKey, String> {
    if ssl.client.as_ref().is_some_and(|c| !c.is_null()) {
        return Err("client verification (mTLS) is not supported yet; not served".into());
    }
    if ssl.all_snis().is_empty() {
        return Err("no SNI".into());
    }
    let (Some(cert), Some(key)) = (&ssl.cert, &ssl.key) else {
        return Err("certificate or key missing".into());
    };
    if !key.trim_start().starts_with("---") {
        return Err("the key is not PEM (encrypted with the APISIX keyring?)".into());
    }
    let chain = X509::stack_from_pem(cert.as_bytes()).map_err(|e| format!("certificate: {e}"))?;
    let leaf = chain.first().ok_or("empty certificate")?;
    let key = PKey::private_key_from_pem(key.as_bytes()).map_err(|e| format!("key: {e}"))?;
    let public = leaf.public_key().map_err(|e| e.to_string())?;
    if !public.public_eq(&key) {
        return Err("the key does not match the certificate".into());
    }
    Ok(CertKey { chain, key })
}

/// DNS subject alternative names of a certificate, or its CN without them.
fn names(cert_pem: &str) -> Vec<String> {
    let Ok(cert) = X509::from_pem(cert_pem.as_bytes()) else {
        return Vec::new();
    };
    let sans: Vec<String> = cert
        .subject_alt_names()
        .map(|names| {
            names
                .iter()
                .filter_map(|n| n.dnsname().map(str::to_string))
                .collect()
        })
        .unwrap_or_default();
    if !sans.is_empty() {
        return sans;
    }
    cert.subject_name()
        .entries_by_nid(openssl::nid::Nid::COMMONNAME)
        .filter_map(|e| e.data().to_string().ok())
        .collect()
}

/// Reads `<name>.crt` and `<name>.key` pairs from `dir`. The SNIs of each
/// certificate are its DNS subject alternative names (or its CN).
pub fn load_dir(dir: &Path) -> Result<Vec<Ssl>, String> {
    let entries = std::fs::read_dir(dir).map_err(|e| format!("{}: {e}", dir.display()))?;
    let mut crts: Vec<_> = entries
        .filter_map(Result::ok)
        .map(|e| e.path())
        .filter(|p| p.extension().is_some_and(|x| x == "crt"))
        .collect();
    crts.sort();
    let mut out = Vec::new();
    for crt in crts {
        let stem = crt
            .file_stem()
            .map(|s| s.to_string_lossy().into_owned())
            .unwrap_or_default();
        let cert = std::fs::read_to_string(&crt).map_err(|e| format!("{}: {e}", crt.display()))?;
        // A missing key leaves `key` empty: compile() reports it.
        let key = std::fs::read_to_string(crt.with_extension("key")).ok();
        out.push(Ssl {
            id: format!("file:{stem}"),
            snis: names(&cert),
            cert: Some(cert),
            key,
            ..Default::default()
        });
    }
    Ok(out)
}

/// Chooses the certificate during each handshake from the configuration
/// being served, so certificate changes apply without a restart.
pub struct CertResolver {
    pub store: Store,
    /// SNI assumed for clients that send none (APISIX `fallback_sni`).
    pub fallback_sni: Option<String>,
}

/// Name of the key exchange group negotiated on `ssl` (OpenSSL 3.2+).
pub fn negotiated_group(ssl: &SslRef) -> Option<String> {
    // SAFETY: `ssl` is a live SSL object; OpenSSL returns a static string or null.
    let name = unsafe { openssl_sys::SSL_get0_group_name(ssl.as_ptr()) };
    if name.is_null() {
        return None;
    }
    // SAFETY: non-null, NUL-terminated, owned by OpenSSL for the process lifetime.
    let name = unsafe { std::ffi::CStr::from_ptr(name) };
    Some(name.to_string_lossy().into_owned())
}

#[async_trait]
impl TlsAccept for CertResolver {
    async fn certificate_callback(&self, ssl: &mut SslRef) {
        let sni = ssl
            .servername(NameType::HOST_NAME)
            .map(normalize_sni)
            .or_else(|| self.fallback_sni.clone());
        let Some(sni) = sni else {
            metrics()
                .tls_sni_misses
                .with_label_values(&["no_sni"])
                .inc();
            return;
        };
        let cfg = self.store.load();
        let Some(cert) = cfg.tls.lookup(&sni) else {
            // No certificate: OpenSSL aborts the handshake.
            metrics()
                .tls_sni_misses
                .with_label_values(&["unknown_sni"])
                .inc();
            return;
        };
        let applied = ssl_use_certificate(ssl, &cert.chain[0])
            .and_then(|_| ssl_use_private_key(ssl, &cert.key))
            .and_then(|_| {
                cert.chain[1..]
                    .iter()
                    .try_for_each(|c| ssl_add_chain_cert(ssl, c))
            });
        if let Err(e) = applied {
            log::error!("TLS certificate for {sni}: {e}");
        }
    }

    async fn handshake_complete_callback(
        &self,
        ssl: &SslRef,
    ) -> Option<Arc<dyn Any + Send + Sync>> {
        let group = negotiated_group(ssl).unwrap_or_default();
        metrics()
            .tls_handshakes
            .with_label_values(&[ssl.version_str(), &group])
            .inc();
        None
    }
}

/// Self-signed certificates for tests.
#[doc(hidden)]
pub mod testcert {
    use openssl::asn1::Asn1Time;
    use openssl::bn::BigNum;
    use openssl::ec::{EcGroup, EcKey};
    use openssl::hash::MessageDigest;
    use openssl::nid::Nid;
    use openssl::pkey::PKey;
    use openssl::x509::extension::SubjectAlternativeName;
    use openssl::x509::{X509NameBuilder, X509};

    /// A P-256 certificate for `names` (first one is the CN): (cert PEM, key PEM).
    pub fn self_signed(names: &[&str]) -> (String, String) {
        let group = EcGroup::from_curve_name(Nid::X9_62_PRIME256V1).unwrap();
        let key = PKey::from_ec_key(EcKey::generate(&group).unwrap()).unwrap();
        let mut name = X509NameBuilder::new().unwrap();
        name.append_entry_by_text("CN", names[0]).unwrap();
        let name = name.build();
        let mut b = X509::builder().unwrap();
        b.set_version(2).unwrap();
        b.set_serial_number(&BigNum::from_u32(1).unwrap().to_asn1_integer().unwrap())
            .unwrap();
        b.set_subject_name(&name).unwrap();
        b.set_issuer_name(&name).unwrap();
        b.set_pubkey(&key).unwrap();
        b.set_not_before(&Asn1Time::days_from_now(0).unwrap())
            .unwrap();
        b.set_not_after(&Asn1Time::days_from_now(30).unwrap())
            .unwrap();
        let mut san = SubjectAlternativeName::new();
        for n in names {
            san.dns(n);
        }
        let san = san.build(&b.x509v3_context(None, None)).unwrap();
        b.append_extension(san).unwrap();
        b.sign(&key, MessageDigest::sha256()).unwrap();
        let cert = String::from_utf8(b.build().to_pem().unwrap()).unwrap();
        let key = String::from_utf8(key.private_key_to_pem_pkcs8().unwrap()).unwrap();
        (cert, key)
    }
}

#[cfg(test)]
mod tests {
    use super::testcert::self_signed;
    use super::*;

    fn ssl(id: &str, names: &[&str], snis: &[&str]) -> Ssl {
        let (cert, key) = self_signed(names);
        Ssl {
            id: id.into(),
            cert: Some(cert),
            key: Some(key),
            snis: snis.iter().map(|s| s.to_string()).collect(),
            ..Default::default()
        }
    }

    fn cn(c: &CertKey) -> String {
        let leaf = &c.chain[0];
        let e = leaf.subject_name().entries().next().unwrap();
        e.data().to_string().unwrap()
    }

    fn served(store: &CertStore, sni: &str) -> Option<String> {
        store.lookup(sni).map(|c| cn(c))
    }

    #[test]
    fn matches_like_apisix() {
        let mut w = Vec::new();
        let store = CertStore::compile(
            &[
                ssl("1", &["api.example.com"], &["api.example.com"]),
                ssl("2", &["*.example.com"], &["*.example.com"]),
                ssl("3", &["fallback"], &["*"]),
            ],
            &mut w,
        );
        assert!(w.is_empty(), "{w:?}");
        assert_eq!(
            served(&store, "api.example.com").as_deref(),
            Some("api.example.com")
        );
        assert_eq!(
            served(&store, "web.example.com").as_deref(),
            Some("*.example.com")
        );
        // one label only, and the bare domain is not covered by the wildcard
        assert_eq!(
            served(&store, "a.b.example.com").as_deref(),
            Some("fallback")
        );
        assert_eq!(served(&store, "example.com").as_deref(), Some("fallback"));
        assert_eq!(served(&store, "other.org").as_deref(), Some("fallback"));
    }

    #[test]
    fn unknown_sni_without_catch_all() {
        let store = CertStore::compile(&[ssl("1", &["a.test"], &["a.test"])], &mut Vec::new());
        assert!(store.lookup("b.test").is_none());
        assert_eq!(normalize_sni("A.Test."), "a.test");
    }

    #[test]
    fn skips_what_cannot_be_served_safely() {
        let (_, other_key) = self_signed(&["x"]);
        let mut mismatched = ssl("mismatch", &["m.test"], &["m.test"]);
        mismatched.key = Some(other_key);
        let mut disabled = ssl("off", &["d.test"], &["d.test"]);
        disabled.status = Some(0);
        let mut client = ssl("client", &["c.test"], &["c.test"]);
        client.kind = Some("client".into());
        let mut mtls = ssl("mtls", &["t.test"], &["t.test"]);
        mtls.client = Some(serde_json::json!({"ca": "-----BEGIN CERTIFICATE-----"}));
        let mut encrypted = ssl("enc", &["e.test"], &["e.test"]);
        encrypted.key = Some("c29tZSBjaXBoZXJ0ZXh0".into());
        let no_sni = ssl("nosni", &["n.test"], &[]);

        let mut w = Vec::new();
        let store = CertStore::compile(
            &[mismatched, disabled, client, mtls, encrypted, no_sni],
            &mut w,
        );
        assert!(store.is_empty());
        let all = w.join("\n");
        for id in ["mismatch", "mtls", "enc", "nosni"] {
            assert!(
                all.contains(&format!("ssl {id}")),
                "warning for {id}: {all}"
            );
        }
        assert!(all.contains("mTLS"));
    }

    #[test]
    fn first_certificate_wins_for_a_duplicate_sni() {
        let mut w = Vec::new();
        let store = CertStore::compile(
            &[
                ssl("1", &["first"], &["dup.test"]),
                ssl("2", &["second"], &["dup.test", "only2.test"]),
            ],
            &mut w,
        );
        assert_eq!(served(&store, "dup.test").as_deref(), Some("first"));
        assert_eq!(served(&store, "only2.test").as_deref(), Some("second"));
        assert!(w.iter().any(|m| m.contains("dup.test")));
    }

    #[test]
    fn loads_pairs_from_a_directory() {
        let dir = tempfile::tempdir().unwrap();
        let (cert, key) = self_signed(&["shop.test", "www.shop.test"]);
        std::fs::write(dir.path().join("shop.crt"), cert).unwrap();
        std::fs::write(dir.path().join("shop.key"), key).unwrap();
        let (orphan, _) = self_signed(&["orphan.test"]);
        std::fs::write(dir.path().join("orphan.crt"), orphan).unwrap();
        std::fs::write(dir.path().join("README"), "ignored").unwrap();

        let ssls = load_dir(dir.path()).unwrap();
        assert_eq!(ssls.len(), 2);
        let shop = ssls.iter().find(|s| s.id == "file:shop").unwrap();
        assert_eq!(shop.snis, vec!["shop.test", "www.shop.test"]);

        let mut w = Vec::new();
        let store = CertStore::compile(&ssls, &mut w);
        assert!(store.lookup("www.shop.test").is_some());
        assert!(store.lookup("orphan.test").is_none());
        assert!(w.iter().any(|m| m.contains("file:orphan")), "{w:?}");
    }

    #[test]
    fn missing_directory_is_an_error() {
        assert!(load_dir(Path::new("/nonexistent/certs")).is_err());
    }
}
