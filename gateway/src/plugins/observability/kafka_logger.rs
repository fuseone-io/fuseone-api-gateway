// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `kafka-logger`: sends log entries in batches to a Kafka topic, as APISIX
//! 3.21's kafka-logger does: one message per batch (an object for batches of
//! one, else an array), the configured key, partitions picked as
//! lua-resty-kafka does (CRC32 of the key, else in turn), SASL (PLAIN,
//! SCRAM-SHA-256/512) and TLS.
//!
//! Differences: messages use the current Produce API (record batches), so
//! Kafka 4 works too (lua-resty-kafka's v0-v2 are gone from it); `api_version`
//! and the `producer_*` settings are accepted and unused (the batch
//! processor batches already); writes wait for all in-sync replicas
//! (`required_acks: -1`) whatever `required_acks` says; the topic must exist.

use super::batch::{Backlog, BatchConf, Batcher, Sink, SinkFuture};
use super::logger::Logger;
use super::BatchedLogger;
use crate::plugins::{invalid, BuildError};
use rskafka::client::partition::{Compression, PartitionClient, UnknownTopicHandling};
use rskafka::client::{Client, ClientBuilder, Credentials, SaslConfig};
use rskafka::record::Record;
use serde_json::Value;
use std::collections::{BTreeMap, HashMap};
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::Arc;
use std::time::{Duration, Instant};

const NAME: &str = "kafka-logger";
static BACKLOG: Backlog = Backlog::new();

/// lua-resty-kafka's default partitioner: CRC32 of the key, or the request
/// counter, modulo the number of partitions.
fn partition(key: Option<&str>, counter: u64, partitions: usize) -> usize {
    let id = match key {
        Some(k) => crc32fast::hash(k.as_bytes()) as u64,
        None => counter,
    };
    (id % partitions as u64) as usize
}

/// The message of a batch: the entry alone (a string as is) when batches
/// hold one, else a JSON array.
pub(super) fn message(entries: &[Value], batch_max_size: usize) -> String {
    if batch_max_size == 1 {
        return match entries.first() {
            Some(Value::String(s)) => s.clone(),
            Some(v) => v.to_string(),
            None => String::new(),
        };
    }
    Value::from(entries.to_vec()).to_string()
}

fn now() -> rskafka::chrono::DateTime<rskafka::chrono::Utc> {
    let ms = std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .map(|d| d.as_millis() as i64)
        .unwrap_or_default();
    rskafka::chrono::DateTime::from_timestamp_millis(ms).unwrap_or_default()
}

/// Accepts any certificate: `tls.verify: false` (APISIX's default).
#[derive(Debug)]
struct NoVerify(Arc<rustls::crypto::CryptoProvider>);

impl rustls::client::danger::ServerCertVerifier for NoVerify {
    fn verify_server_cert(
        &self,
        _: &rustls::pki_types::CertificateDer<'_>,
        _: &[rustls::pki_types::CertificateDer<'_>],
        _: &rustls::pki_types::ServerName<'_>,
        _: &[u8],
        _: rustls::pki_types::UnixTime,
    ) -> Result<rustls::client::danger::ServerCertVerified, rustls::Error> {
        Ok(rustls::client::danger::ServerCertVerified::assertion())
    }
    fn verify_tls12_signature(
        &self,
        message: &[u8],
        cert: &rustls::pki_types::CertificateDer<'_>,
        dss: &rustls::DigitallySignedStruct,
    ) -> Result<rustls::client::danger::HandshakeSignatureValid, rustls::Error> {
        rustls::crypto::verify_tls12_signature(
            message,
            cert,
            dss,
            &self.0.signature_verification_algorithms,
        )
    }
    fn verify_tls13_signature(
        &self,
        message: &[u8],
        cert: &rustls::pki_types::CertificateDer<'_>,
        dss: &rustls::DigitallySignedStruct,
    ) -> Result<rustls::client::danger::HandshakeSignatureValid, rustls::Error> {
        rustls::crypto::verify_tls13_signature(
            message,
            cert,
            dss,
            &self.0.signature_verification_algorithms,
        )
    }
    fn supported_verify_schemes(&self) -> Vec<rustls::SignatureScheme> {
        self.0.signature_verification_algorithms.supported_schemes()
    }
}

/// rustls with ring, already in the build through reqwest: classical key
/// exchange (X25519, P-256). rustls's post-quantum groups need aws-lc-rs, a
/// second C crypto library; JVM brokers rarely offer them yet anyway.
#[allow(deprecated)]
fn tls_config(verify: bool) -> Result<Arc<rustls::ClientConfig>, String> {
    let provider = Arc::new(rustls::crypto::ring::default_provider());
    let builder = rustls::ClientConfig::builder_with_provider(provider.clone())
        .with_safe_default_protocol_versions()
        .map_err(|e| e.to_string())?;
    let config = if verify {
        let roots =
            rustls::RootCertStore::from_iter(webpki_roots::TLS_SERVER_ROOTS.iter().cloned());
        builder.with_root_certificates(roots).with_no_client_auth()
    } else {
        builder
            .dangerous()
            .with_custom_certificate_verifier(Arc::new(NoVerify(provider)))
            .with_no_client_auth()
    };
    Ok(Arc::new(config))
}

/// A connection to the cluster, with what it knows of the topic.
struct Cluster {
    client: Client,
    partitions: Vec<i32>,
    fetched: Instant,
    clients: HashMap<i32, Arc<PartitionClient>>,
}

struct KafkaSink {
    brokers: Vec<String>,
    topic: String,
    key: Option<String>,
    sasl: Option<SaslConfig>,
    tls: Option<bool>,
    timeout: Duration,
    refresh: Duration,
    /// The deprecated `broker_list`, for error messages as APISIX writes them.
    broker_list: String,
    cluster: tokio::sync::Mutex<Option<Cluster>>,
    counter: AtomicU64,
}

impl KafkaSink {
    async fn connect(&self) -> Result<Client, String> {
        let mut b = ClientBuilder::new(self.brokers.clone()).client_id("fuseone-gw");
        if let Some(sasl) = &self.sasl {
            b = b.sasl_config(sasl.clone());
        }
        if let Some(verify) = self.tls {
            b = b.tls_config(tls_config(verify)?);
        }
        b.build().await.map_err(|e| e.to_string())
    }

    async fn produce(&self, data: String) -> Result<(), String> {
        let mut guard = self.cluster.lock().await;
        let stale = guard
            .as_ref()
            .is_none_or(|c| c.fetched.elapsed() >= self.refresh);
        if stale {
            let client = match guard.take() {
                Some(c) => c.client,
                None => self.connect().await?,
            };
            let topics = client.list_topics().await.map_err(|e| e.to_string())?;
            let partitions: Vec<i32> = topics
                .into_iter()
                .find(|t| t.name == self.topic)
                .map(|t| t.partitions.into_iter().collect())
                .ok_or_else(|| format!("not found topic {}", self.topic))?;
            if partitions.is_empty() {
                return Err(format!("topic {} has no partitions", self.topic));
            }
            *guard = Some(Cluster {
                client,
                partitions,
                fetched: Instant::now(),
                clients: HashMap::new(),
            });
        }
        let cluster = guard.as_mut().expect("connected above");
        let n = cluster.partitions.len();
        let id = cluster.partitions[partition(
            self.key.as_deref(),
            self.counter.fetch_add(1, Ordering::Relaxed),
            n,
        )];
        let pc = match cluster.clients.get(&id) {
            Some(pc) => pc.clone(),
            None => {
                let pc = Arc::new(
                    cluster
                        .client
                        .partition_client(self.topic.clone(), id, UnknownTopicHandling::Error)
                        .await
                        .map_err(|e| e.to_string())?,
                );
                cluster.clients.insert(id, pc.clone());
                pc
            }
        };
        let record = Record {
            key: self.key.as_ref().map(|k| k.as_bytes().to_vec()),
            value: Some(data.into_bytes()),
            headers: BTreeMap::new(),
            timestamp: now(),
        };
        let result = pc
            .produce(vec![record], Compression::NoCompression)
            .await
            .map(|_| ())
            .map_err(|e| e.to_string());
        if result.is_err() {
            // reconnect and read the metadata again next time
            *guard = None;
        }
        result
    }
}

impl Sink for KafkaSink {
    fn send<'a>(&'a self, entries: &'a [Value], batch_max_size: usize) -> SinkFuture<'a> {
        let data = message(entries, batch_max_size);
        Box::pin(async move {
            let fail = |e: String| {
                format!(
                    "failed to send data to Kafka topic: {e}, brokers: {}",
                    self.broker_list
                )
            };
            match tokio::time::timeout(self.timeout, self.produce(data)).await {
                Ok(r) => r.map_err(fail),
                Err(_) => Err(fail("timeout".into())),
            }
        })
    }
}

fn port(v: &Value) -> Option<u16> {
    v.as_i64()
        .and_then(|p| u16::try_from(p).ok())
        .filter(|p| *p >= 1)
}

/// The configuration's JSON Schema: its own fields, the logger's and the
/// batch's.
pub(crate) fn schema() -> Value {
    let port = serde_json::json!({"type": "integer", "minimum": 1, "maximum": 65535});
    let own = serde_json::json!({
        "type": "object",
        "properties": {
            "brokers": {
                "type": "array",
                "minItems": 1,
                "items": {
                    "type": "object",
                    "properties": {
                        "host": {"type": "string"},
                        "port": port,
                        "sasl_config": {
                            "type": "object",
                            "properties": {
                                "mechanism": {
                                    "type": "string",
                                    "enum": ["PLAIN", "SCRAM-SHA-256", "SCRAM-SHA-512"],
                                    "default": "PLAIN"
                                },
                                "user": {"type": "string"},
                                "password": {"type": "string"}
                            },
                            "required": ["user", "password"]
                        }
                    },
                    "required": ["host", "port"]
                }
            },
            "broker_list": {"type": "object", "minProperties": 1, "additionalProperties": port},
            "kafka_topic": {"type": "string"},
            "key": {"type": "string"},
            "timeout": {"type": "integer", "minimum": 1, "default": 3},
            "meta_refresh_interval": {"type": "integer", "minimum": 1, "default": 30},
            "cluster_name": {"type": "integer", "minimum": 1, "default": 1},
            "producer_batch_num": {"type": "integer", "minimum": 1, "default": 200},
            "producer_batch_size": {"type": "integer", "minimum": 0, "default": 1048576},
            "producer_max_buffering": {"type": "integer", "minimum": 1, "default": 50000},
            "producer_time_linger": {"type": "integer", "minimum": 1, "default": 1},
            "required_acks": {"type": "integer", "enum": [1, -1], "default": 1},
            "api_version": {"type": "integer", "minimum": 0, "maximum": 2, "default": 1},
            "producer_type": {"type": "string", "enum": ["async", "sync"], "default": "async"},
            "meta_format": {"type": "string", "enum": ["default", "origin"], "default": "default"},
            "tls": {
                "type": "object",
                "properties": {"verify": {"type": "boolean", "default": false}}
            }
        },
        "required": ["kafka_topic"]
    });
    crate::plugins::schema::merged([own, super::logger::schema(), super::batch::schema()])
}

pub struct KafkaLogger;

impl KafkaLogger {
    pub fn from_conf(conf: &Value) -> Result<BatchedLogger, BuildError> {
        let bad = |m: String| invalid(NAME, m);
        let mut brokers = Vec::new();
        let mut sasl = None;
        match conf.get("brokers") {
            None | Some(Value::Null) => {}
            Some(Value::Array(list)) if !list.is_empty() => {
                for b in list {
                    let host = b["host"]
                        .as_str()
                        .ok_or_else(|| bad("brokers[].host is required".into()))?;
                    let port = port(&b["port"])
                        .ok_or_else(|| bad("brokers[].port must be 1 to 65535".into()))?;
                    brokers.push(format!("{host}:{port}"));
                    if let Some(s) = b.get("sasl_config").filter(|s| !s.is_null()) {
                        let (Some(user), Some(password)) =
                            (s["user"].as_str(), s["password"].as_str())
                        else {
                            return Err(bad("sasl_config needs user and password".into()));
                        };
                        let creds = Credentials::new(user.to_string(), password.to_string());
                        // lua-resty-kafka takes the SASL settings of the first broker
                        sasl.get_or_insert(match s["mechanism"].as_str().unwrap_or("PLAIN") {
                            "PLAIN" => SaslConfig::Plain(creds),
                            "SCRAM-SHA-256" => SaslConfig::ScramSha256(creds),
                            "SCRAM-SHA-512" => SaslConfig::ScramSha512(creds),
                            m => {
                                return Err(bad(format!(
                                    "sasl mechanism {m:?} is not PLAIN or SCRAM-SHA-256/512"
                                )))
                            }
                        });
                    }
                }
            }
            Some(_) => return Err(bad("brokers must be a non-empty array".into())),
        }
        let broker_list = match conf.get("broker_list") {
            None | Some(Value::Null) => "null".to_string(),
            Some(v @ Value::Object(m)) if !m.is_empty() => {
                for (host, p) in m {
                    let p = port(p)
                        .ok_or_else(|| bad("broker_list ports must be 1 to 65535".into()))?;
                    brokers.push(format!("{host}:{p}"));
                }
                v.to_string()
            }
            Some(_) => return Err(bad("broker_list must be a non-empty object".into())),
        };
        if brokers.is_empty() {
            return Err(bad("brokers or broker_list is required".into()));
        }
        let topic = conf["kafka_topic"]
            .as_str()
            .ok_or_else(|| bad("kafka_topic is required".into()))?
            .to_string();
        let key = match conf.get("key") {
            None | Some(Value::Null) => None,
            Some(Value::String(k)) => Some(k.clone()),
            Some(_) => return Err(bad("key must be a string".into())),
        };
        let int = |k: &str, default: i64, min: i64| -> Result<i64, BuildError> {
            match conf.get(k) {
                None | Some(Value::Null) => Ok(default),
                Some(v) => v
                    .as_i64()
                    .filter(|n| *n >= min)
                    .ok_or_else(|| bad(format!("{k} must be an integer of at least {min}"))),
            }
        };
        let one_of = |k: &str, allowed: &[&str]| -> Result<String, BuildError> {
            match conf.get(k) {
                None | Some(Value::Null) => Ok(allowed[0].to_string()),
                Some(Value::String(s)) if allowed.contains(&s.as_str()) => Ok(s.clone()),
                Some(v) => Err(bad(format!("{k} {v} is not one of {allowed:?}"))),
            }
        };
        let timeout = int("timeout", 3, 1)?;
        let refresh = int("meta_refresh_interval", 30, 1)?;
        for (k, default, min) in [
            ("cluster_name", 1, 1),
            ("producer_batch_num", 200, 1),
            ("producer_batch_size", 1048576, 0),
            ("producer_max_buffering", 50000, 1),
            ("producer_time_linger", 1, 1),
        ] {
            int(k, default, min)?;
        }
        if !matches!(int("required_acks", 1, -1)?, 1 | -1) {
            return Err(bad("required_acks must be 1 or -1".into()));
        }
        if !matches!(int("api_version", 1, 0)?, 0..=2) {
            return Err(bad("api_version must be 0, 1 or 2".into()));
        }
        one_of("producer_type", &["async", "sync"])?;
        let original = one_of("meta_format", &["default", "origin"])? == "origin";
        let tls = match conf.get("tls") {
            None | Some(Value::Null) => None,
            Some(Value::Object(t)) => Some(match t.get("verify") {
                None | Some(Value::Null) => false,
                Some(Value::Bool(b)) => *b,
                Some(_) => return Err(bad("tls.verify must be a boolean".into())),
            }),
            Some(_) => return Err(bad("tls must be an object".into())),
        };
        Ok(BatchedLogger {
            name: NAME,
            priority: 403,
            logger: Logger::from_conf(NAME, conf)?,
            batcher: Batcher::new(
                BatchConf::from_conf(NAME, "kafka logger", conf)?,
                Arc::new(KafkaSink {
                    brokers,
                    topic,
                    key,
                    sasl,
                    tls,
                    timeout: Duration::from_secs(timeout as u64),
                    refresh: Duration::from_secs(refresh as u64),
                    broker_list,
                    cluster: tokio::sync::Mutex::new(None),
                    counter: AtomicU64::new(0),
                }),
                &BACKLOG,
            ),
            original,
            envelope: None,
        })
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    #[test]
    fn partitions_as_lua_resty_kafka() {
        // ngx.crc32_long("user-1"), measured in OpenResty
        assert_eq!(crc32fast::hash(b"user-1"), 2116437524);
        assert_eq!(
            partition(Some("user-1"), 9, 3),
            (2116437524u64 % 3) as usize
        );
        assert_eq!(
            (0..6).map(|c| partition(None, c, 3)).collect::<Vec<_>>(),
            [0, 1, 2, 0, 1, 2]
        );
    }

    #[test]
    fn a_message_is_the_entry_or_an_array() {
        assert_eq!(message(&[json!({"a": 1})], 1), r#"{"a":1}"#);
        assert_eq!(
            message(&[json!("GET / HTTP/1.1\r\n\r\n")], 1),
            "GET / HTTP/1.1\r\n\r\n"
        );
        assert_eq!(message(&[json!({"a": 1})], 2), r#"[{"a":1}]"#);
        assert_eq!(message(&[json!("x"), json!("y")], 5), r#"["x","y"]"#);
    }

    #[test]
    fn configuration() {
        let ok = json!({"brokers": [{"host": "k", "port": 9092,
            "sasl_config": {"mechanism": "SCRAM-SHA-512", "user": "u", "password": "p"}}],
            "kafka_topic": "t", "key": "k", "meta_format": "origin", "tls": {"verify": true}});
        assert!(KafkaLogger::from_conf(&ok).is_ok());
        assert!(
            KafkaLogger::from_conf(&json!({"broker_list": {"k": 9092}, "kafka_topic": "t"}))
                .is_ok()
        );
        for bad in [
            json!({"kafka_topic": "t"}),
            json!({"brokers": [], "kafka_topic": "t"}),
            json!({"brokers": [{"host": "k", "port": 0}], "kafka_topic": "t"}),
            json!({"brokers": [{"host": "k", "port": 1}]}),
            json!({"broker_list": {"k": 9092}, "kafka_topic": "t", "required_acks": 0}),
            json!({"broker_list": {"k": 9092}, "kafka_topic": "t", "meta_format": "raw"}),
            json!({"broker_list": {"k": 9092}, "kafka_topic": "t", "producer_type": "x"}),
            json!({"broker_list": {"k": 9092}, "kafka_topic": "t", "api_version": 3}),
            json!({"brokers": [{"host": "k", "port": 1, "sasl_config": {"user": "u"}}], "kafka_topic": "t"}),
            json!({"brokers": [{"host": "k", "port": 1, "sasl_config": {"mechanism": "GSSAPI",
                "user": "u", "password": "p"}}], "kafka_topic": "t"}),
        ] {
            assert!(KafkaLogger::from_conf(&bad).is_err(), "{bad}");
        }
    }

    #[test]
    fn tls_configs_build() {
        assert!(tls_config(true).is_ok());
        assert!(tls_config(false).is_ok());
    }
}
