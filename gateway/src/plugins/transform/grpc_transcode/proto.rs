// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! The `protos` of a configuration, compiled as APISIX's grpc-transcode
//! compiles them: the content is `.proto` source, or else a base64
//! `FileDescriptorSet`; services are indexed as `package.Service`.

use prost_reflect::{DescriptorPool, MessageDescriptor, MethodDescriptor};
use std::collections::HashMap;
use std::sync::{Arc, LazyLock, Mutex};

/// A compiled proto: its descriptors and methods by service and name.
pub struct Proto {
    pool: DescriptorPool,
    services: HashMap<String, HashMap<String, MethodDescriptor>>,
}

impl Proto {
    pub fn method(&self, service: &str, method: &str) -> Option<&MethodDescriptor> {
        self.services.get(service)?.get(method)
    }

    /// A message type by its full name (a leading dot allowed).
    pub fn message(&self, name: &str) -> Option<MessageDescriptor> {
        self.pool
            .get_message_by_name(name.strip_prefix('.').unwrap_or(name))
    }
}

/// The file name APISIX gives source it compiles (`proto_fake_file`).
const SOURCE_NAME: &str = "filename for loaded";

/// Compiles source, falling back to a base64 descriptor set as APISIX does.
pub fn compile(content: &str) -> Result<Proto, String> {
    match compile_source(content) {
        Ok(p) => Ok(p),
        Err(e) => compile_descriptor_set(content).ok_or(e),
    }
}

/// One source file. Imports resolve to protobuf's well-known types only.
fn compile_source(content: &str) -> Result<Proto, String> {
    struct Source(String);
    impl protox::file::FileResolver for Source {
        fn open_file(&self, name: &str) -> Result<protox::file::File, protox::Error> {
            if name == SOURCE_NAME {
                protox::file::File::from_source(name, &self.0)
            } else {
                protox::file::GoogleFileResolver::new().open_file(name)
            }
        }
    }
    let mut compiler = protox::Compiler::with_file_resolver(Source(content.to_string()));
    compiler.open_file(SOURCE_NAME).map_err(|e| e.to_string())?;
    let pool = compiler.descriptor_pool();
    let file = pool
        .get_file_by_name(SOURCE_NAME)
        .ok_or("failed to load proto content")?;
    // APISIX indexes `package .. "." .. name`: a file without a package
    // fails there
    if file.package_name().is_empty() && file.services().len() > 0 {
        return Err("proto without a package".into());
    }
    Ok(index(pool.clone(), file.services()))
}

fn compile_descriptor_set(content: &str) -> Option<Proto> {
    use base64::Engine;
    let bytes = base64::engine::general_purpose::STANDARD
        .decode(content.trim())
        .ok()?;
    let pool = DescriptorPool::decode(bytes.as_slice()).ok()?;
    Some(index(pool.clone(), pool.services()))
}

fn index(
    pool: DescriptorPool,
    services: impl Iterator<Item = prost_reflect::ServiceDescriptor>,
) -> Proto {
    let mut map: HashMap<String, HashMap<String, MethodDescriptor>> = HashMap::new();
    for s in services {
        let methods = s.methods().map(|m| (m.name().to_string(), m)).collect();
        map.insert(s.full_name().to_string(), methods);
    }
    Proto {
        pool,
        services: map,
    }
}

/// Compiled protos by id; one that does not compile keeps its error.
pub type Protos = HashMap<String, Arc<Result<Proto, String>>>;

/// Compiled protos by content, kept while a configuration holds them.
static CACHE: LazyLock<Mutex<Protos>> = LazyLock::new(Mutex::default);

/// The configuration's protos by id; one that does not compile is left out
/// (APISIX logs it and lets its routes through untranscoded).
pub fn compile_all(protos: &[crate::config::ProtoDef], warnings: &mut Vec<String>) -> Protos {
    let mut cache = CACHE.lock().unwrap_or_else(|e| e.into_inner());
    let mut kept = HashMap::new();
    let mut out = HashMap::new();
    for p in protos {
        let compiled = cache
            .get(&p.content)
            .cloned()
            .unwrap_or_else(|| Arc::new(compile(&p.content)));
        if let Err(e) = compiled.as_ref() {
            warnings.push(format!("proto {}: {e}", p.id));
        }
        kept.insert(p.content.clone(), compiled.clone());
        out.insert(p.id.clone(), compiled);
    }
    *cache = kept;
    out
}

#[cfg(test)]
pub(crate) fn grpcbin() -> Proto {
    compile(include_str!("../../../../bench/grpc/grpcbin.proto")).unwrap()
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn compiles_source_and_descriptor_sets() {
        let p = grpcbin();
        let m = p.method("grpcbin.GRPCBin", "DummyUnary").unwrap();
        assert_eq!(m.input().full_name(), "grpcbin.DummyMessage");
        assert!(p.method("grpcbin.GRPCBin", "Nope").is_none());
        assert!(p.method("GRPCBin", "DummyUnary").is_none());
        let set = include_str!("../../../../bench/grpc/hello.protoset.b64");
        let p = compile(set).unwrap();
        assert!(p.method("hello.HelloService", "SayHello").is_some());
        assert!(compile("syntax = \"proto3\"; message {").is_err());
        assert!(
            compile("syntax = \"proto3\"; service S { rpc M(E) returns (E); } message E {}")
                .is_err()
        );
    }

    #[test]
    fn imports_resolve_to_well_known_types() {
        let p = compile(
            "syntax = \"proto3\"; package p; import \"google/protobuf/empty.proto\";
             service S { rpc M(google.protobuf.Empty) returns (google.protobuf.Empty); }",
        )
        .unwrap();
        assert!(p.method("p.S", "M").is_some());
    }
}
