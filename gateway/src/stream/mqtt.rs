// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `mqtt-proxy`, as APISIX's stream plugin: reads the client's first MQTT
//! packet (CONNECT) before proxying, closes the connection when it is not
//! one or speaks another protocol name or level than the route's, and
//! takes the client id as the variable `mqtt_client_id`, which a `chash`
//! upstream can hash (`"hash_on": "vars", "key": "mqtt_client_id"`) so that
//! a client always reaches the same broker. A client id of zero length
//! leaves the variable unset: the upstream hashes the client's address.
//!
//! The parsing follows APISIX's, quirks included: the first byte may be
//! 16 to 32, and MQTT 5 properties are skipped.

use serde_json::Value;
use tokio::io::{AsyncRead, AsyncReadExt};

/// The plugin's configuration.
#[derive(Debug, Clone, PartialEq)]
pub struct Conf {
    pub protocol_name: String,
    pub protocol_level: i64,
}

impl Conf {
    pub fn from_conf(v: &Value) -> Result<Conf, String> {
        let bad = |why: &str| Err(format!("plugin mqtt-proxy: {why}"));
        let Some(o) = v.as_object() else {
            return bad("its configuration must be an object");
        };
        let protocol_name = match o.get("protocol_name") {
            None => "MQTT".to_string(),
            Some(Value::String(s)) => s.clone(),
            Some(_) => return bad("protocol_name must be a string"),
        };
        let protocol_level = match o.get("protocol_level") {
            Some(n) if n.is_i64() => n.as_i64().unwrap_or_default(),
            Some(_) => return bad("protocol_level must be an integer"),
            None => return bad("protocol_level is required"),
        };
        Ok(Conf {
            protocol_name,
            protocol_level,
        })
    }
}

/// A variable byte integer at `at`: its value and the count of bytes up
/// to its last one (APISIX's `decode_variable_byte_int`).
fn varint(data: &[u8], at: usize) -> Result<(usize, usize), String> {
    let mut len = 0;
    let mut multiplier = 1;
    let mut end = at;
    for i in at..at + 4 {
        let byte = *data.get(i).ok_or("packet cut short")?;
        end = i + 1;
        len += (byte & 127) as usize * multiplier;
        multiplier *= 128;
        if byte & 128 == 0 {
            break;
        }
    }
    Ok((len, end))
}

/// The length of the first packet, from its first five bytes.
pub fn packet_len(head: &[u8]) -> Result<usize, String> {
    let first = *head.first().ok_or("no data")?;
    if !(16..=32).contains(&first) {
        return Err(format!(
            "Received unexpected MQTT packet type+flags: {first}"
        ));
    }
    let (len, end) = varint(head, 1)?;
    Ok(end + len)
}

/// Checks the CONNECT packet against `conf`: the client id, `None` when it
/// is empty.
pub fn check(packet: &[u8], conf: &Conf) -> Result<Option<String>, String> {
    let byte = |i: usize| packet.get(i).copied().ok_or("packet cut short");
    packet_len(packet)?;
    // past what parse_msg_hdr read: the type byte and the length
    let mut at = varint(packet, 1)?.1;
    let name_len = byte(at)? as usize * 256 + byte(at + 1)? as usize;
    at += 2;
    // string.sub: what there is of it
    let name = &packet[at.min(packet.len())..(at + name_len).min(packet.len())];
    at += name_len;
    let level = packet.get(at).copied();
    at += 1;
    // control flags and keep alive
    at += 3;
    if level == Some(5) {
        let (props, end) = varint(packet, at)?;
        at = end + props;
    }
    let id_len = byte(at)? as usize * 256 + byte(at + 1)? as usize;
    at += 2;
    let expect = at + id_len;
    if expect > packet.len() {
        return Err(format!(
            "failed to parse mqtt request, expect len: {expect} but got {}",
            packet.len()
        ));
    }
    if name != conf.protocol_name.as_bytes() {
        return Err(format!(
            "expect protocol name: {}, but got {}",
            conf.protocol_name,
            String::from_utf8_lossy(name)
        ));
    }
    if let Some(level) = level {
        if i64::from(level) != conf.protocol_level {
            return Err(format!(
                "expect protocol level: {}, but got {level}",
                conf.protocol_level
            ));
        }
    }
    let id = &packet[at..expect];
    Ok((!id.is_empty()).then(|| String::from_utf8_lossy(id).into_owned()))
}

/// Reads the client's first packet into `buf` (which keeps it, to be sent
/// on) and checks it.
pub async fn read<S: AsyncRead + Unpin>(
    s: &mut S,
    buf: &mut Vec<u8>,
    conf: &Conf,
) -> Result<Option<String>, String> {
    fill(s, buf, 5).await?;
    let len = packet_len(&buf[..5])?;
    fill(s, buf, len).await?;
    check(&buf[..len], conf)
}

async fn fill<S: AsyncRead + Unpin>(s: &mut S, buf: &mut Vec<u8>, n: usize) -> Result<(), String> {
    while buf.len() < n {
        let mut chunk = vec![0u8; n - buf.len()];
        let got = s.read(&mut chunk).await.map_err(|e| e.to_string())?;
        if got == 0 {
            return Err("the client closed before its CONNECT packet".into());
        }
        buf.extend_from_slice(&chunk[..got]);
    }
    Ok(())
}

/// A CONNECT packet, for tests and the bench.
#[cfg(test)]
pub fn connect(name: &str, level: u8, client_id: &str, properties: &[u8]) -> Vec<u8> {
    let mut body = Vec::new();
    body.extend_from_slice(&(name.len() as u16).to_be_bytes());
    body.extend_from_slice(name.as_bytes());
    body.push(level);
    body.push(0x02); // clean session
    body.extend_from_slice(&60u16.to_be_bytes());
    if level == 5 {
        body.push(properties.len() as u8);
        body.extend_from_slice(properties);
    }
    body.extend_from_slice(&(client_id.len() as u16).to_be_bytes());
    body.extend_from_slice(client_id.as_bytes());
    let mut p = vec![0x10];
    let mut len = body.len();
    loop {
        let mut b = (len % 128) as u8;
        len /= 128;
        if len > 0 {
            b |= 128;
        }
        p.push(b);
        if len == 0 {
            break;
        }
    }
    p.extend(body);
    p
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    fn conf(level: i64) -> Conf {
        Conf {
            protocol_name: "MQTT".into(),
            protocol_level: level,
        }
    }

    #[test]
    fn connect_packets_give_their_client_id() {
        let p = connect("MQTT", 4, "sensor-7", &[]);
        assert_eq!(packet_len(&p[..5]).unwrap(), p.len());
        assert_eq!(check(&p, &conf(4)).unwrap().as_deref(), Some("sensor-7"));
        // MQTT 5: properties skipped
        let p = connect("MQTT", 5, "car-1", &[0x11, 0, 0, 0, 10]);
        assert_eq!(check(&p, &conf(5)).unwrap().as_deref(), Some("car-1"));
        // an empty client id: no variable, the address is hashed
        let p = connect("MQTT", 4, "", &[]);
        assert_eq!(check(&p, &conf(4)).unwrap(), None);
        // a long client id: a two-byte length
        let id = "x".repeat(300);
        let p = connect("MQTT", 4, &id, &[]);
        assert_eq!(packet_len(&p[..5]).unwrap(), p.len());
        assert_eq!(check(&p, &conf(4)).unwrap(), Some(id));
    }

    #[test]
    fn other_protocols_and_packets_are_refused() {
        let p = connect("MQTT", 4, "a", &[]);
        let e = check(&p, &conf(5)).unwrap_err();
        assert_eq!(e, "expect protocol level: 5, but got 4");
        let mut c = conf(3);
        c.protocol_name = "MQIsdp".into();
        assert_eq!(
            check(&connect("MQIsdp", 3, "a", &[]), &c)
                .unwrap()
                .as_deref(),
            Some("a")
        );
        assert!(check(&p, &c)
            .unwrap_err()
            .starts_with("expect protocol name: MQIsdp"));
        // not a CONNECT (an HTTP request, a PUBLISH)
        assert!(packet_len(b"GET /").unwrap_err().contains("type+flags: 71"));
        assert!(packet_len(&[0x30, 2, 0, 0, 0]).is_err());
        // a packet whose client id runs past its end
        let mut cut = connect("MQTT", 4, "abcdef", &[]);
        cut[1] -= 3;
        cut.truncate(cut.len() - 3);
        assert!(check(&cut, &conf(4)).unwrap_err().contains("expect len"));
    }

    #[tokio::test]
    async fn the_packet_read_stays_for_the_broker() {
        let mut p = connect("MQTT", 4, "dev", &[]);
        p.extend_from_slice(b"more");
        let mut src = &p[..];
        let mut buf = Vec::new();
        let id = read(&mut src, &mut buf, &conf(4)).await.unwrap();
        assert_eq!(id.as_deref(), Some("dev"));
        assert_eq!(buf, &p[..p.len() - 4], "no further than the packet");
        let mut short = &p[..3];
        let e = read(&mut short, &mut Vec::new(), &conf(4))
            .await
            .unwrap_err();
        assert!(e.contains("closed"), "{e}");
    }

    #[test]
    fn configuration() {
        assert_eq!(
            Conf::from_conf(&json!({"protocol_level": 4})).unwrap(),
            conf(4)
        );
        assert!(Conf::from_conf(&json!({})).is_err());
        assert!(Conf::from_conf(&json!({"protocol_level": "4"})).is_err());
        assert!(Conf::from_conf(&json!({"protocol_level": 4, "protocol_name": 1})).is_err());
    }
}
