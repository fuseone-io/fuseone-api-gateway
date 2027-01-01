// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! The Parquet file of the log store: its schema (version 2) and encoding.
//! Version 2 adds the WAF's verdict; version 1 files are read with none.
//!
//! Rows are sorted by time. Files are zstd-compressed, with statistics per
//! page and bloom filters on the columns looked up by value (trace, route,
//! consumer, client), so a reader skips the row groups that cannot match.
//! The writer properties follow fusescope-engine's log files.

use super::record::{hex_bytes, Record};
use arrow_array::builder::{
    FixedSizeBinaryBuilder, Float64Builder, StringBuilder, TimestampNanosecondBuilder,
    UInt16Builder, UInt64Builder,
};
use arrow_array::{Array, ArrayRef, RecordBatch};
use arrow_schema::{DataType, Field, Schema, SchemaRef, TimeUnit};
use parquet::arrow::ArrowWriter;
use parquet::basic::{Compression, ZstdLevel};
use parquet::file::metadata::{KeyValue, SortingColumn};
use parquet::file::properties::{EnabledStatistics, WriterProperties};
use parquet::schema::types::ColumnPath;
use std::sync::{Arc, OnceLock};

/// Version of the schema below.
pub const SCHEMA_VERSION: u32 = 4;

/// Rows per row group: the unit a reader skips by statistics and blooms.
const ROW_GROUP_ROWS: usize = 65_536;

/// Columns with a bloom filter.
const BLOOMS: &[&str] = &["trace_id", "route_id", "consumer", "client_ip"];

pub fn schema() -> SchemaRef {
    static SCHEMA: OnceLock<SchemaRef> = OnceLock::new();
    SCHEMA
        .get_or_init(|| {
            let utf8 = |name: &str, nullable| Field::new(name, DataType::Utf8, nullable);
            let fields = vec![
                Field::new(
                    "timestamp",
                    DataType::Timestamp(TimeUnit::Nanosecond, Some("UTC".into())),
                    false,
                ),
                Field::new("id", DataType::FixedSizeBinary(16), false),
                utf8("kind", false),
                utf8("route_id", true),
                utf8("service_id", true),
                utf8("consumer", true),
                utf8("method", true),
                utf8("host", true),
                utf8("uri", true),
                Field::new("status", DataType::UInt16, false),
                utf8("client_ip", false),
                utf8("protocol", false),
                utf8("upstream_addr", true),
                Field::new("upstream_status", DataType::UInt16, true),
                Field::new("latency_ms", DataType::Float64, false),
                Field::new("upstream_latency_ms", DataType::Float64, true),
                Field::new("request_bytes", DataType::UInt64, false),
                Field::new("response_bytes", DataType::UInt64, false),
                utf8("user_agent", true),
                Field::new("trace_id", DataType::FixedSizeBinary(16), true),
                Field::new("span_id", DataType::FixedSizeBinary(8), true),
                utf8("waf_profile", true),
                utf8("waf_verdict", true),
                utf8("waf_rules", true),
                utf8("callouts", true),
                utf8("plan", true),
            ];
            let metadata = [
                ("fuseone.signal".to_string(), "access_logs".to_string()),
                (
                    "fuseone.schema_version".to_string(),
                    SCHEMA_VERSION.to_string(),
                ),
            ];
            Arc::new(Schema::new_with_metadata(
                fields,
                metadata
                    .into_iter()
                    .collect::<std::collections::HashMap<_, _>>(),
            ))
        })
        .clone()
}

pub fn properties(metadata: Vec<(String, String)>) -> WriterProperties {
    let mut b = WriterProperties::builder()
        .set_compression(Compression::ZSTD(ZstdLevel::try_new(3).unwrap_or_default()))
        .set_max_row_group_row_count(Some(ROW_GROUP_ROWS))
        .set_statistics_enabled(EnabledStatistics::Page)
        .set_sorting_columns(Some(vec![SortingColumn {
            column_idx: 0,
            descending: false,
            nulls_first: false,
        }]))
        .set_key_value_metadata(Some(
            [
                ("fuseone.signal".to_string(), "access_logs".to_string()),
                ("fuseone.schema_version".into(), SCHEMA_VERSION.to_string()),
            ]
            .into_iter()
            .chain(metadata)
            .map(|(k, v)| KeyValue::new(k, v))
            .collect(),
        ));
    for c in BLOOMS {
        b = b.set_column_bloom_filter_enabled(ColumnPath::from(*c), true);
    }
    b.build()
}

/// Rows made into one batch at a time when writing a file: a file's rows
/// become columns a block at a time, not all at once.
pub const WRITE_ROWS: usize = 8192;

/// The rows of `records`, sorted by time.
pub fn batch(records: &[Record]) -> Result<RecordBatch, String> {
    let mut rows: Vec<&Record> = records.iter().collect();
    rows.sort_by_key(|r| (r.time_ns, r.id));
    sorted_batch(&rows)
}

/// The values of a fixed-size column, without a vector a row.
fn fixed<const N: usize>(
    rows: &[&Record],
    f: impl Fn(&Record) -> Option<[u8; N]>,
) -> Result<ArrayRef, String> {
    let mut b = FixedSizeBinaryBuilder::with_capacity(rows.len(), N as i32);
    for r in rows {
        match f(r) {
            Some(v) => b.append_value(v).map_err(|e| e.to_string())?,
            None => b.append_null(),
        }
    }
    Ok(Arc::new(b.finish()))
}

/// The rows of `rows`, already sorted by (time, id).
pub fn sorted_batch(rows: &[&Record]) -> Result<RecordBatch, String> {
    let n = rows.len();
    let strings = |f: &dyn Fn(&Record) -> Option<&str>| {
        let mut b = StringBuilder::with_capacity(n, n * 16);
        for r in rows {
            b.append_option(f(r));
        }
        Arc::new(b.finish()) as ArrayRef
    };
    let mut time = TimestampNanosecondBuilder::with_capacity(n).with_timezone("UTC");
    let mut status = UInt16Builder::with_capacity(n);
    let mut upstream_status = UInt16Builder::with_capacity(n);
    let mut latency = Float64Builder::with_capacity(n);
    let mut upstream_latency = Float64Builder::with_capacity(n);
    let mut request_bytes = UInt64Builder::with_capacity(n);
    let mut response_bytes = UInt64Builder::with_capacity(n);
    for r in rows {
        time.append_value(r.time_ns);
        status.append_value(r.status);
        upstream_status.append_option(r.upstream_status);
        latency.append_value(r.latency_ms);
        upstream_latency.append_option(r.upstream_latency_ms);
        request_bytes.append_value(r.request_bytes);
        response_bytes.append_value(r.response_bytes);
    }
    let columns: Vec<ArrayRef> = vec![
        Arc::new(time.finish()),
        fixed(rows, |r| Some(r.id.to_be_bytes()))?,
        strings(&|r| Some(&r.kind)),
        strings(&|r| r.route_id.as_deref()),
        strings(&|r| r.service_id.as_deref()),
        strings(&|r| r.consumer.as_deref()),
        strings(&|r| r.method.as_deref()),
        strings(&|r| r.host.as_deref()),
        strings(&|r| r.uri.as_deref()),
        Arc::new(status.finish()),
        strings(&|r| Some(&r.client_ip)),
        strings(&|r| Some(&r.protocol)),
        strings(&|r| r.upstream_addr.as_deref()),
        Arc::new(upstream_status.finish()),
        Arc::new(latency.finish()),
        Arc::new(upstream_latency.finish()),
        Arc::new(request_bytes.finish()),
        Arc::new(response_bytes.finish()),
        strings(&|r| r.user_agent.as_deref()),
        fixed(rows, |r| r.trace_id.as_deref().and_then(hex_bytes::<16>))?,
        fixed(rows, |r| r.span_id.as_deref().and_then(hex_bytes::<8>))?,
        strings(&|r| r.waf_profile.as_deref()),
        strings(&|r| r.waf_verdict.as_deref()),
        strings(&|r| r.waf_rules.as_deref()),
        strings(&|r| r.callouts.as_deref()),
        strings(&|r| r.plan.as_deref()),
    ];
    RecordBatch::try_new(schema(), columns).map_err(|e| e.to_string())
}

/// A Parquet file of `records`, with `metadata` in its footer.
pub fn encode(records: &[Record], metadata: Vec<(String, String)>) -> Result<Vec<u8>, String> {
    let batch = batch(records)?;
    let mut out = Vec::new();
    let mut w = ArrowWriter::try_new(&mut out, schema(), Some(properties(metadata)))
        .map_err(|e| e.to_string())?;
    w.write(&batch).map_err(|e| e.to_string())?;
    w.close().map_err(|e| e.to_string())?;
    Ok(out)
}

/// Writes `rows`, sorted by (time, id), a block of [`WRITE_ROWS`] at a
/// time: the writer cuts row groups as it does for one batch.
pub async fn write_sorted<W: parquet::arrow::async_writer::AsyncFileWriter>(
    w: &mut parquet::arrow::AsyncArrowWriter<W>,
    rows: &[&Record],
) -> Result<(), String> {
    for block in rows.chunks(WRITE_ROWS) {
        w.write(&sorted_batch(block)?)
            .await
            .map_err(|e| e.to_string())?;
    }
    Ok(())
}

/// The records of a file written by [`encode`].
pub fn decode(bytes: bytes::Bytes) -> Result<Vec<Record>, String> {
    let reader = parquet::arrow::arrow_reader::ParquetRecordBatchReaderBuilder::try_new(bytes)
        .map_err(|e| e.to_string())?
        .build()
        .map_err(|e| e.to_string())?;
    let mut out = Vec::new();
    for batch in reader {
        out.extend(records(&batch.map_err(|e| e.to_string())?)?);
    }
    Ok(out)
}

/// The records of a batch read from a log store file.
pub fn records(b: &RecordBatch) -> Result<Vec<Record>, String> {
    let rows = Rows::new(b)?;
    Ok((0..rows.len()).map(|i| rows.record(i)).collect())
}

/// A batch read from a log store file, looked at in place: a row's time,
/// id and fields without copying them, and the [`Record`] of only the rows
/// wanted.
pub struct Rows<'a> {
    len: usize,
    time: &'a arrow_array::TimestampNanosecondArray,
    id: &'a arrow_array::FixedSizeBinaryArray,
    status: &'a arrow_array::UInt16Array,
    upstream_status: &'a arrow_array::UInt16Array,
    latency: &'a arrow_array::Float64Array,
    upstream_latency: &'a arrow_array::Float64Array,
    request_bytes: &'a arrow_array::UInt64Array,
    response_bytes: &'a arrow_array::UInt64Array,
    kind: &'a arrow_array::StringArray,
    route_id: &'a arrow_array::StringArray,
    service_id: &'a arrow_array::StringArray,
    consumer: &'a arrow_array::StringArray,
    method: &'a arrow_array::StringArray,
    host: &'a arrow_array::StringArray,
    uri: &'a arrow_array::StringArray,
    client_ip: &'a arrow_array::StringArray,
    protocol: &'a arrow_array::StringArray,
    upstream_addr: &'a arrow_array::StringArray,
    user_agent: &'a arrow_array::StringArray,
    trace_id: &'a arrow_array::FixedSizeBinaryArray,
    span_id: &'a arrow_array::FixedSizeBinaryArray,
    /// Added in version 2: `None` in files of version 1.
    waf_profile: Option<&'a arrow_array::StringArray>,
    waf_verdict: Option<&'a arrow_array::StringArray>,
    waf_rules: Option<&'a arrow_array::StringArray>,
    /// Added in version 3.
    callouts: Option<&'a arrow_array::StringArray>,
    /// Added in version 4.
    plan: Option<&'a arrow_array::StringArray>,
}

/// The text columns of a row, by name.
#[derive(Clone, Copy)]
pub enum Text {
    Kind,
    RouteId,
    ServiceId,
    Consumer,
    Method,
    Host,
    Uri,
    ClientIp,
    UpstreamAddr,
    UserAgent,
    WafProfile,
    WafVerdict,
    WafRules,
    Callouts,
    Plan,
}

impl<'a> Rows<'a> {
    pub fn new(b: &'a RecordBatch) -> Result<Rows<'a>, String> {
        use arrow_array::cast::AsArray;
        use arrow_array::types::{Float64Type, TimestampNanosecondType, UInt16Type, UInt64Type};
        let col = |name: &str| b.column_by_name(name).ok_or(format!("no {name}"));
        let text = |name: &str| col(name).map(|c| c.as_string::<i32>());
        let binary = |name: &str| col(name).map(|c| c.as_fixed_size_binary());
        Ok(Rows {
            len: b.num_rows(),
            time: col("timestamp")?.as_primitive::<TimestampNanosecondType>(),
            id: binary("id")?,
            status: col("status")?.as_primitive::<UInt16Type>(),
            upstream_status: col("upstream_status")?.as_primitive::<UInt16Type>(),
            latency: col("latency_ms")?.as_primitive::<Float64Type>(),
            upstream_latency: col("upstream_latency_ms")?.as_primitive::<Float64Type>(),
            request_bytes: col("request_bytes")?.as_primitive::<UInt64Type>(),
            response_bytes: col("response_bytes")?.as_primitive::<UInt64Type>(),
            kind: text("kind")?,
            route_id: text("route_id")?,
            service_id: text("service_id")?,
            consumer: text("consumer")?,
            method: text("method")?,
            host: text("host")?,
            uri: text("uri")?,
            client_ip: text("client_ip")?,
            protocol: text("protocol")?,
            upstream_addr: text("upstream_addr")?,
            user_agent: text("user_agent")?,
            trace_id: binary("trace_id")?,
            span_id: binary("span_id")?,
            waf_profile: b
                .column_by_name("waf_profile")
                .map(|c| c.as_string::<i32>()),
            waf_verdict: b
                .column_by_name("waf_verdict")
                .map(|c| c.as_string::<i32>()),
            waf_rules: b.column_by_name("waf_rules").map(|c| c.as_string::<i32>()),
            callouts: b.column_by_name("callouts").map(|c| c.as_string::<i32>()),
            plan: b.column_by_name("plan").map(|c| c.as_string::<i32>()),
        })
    }

    pub fn len(&self) -> usize {
        self.len
    }

    pub fn is_empty(&self) -> bool {
        self.len == 0
    }

    /// Time and id: a record's place, newest first when reversed.
    pub fn key(&self, i: usize) -> (i64, u128) {
        let mut id = [0u8; 16];
        id.copy_from_slice(self.id.value(i));
        (self.time.value(i), u128::from_be_bytes(id))
    }

    pub fn status(&self, i: usize) -> u16 {
        self.status.value(i)
    }

    pub fn latency_ms(&self, i: usize) -> f64 {
        self.latency.value(i)
    }

    /// A text column's value; `None` when null.
    pub fn text(&self, c: Text, i: usize) -> Option<&'a str> {
        let a = match c {
            Text::Kind => self.kind,
            Text::RouteId => self.route_id,
            Text::ServiceId => self.service_id,
            Text::Consumer => self.consumer,
            Text::Method => self.method,
            Text::Host => self.host,
            Text::Uri => self.uri,
            Text::ClientIp => self.client_ip,
            Text::UpstreamAddr => self.upstream_addr,
            Text::UserAgent => self.user_agent,
            Text::WafProfile | Text::WafVerdict | Text::WafRules | Text::Callouts | Text::Plan => {
                let a = match c {
                    Text::WafProfile => self.waf_profile,
                    Text::WafVerdict => self.waf_verdict,
                    Text::WafRules => self.waf_rules,
                    Text::Callouts => self.callouts,
                    _ => self.plan,
                };
                return a.and_then(|a| a.is_valid(i).then(|| a.value(i)));
            }
        };
        a.is_valid(i).then(|| a.value(i))
    }

    /// The trace id's bytes; `None` when null.
    pub fn trace_id(&self, i: usize) -> Option<&'a [u8]> {
        self.trace_id.is_valid(i).then(|| self.trace_id.value(i))
    }

    /// The record of a row.
    pub fn record(&self, i: usize) -> Record {
        let text = |a: &arrow_array::StringArray| a.is_valid(i).then(|| a.value(i).to_string());
        let hex = |a: &arrow_array::FixedSizeBinaryArray| {
            a.is_valid(i)
                .then(|| a.value(i).iter().map(|x| format!("{x:02x}")).collect())
        };
        let (time_ns, id) = self.key(i);
        Record {
            time_ns,
            id,
            kind: text(self.kind).unwrap_or_default(),
            route_id: text(self.route_id),
            service_id: text(self.service_id),
            consumer: text(self.consumer),
            method: text(self.method),
            host: text(self.host),
            uri: text(self.uri),
            status: self.status.value(i),
            client_ip: text(self.client_ip).unwrap_or_default(),
            protocol: text(self.protocol).unwrap_or_default(),
            upstream_addr: text(self.upstream_addr),
            upstream_status: self
                .upstream_status
                .is_valid(i)
                .then(|| self.upstream_status.value(i)),
            latency_ms: self.latency.value(i),
            upstream_latency_ms: self
                .upstream_latency
                .is_valid(i)
                .then(|| self.upstream_latency.value(i)),
            request_bytes: self.request_bytes.value(i),
            response_bytes: self.response_bytes.value(i),
            user_agent: text(self.user_agent),
            trace_id: hex(self.trace_id),
            span_id: hex(self.span_id),
            waf_profile: self.text(Text::WafProfile, i).map(str::to_string),
            waf_verdict: self.text(Text::WafVerdict, i).map(str::to_string),
            waf_rules: self.text(Text::WafRules, i).map(str::to_string),
            callouts: self.text(Text::Callouts, i).map(str::to_string),
            plan: self.text(Text::Plan, i).map(str::to_string),
        }
    }
}

#[cfg(test)]
pub(crate) mod tests {
    use super::*;
    use parquet::file::reader::{FileReader, SerializedFileReader};

    pub(crate) fn sample(i: i64) -> Record {
        Record {
            time_ns: 1_797_796_515_000_000_000 + i * 1_000_000,
            id: Record::new_id(1_797_796_515_000_000_000 + i * 1_000_000),
            kind: "http".into(),
            route_id: Some(format!("r{}", i % 3)),
            service_id: None,
            consumer: (i % 2 == 0).then(|| "jack".into()),
            method: Some("GET".into()),
            host: Some("api.test".into()),
            uri: Some(format!("/orders/{i}?x=1")),
            status: 200,
            client_ip: "10.0.0.1".into(),
            protocol: "HTTP/1.1".into(),
            upstream_addr: Some("10.0.0.2:80".into()),
            upstream_status: Some(200),
            latency_ms: 1.25,
            upstream_latency_ms: Some(1.0),
            request_bytes: 120,
            response_bytes: 340,
            user_agent: Some("curl/8".into()),
            trace_id: Some("0af7651916cd43dd8448eb211c80319c".into()),
            span_id: Some("b7ad6b7169203331".into()),
            ..Default::default()
        }
    }

    #[test]
    fn records_come_back_sorted_by_time() {
        let mut records: Vec<Record> = (0..100).map(sample).collect();
        records.reverse();
        records[3].trace_id = None;
        records[3].upstream_status = None;
        let bytes = encode(&records, vec![("k".into(), "v".into())]).unwrap();
        let back = decode(bytes.into()).unwrap();
        let mut want = records.clone();
        want.sort_by_key(|r| (r.time_ns, r.id));
        assert_eq!(back, want);
    }

    #[test]
    fn waf_verdicts_round_trip_and_older_files_have_none() {
        let mut recs: Vec<Record> = (0..4).map(sample).collect();
        recs[1].waf_profile = Some("public".into());
        recs[1].waf_verdict = Some("blocked".into());
        recs[1].waf_rules = Some(r#"[{"id":942100,"msg":"SQL injection"}]"#.into());
        recs[2].waf_profile = Some("public".into());
        recs[2].waf_verdict = Some("pass".into());
        let back = decode(encode(&recs, vec![]).unwrap().into()).unwrap();
        assert_eq!(back, recs);

        // a version 1 file: without the WAF columns
        let b = batch(&recs).unwrap();
        let v1: Vec<usize> = (0..b.num_columns())
            .filter(|&i| !b.schema().field(i).name().starts_with("waf_"))
            .collect();
        let old = records(&b.project(&v1).unwrap()).unwrap();
        assert!(old
            .iter()
            .all(|r| r.waf_verdict.is_none() && r.waf_rules.is_none()));
        assert_eq!(old[0], recs[0]);
    }

    #[test]
    fn callout_events_round_trip_and_older_files_have_none() {
        let mut recs: Vec<Record> = (0..3).map(sample).collect();
        recs[1].callouts = Some(r#"[{"event":"rejected","status":200}]"#.into());
        let back = decode(encode(&recs, vec![]).unwrap().into()).unwrap();
        assert_eq!(back, recs);
        // a file written before the column
        let b = batch(&recs).unwrap();
        let before: Vec<usize> = (0..b.num_columns())
            .filter(|&i| b.schema().field(i).name() != "callouts")
            .collect();
        let old = records(&b.project(&before).unwrap()).unwrap();
        assert!(old.iter().all(|r| r.callouts.is_none()));
        assert_eq!(old[0], recs[0]);
    }

    #[test]
    fn plan_decisions_round_trip_and_older_files_have_none() {
        let mut recs: Vec<Record> = (0..3).map(sample).collect();
        recs[2].plan = Some(r#"{"decision":"allow","reason":"key"}"#.into());
        let back = decode(encode(&recs, vec![]).unwrap().into()).unwrap();
        assert_eq!(back, recs);
        let b = batch(&recs).unwrap();
        let before: Vec<usize> = (0..b.num_columns())
            .filter(|&i| b.schema().field(i).name() != "plan")
            .collect();
        let old = records(&b.project(&before).unwrap()).unwrap();
        assert!(old.iter().all(|r| r.plan.is_none()));
        assert_eq!(old[0], recs[0]);
    }

    #[test]
    fn files_are_compressed_with_blooms_and_metadata() {
        let records: Vec<Record> = (0..1000).map(sample).collect();
        let bytes = encode(&records, vec![("fuseone.writer".into(), "logs-0".into())]).unwrap();
        let json: usize = records
            .iter()
            .map(|r| serde_json::to_vec(r).unwrap().len())
            .sum();
        assert!(bytes.len() * 5 < json, "{} vs {json}", bytes.len());
        let reader = SerializedFileReader::new(bytes::Bytes::from(bytes)).unwrap();
        let meta = reader.metadata().file_metadata();
        let kv = meta.key_value_metadata().unwrap();
        assert!(kv.iter().any(|k| k.key == "fuseone.writer"));
        let version = kv.iter().find(|k| k.key == "fuseone.schema_version");
        assert_eq!(version.and_then(|k| k.value.as_deref()), Some("4"));
        assert!(kv
            .iter()
            .any(|k| k.key == "fuseone.signal" && k.value.as_deref() == Some("access_logs")));
        let rg = reader.metadata().row_group(0);
        let trace = rg
            .columns()
            .iter()
            .find(|c| c.column_path().string() == "trace_id")
            .unwrap();
        assert!(trace.bloom_filter_offset().is_some(), "bloom on trace_id");
        assert!(rg.sorting_columns().is_some());
    }
}
