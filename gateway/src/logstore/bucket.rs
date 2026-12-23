// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! Where the log files go: a bucket given by URL.

use object_store::path::Path;
use object_store::ObjectStore;
use std::sync::Arc;

/// A bucket and the prefix the log files go under.
#[derive(Clone, Debug)]
pub struct Bucket {
    pub store: Arc<dyn ObjectStore>,
    pub prefix: Path,
    /// The URL it was opened from, for logs and errors.
    pub url: String,
}

/// Opens `url`:
/// - `s3://bucket/prefix`: Amazon S3 and compatible stores (MinIO, RustFS,
///   Cloudflare R2...). Credentials and endpoint from the environment:
///   `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`, `AWS_REGION`,
///   `AWS_ENDPOINT` (and `AWS_ALLOW_HTTP=true` for a plain-HTTP endpoint),
///   or the instance's role.
/// - `gs://bucket/prefix`: Google Cloud Storage (`GOOGLE_SERVICE_ACCOUNT`
///   or the workload's identity).
/// - `az://container/prefix`: Azure Blob Storage (`AZURE_STORAGE_ACCOUNT_NAME`,
///   `AZURE_STORAGE_ACCOUNT_KEY`...).
/// - `file:///dir` or an absolute path: a local directory, created if
///   missing.
pub fn open(url: &str) -> Result<Bucket, String> {
    let fail = |e: &dyn std::fmt::Display| format!("log store {url}: {e}");
    if url.starts_with('/') {
        return local(url, url);
    }
    let parsed = url::Url::parse(url).map_err(|e| fail(&e))?;
    let prefix = Path::from(parsed.path().trim_matches('/'));
    let store: Arc<dyn ObjectStore> = match parsed.scheme() {
        "s3" | "s3a" => Arc::new(
            object_store::aws::AmazonS3Builder::from_env()
                .with_url(url)
                .with_retry(retry())
                .build()
                .map_err(|e| fail(&e))?,
        ),
        "gs" => Arc::new(
            object_store::gcp::GoogleCloudStorageBuilder::from_env()
                .with_url(url)
                .with_retry(retry())
                .build()
                .map_err(|e| fail(&e))?,
        ),
        "az" | "azure" | "abfs" | "abfss" => Arc::new(
            object_store::azure::MicrosoftAzureBuilder::from_env()
                .with_url(url)
                .with_retry(retry())
                .build()
                .map_err(|e| fail(&e))?,
        ),
        "file" => return local(parsed.path(), url),
        other => return Err(fail(&format!("unknown scheme {other}"))),
    };
    Ok(Bucket {
        store,
        prefix,
        url: url.to_string(),
    })
}

/// A failed upload is retried by the writer, with its own backoff: the
/// client only retries a little, so that the log store's thread is not held
/// for minutes.
fn retry() -> object_store::RetryConfig {
    object_store::RetryConfig {
        max_retries: 2,
        retry_timeout: std::time::Duration::from_secs(30),
        ..Default::default()
    }
}

fn local(dir: &str, url: &str) -> Result<Bucket, String> {
    std::fs::create_dir_all(dir).map_err(|e| format!("log store {url}: {e}"))?;
    let store = object_store::local::LocalFileSystem::new_with_prefix(dir)
        .map_err(|e| format!("log store {url}: {e}"))?;
    Ok(Bucket {
        store: Arc::new(store),
        prefix: Path::default(),
        url: url.to_string(),
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn urls() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("logs");
        let b = open(path.to_str().unwrap()).unwrap();
        assert!(path.is_dir());
        assert_eq!(b.prefix, Path::default());
        let b = open(&format!("file://{}", path.display())).unwrap();
        assert_eq!(b.prefix, Path::default());
        let b = open("s3://bucket/gw/logs").unwrap();
        assert_eq!(b.prefix.as_ref(), "gw/logs");
        assert!(open("ftp://x/y")
            .unwrap_err()
            .contains("unknown scheme ftp"));
        assert!(open("not a url").is_err());
    }
}
