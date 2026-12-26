// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

use fuseone_gw::plugins::{
    transform::data_masking::DataMasking, Plugin, PluginCtx, RequestInfo, ResponseHeader,
};
use serde_json::{json, Value};

fn apply(path: &str, encoding: Option<&str>, input: &[u8]) -> Value {
    let plugin = DataMasking::from_conf(&json!({"rules":[{"path":path}]})).unwrap();
    let req = RequestInfo {
        method: "GET",
        path: "/items",
        query: None,
        host: "api.example.com",
        headers: &Default::default(),
        client_ip: "127.0.0.1",
        https: false,
        http10: false,
        route_id: "items",
        service_id: None,
    };
    let mut ctx = PluginCtx::default();
    let mut resp = ResponseHeader::build(200, None).unwrap();
    resp.insert_header("content-type", "application/json")
        .unwrap();
    resp.insert_header("content-length", input.len().to_string())
        .unwrap();
    if let Some(e) = encoding {
        resp.insert_header("content-encoding", e.to_string())
            .unwrap();
    }
    assert!(plugin.header_filter(&req, &mut resp, &mut ctx).is_some());
    let mut body = input.to_vec();
    plugin.body_filter(&mut body, &mut ctx);
    assert!(!resp.headers.contains_key("content-encoding"));
    assert!(!resp.headers.contains_key("content-length"));
    serde_json::from_slice(&body).expect("masked response must be readable JSON")
}

#[test]
fn root_values() {
    assert_eq!(
        apply("$[*]", None, br#"["one","two"]"#),
        json!(["***", "***"])
    );
}

#[test]
fn root_objects() {
    let input = br#"[{"alias":"a","id":1},{"id":2},{"alias":"b","id":3}]"#;
    assert_eq!(
        apply("$[*].alias", None, input),
        json!([{"alias":"***","id":1},{"id":2},{"alias":"***","id":3}])
    );
}

#[test]
fn nested_array_control() {
    assert_eq!(
        apply(
            "$.items[*].alias",
            None,
            br#"{"items":[{"alias":"a","id":1}]}"#
        ),
        json!({"items":[{"alias":"***","id":1}]})
    );
}

#[test]
fn gzip_control() {
    use flate2::{write::GzEncoder, Compression};
    use std::io::Write;
    let mut gzip = GzEncoder::new(Vec::new(), Compression::default());
    gzip.write_all(br#"{"alias":"example","id":42}"#).unwrap();
    assert_eq!(
        apply("$.alias", Some("gzip"), &gzip.finish().unwrap()),
        json!({"alias":"***","id":42})
    );
}

#[test]
fn brotli_response() {
    // Node zlib.brotliCompressSync on the same JSON as gzip_control.
    let br = [
        11, 13, 128, 123, 34, 97, 108, 105, 97, 115, 34, 58, 34, 101, 120, 97, 109, 112, 108, 101,
        34, 44, 34, 105, 100, 34, 58, 52, 50, 125, 3,
    ];
    assert_eq!(
        apply("$.alias", Some("br"), &br),
        json!({"alias":"***","id":42})
    );
}

#[test]
fn deflate_response() {
    use flate2::{write::ZlibEncoder, Compression};
    use std::io::Write;
    let mut zlib = ZlibEncoder::new(Vec::new(), Compression::default());
    zlib.write_all(br#"{"alias":"example","id":42}"#).unwrap();
    assert_eq!(
        apply("$.alias", Some("deflate"), &zlib.finish().unwrap()),
        json!({"alias":"***","id":42})
    );
}
