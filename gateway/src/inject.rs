// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! A body for the upstream when the client sent none.
//!
//! Pingora sends a request upstream without a body when the client's had
//! none: over HTTP/2 the stream ends with the headers, so the request body
//! filter never gets to put a body in. grpc-transcode turns a `GET ?a=1`
//! into a gRPC call, which must carry a message. For such a request the
//! client's session is wrapped in one that says a body follows: Pingora then
//! asks the request body filter for it, which sends the plugin's body
//! ([`crate::plugins::PluginCtx::upstream_body`]). Everything else goes to
//! the client's session, which is put back before Pingora finishes the
//! request, so the connection is kept alive as usual.

use async_trait::async_trait;
use bytes::Bytes;
use http::HeaderMap;
use pingora::http::{RequestHeader, ResponseHeader};
use pingora::protocols::http::custom::server::Session as Custom;
use pingora::protocols::http::custom::CustomMessageWrite;
use pingora::protocols::http::server::Session as HttpSession;
use pingora::protocols::http::HttpTask;
use pingora::protocols::l4::socket::SocketAddr;
use pingora::protocols::Digest;
use pingora::proxy::Session;
use pingora::Result;
use std::sync::{Arc, Mutex};
use std::time::Duration;

type Reader = Box<dyn tokio_stream::Stream<Item = Result<Bytes>> + Unpin + Send + Sync + 'static>;

/// Where the client's session goes back once the request is proxied.
pub type Slot = Arc<Mutex<Option<Box<HttpSession>>>>;

/// The client's session, saying a body follows.
struct WithBody {
    inner: Option<Box<HttpSession>>,
    back: Slot,
}

impl WithBody {
    fn s(&self) -> &HttpSession {
        self.inner.as_deref().expect("client session")
    }
    fn m(&mut self) -> &mut HttpSession {
        self.inner.as_deref_mut().expect("client session")
    }
}

/// Wraps the client's session of `session`; [`unwrap`] puts it back.
pub fn wrap(session: &mut Session) -> Slot {
    let back: Slot = Arc::new(Mutex::new(None));
    let inner = std::mem::replace(
        &mut session.downstream_session,
        Box::new(HttpSession::new_custom(Box::new(()))),
    );
    *session.downstream_session = HttpSession::new_custom(Box::new(WithBody {
        inner: Some(inner),
        back: back.clone(),
    }));
    back
}

/// Puts back the client's session [`wrap`] took. A failed request does not
/// keep its connection.
pub fn unwrap(session: &mut Session, slot: &Slot, failed: bool) {
    if let Some(custom) = session.downstream_session.as_custom_mut() {
        // Pingora restores a custom message reader only when the session gave
        // one, which this one never does: the call asks for the session back.
        let _ = custom.restore_custom_message_reader(Box::new(tokio_stream::empty()));
    }
    let taken = slot.lock().unwrap_or_else(|e| e.into_inner()).take();
    if let Some(mut inner) = taken {
        if failed {
            inner.set_keepalive(None);
        }
        session.downstream_session = inner;
    }
}

#[async_trait]
impl Custom for WithBody {
    fn req_header(&self) -> &RequestHeader {
        self.s().req_header()
    }
    fn req_header_mut(&mut self) -> &mut RequestHeader {
        self.m().req_header_mut()
    }
    async fn read_body_bytes(&mut self) -> Result<Option<Bytes>> {
        self.m().read_request_body().await
    }
    async fn drain_request_body(&mut self) -> Result<()> {
        self.m().drain_request_body().await
    }
    async fn write_response_header(&mut self, resp: Box<ResponseHeader>, _end: bool) -> Result<()> {
        self.m().write_response_header(resp).await
    }
    async fn write_response_header_ref(&mut self, resp: &ResponseHeader, _end: bool) -> Result<()> {
        self.m().write_response_header_ref(resp).await
    }
    async fn write_body(&mut self, data: Bytes, end: bool) -> Result<()> {
        self.m().write_response_body(data, end).await
    }
    async fn write_trailers(&mut self, trailers: HeaderMap) -> Result<()> {
        self.m().write_response_trailers(trailers).await
    }
    async fn response_duplex_vec(&mut self, tasks: Vec<HttpTask>) -> Result<bool> {
        self.m().response_duplex_vec(tasks).await
    }
    fn proxy_tasks_enabled(&self) -> bool {
        self.s().supports_proxy_task_api()
    }
    fn set_proxy_tasks_enabled(&mut self, enabled: bool) {
        self.m().set_proxy_tasks_enabled(enabled)
    }
    fn send_proxy_task(&mut self, task: HttpTask) {
        self.m().send_downstream_proxy_task(task)
    }
    fn has_pending_proxy_tasks(&self) -> bool {
        self.s().has_pending_downstream_proxy_tasks()
    }
    async fn write_proxy_tasks(&mut self) -> Result<bool> {
        self.m().write_downstream_proxy_tasks().await
    }
    fn set_read_timeout(&mut self, timeout: Option<Duration>) {
        self.m().set_read_timeout(timeout)
    }
    fn get_read_timeout(&self) -> Option<Duration> {
        self.s().get_read_timeout()
    }
    fn set_write_timeout(&mut self, timeout: Option<Duration>) {
        self.m().set_write_timeout(timeout)
    }
    fn get_write_timeout(&self) -> Option<Duration> {
        self.s().get_write_timeout()
    }
    fn set_total_drain_timeout(&mut self, timeout: Option<Duration>) {
        self.m().set_total_drain_timeout(timeout)
    }
    fn get_total_drain_timeout(&self) -> Option<Duration> {
        self.s().get_total_drain_timeout()
    }
    fn request_summary(&self) -> String {
        self.s().request_summary()
    }
    fn response_written(&self) -> Option<&ResponseHeader> {
        self.s().response_written()
    }
    async fn shutdown(&mut self, _code: u32, _ctx: &str) {
        self.m().shutdown().await
    }
    fn is_body_done(&mut self) -> bool {
        self.m().is_body_done()
    }
    async fn finish(&mut self) -> Result<()> {
        self.m().finish_body().await
    }
    /// The point of the wrapper: a body follows.
    fn is_body_empty(&mut self) -> bool {
        false
    }
    async fn read_body_or_idle(&mut self, no_body_expected: bool) -> Result<Option<Bytes>> {
        self.m().read_body_or_idle(no_body_expected).await
    }
    fn body_bytes_sent(&self) -> usize {
        self.s().body_bytes_sent()
    }
    fn body_bytes_read(&self) -> usize {
        self.s().body_bytes_read()
    }
    fn digest(&self) -> Option<&Digest> {
        self.s().digest()
    }
    fn digest_mut(&mut self) -> Option<&mut Digest> {
        self.m().digest_mut()
    }
    fn client_addr(&self) -> Option<&SocketAddr> {
        self.s().client_addr()
    }
    fn server_addr(&self) -> Option<&SocketAddr> {
        self.s().server_addr()
    }
    fn pseudo_raw_h1_request_header(&self) -> Bytes {
        self.s().to_h1_raw()
    }
    fn enable_retry_buffering(&mut self) {
        self.m().enable_retry_buffering()
    }
    fn retry_buffer_truncated(&self) -> bool {
        false
    }
    /// An empty replay: Pingora runs the request body filter on it, which
    /// puts the plugin's body in.
    fn get_retry_buffer(&self) -> Option<Bytes> {
        Some(Bytes::new())
    }
    async fn finish_custom(&mut self) -> Result<()> {
        Ok(())
    }
    fn take_custom_message_reader(&mut self) -> Option<Reader> {
        None
    }
    fn restore_custom_message_reader(&mut self, _reader: Reader) -> Result<()> {
        let inner = self.inner.take();
        *self.back.lock().unwrap_or_else(|e| e.into_inner()) = inner;
        Ok(())
    }
    fn take_custom_message_writer(&mut self) -> Option<Box<dyn CustomMessageWrite>> {
        None
    }
    fn restore_custom_message_writer(
        &mut self,
        _writer: Box<dyn CustomMessageWrite>,
    ) -> Result<()> {
        Ok(())
    }
}
