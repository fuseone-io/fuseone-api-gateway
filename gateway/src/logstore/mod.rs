// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! The log store: the gateway's own log engine, a service of its own
//! (`fuseone-gw logs serve`). The data planes send it a record of each
//! request and stream connection, in batches (`sink`), and keep nothing on
//! disk. The log store writes them to its write-ahead log (`ingest`),
//! gathers them into Parquet files uploaded to a bucket (S3 and compatibles,
//! GCS, Azure Blob or a directory) under
//! `logs/{environment}/{yyyy}/{mm}/{dd}/{hh}/`, answers queries straight
//! from the bucket and compacts it.

pub mod bucket;
pub mod compact;
pub mod ingest;
pub mod io;
pub mod layout;
pub mod lease;
pub mod manifest;
pub mod parquet;
pub mod query;
pub mod record;
pub mod serve;
pub mod sink;
pub mod wal;
pub mod writer;

pub use record::Record;
pub use sink::{enabled, record};
