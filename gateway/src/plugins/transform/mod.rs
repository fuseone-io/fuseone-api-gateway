// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! Plugins that change requests and responses, or answer in place of the upstream.

pub mod data_masking;
pub mod degraphql;
pub mod fault_injection;
pub mod grpc_transcode;
pub mod grpc_web;
pub mod gzip;
pub mod mocking;
pub mod proxy_rewrite;
pub mod real_ip;
pub mod redirect;
pub mod request_id;
pub(crate) mod response_body;
pub mod response_rewrite;
pub mod rest_to_soap;
pub mod script;
pub mod xml_json;
