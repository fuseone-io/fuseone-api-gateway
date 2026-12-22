//! The log store: the gateway's own log engine. Each request (and stream
//! connection) is written to a local write-ahead log, gathered into Parquet
//! files and uploaded to a bucket (S3 and compatibles, GCS, Azure Blob or a
//! directory), under `logs/{environment}/{yyyy}/{mm}/{dd}/{hh}/`.

pub mod bucket;
pub mod parquet;
pub mod record;
pub mod sink;
pub mod wal;
pub mod writer;

pub use record::Record;
pub use sink::{enabled, record};
