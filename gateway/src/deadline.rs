// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! A deadline for request headers, as nginx's `client_header_timeout`:
//! a client has that long to send a request's headers, counted from the
//! connection (first request) or from the first byte of the request
//! (requests on a kept-alive connection). Pingora only times each read out,
//! so a client sending a byte now and then could hold a connection forever
//! (slowloris).
//!
//! The deadline watches the connection's bytes: it is armed until the end of
//! the headers (an empty line) arrives, and again when the gateway starts a
//! response (the next bytes are the next request). HTTP/2 connections are
//! let go after their preface, which holds an empty line.

use async_trait::async_trait;
use pingora::apps::ServerApp;
use pingora::protocols::raw_connect::ProxyDigest;
use pingora::protocols::{
    GetProxyDigest, GetSocketDigest, GetTimingDigest, Peek, Shutdown, SocketDigest, Ssl, Stream,
    TimingDigest, UniqueID, UniqueIDType, ALPN,
};
use pingora::server::ShutdownWatch;
use std::future::Future;
use std::pin::Pin;
use std::sync::Arc;
use std::task::{Context, Poll};
use std::time::Duration;
use tokio::io::{AsyncRead, AsyncWrite, ReadBuf};
use tokio::time::{Instant, Sleep};

#[derive(Debug)]
enum State {
    /// Reading headers: until the deadline.
    Headers,
    /// Headers read: no deadline.
    Free,
    /// A response started: the deadline starts with the next byte.
    Next,
}

/// A downstream connection with a deadline for its request headers.
#[derive(Debug)]
pub struct HeaderDeadline {
    inner: Stream,
    timeout: Duration,
    state: State,
    deadline: Pin<Box<Sleep>>,
    /// The last bytes read, to find an empty line split across reads.
    tail: [u8; 3],
}

impl HeaderDeadline {
    pub fn new(inner: Stream, timeout: Duration) -> Self {
        HeaderDeadline {
            inner,
            timeout,
            state: State::Headers,
            deadline: Box::pin(tokio::time::sleep(timeout)),
            tail: [0; 3],
        }
    }

    /// Whether `data`, after the bytes already seen, ends the headers.
    fn ends_headers(&mut self, data: &[u8]) -> bool {
        let mut window = Vec::with_capacity(3 + data.len());
        window.extend_from_slice(&self.tail);
        window.extend_from_slice(data);
        let found =
            window.windows(4).any(|w| w == b"\r\n\r\n") || window.windows(2).any(|w| w == b"\n\n");
        let n = window.len();
        self.tail.copy_from_slice(&window[n - 3..]);
        found
    }
}

impl AsyncRead for HeaderDeadline {
    fn poll_read(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        buf: &mut ReadBuf<'_>,
    ) -> Poll<std::io::Result<()>> {
        let this = &mut *self;
        if matches!(this.state, State::Headers) && this.deadline.as_mut().poll(cx).is_ready() {
            return Poll::Ready(Err(std::io::Error::new(
                std::io::ErrorKind::TimedOut,
                "client sent its request headers too slowly",
            )));
        }
        let before = buf.filled().len();
        let res = Pin::new(&mut this.inner).poll_read(cx, buf);
        if let Poll::Ready(Ok(())) = res {
            let new = &buf.filled()[before..];
            if !new.is_empty() {
                if matches!(this.state, State::Next) {
                    this.state = State::Headers;
                    this.tail = [0; 3];
                    let at = Instant::now() + this.timeout;
                    this.deadline.as_mut().reset(at);
                }
                if matches!(this.state, State::Headers) {
                    let new = new.to_vec();
                    if this.ends_headers(&new) {
                        this.state = State::Free;
                    }
                }
            }
        }
        res
    }
}

impl AsyncWrite for HeaderDeadline {
    fn poll_write(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        buf: &[u8],
    ) -> Poll<std::io::Result<usize>> {
        // a final (not 1xx) HTTP/1 response starts: the next request follows
        if matches!(self.state, State::Free)
            && buf.len() > 9
            && buf.starts_with(b"HTTP/1.")
            && buf[9] != b'1'
        {
            self.state = State::Next;
        }
        Pin::new(&mut self.inner).poll_write(cx, buf)
    }

    fn poll_flush(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<std::io::Result<()>> {
        Pin::new(&mut self.inner).poll_flush(cx)
    }

    fn poll_shutdown(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<std::io::Result<()>> {
        Pin::new(&mut self.inner).poll_shutdown(cx)
    }

    fn poll_write_vectored(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        bufs: &[std::io::IoSlice<'_>],
    ) -> Poll<std::io::Result<usize>> {
        if let Some(first) = bufs.iter().find(|b| !b.is_empty()) {
            if matches!(self.state, State::Free)
                && first.len() > 9
                && first.starts_with(b"HTTP/1.")
                && first[9] != b'1'
            {
                self.state = State::Next;
            }
        }
        Pin::new(&mut self.inner).poll_write_vectored(cx, bufs)
    }

    fn is_write_vectored(&self) -> bool {
        self.inner.is_write_vectored()
    }
}

#[async_trait]
impl Shutdown for HeaderDeadline {
    async fn shutdown(&mut self) {
        self.inner.shutdown().await
    }
}

impl UniqueID for HeaderDeadline {
    fn id(&self) -> UniqueIDType {
        self.inner.id()
    }
}

impl Ssl for HeaderDeadline {
    fn get_ssl(&self) -> Option<&pingora::protocols::tls::TlsRef> {
        self.inner.get_ssl()
    }
    fn get_ssl_digest(&self) -> Option<Arc<pingora::protocols::tls::SslDigest>> {
        self.inner.get_ssl_digest()
    }
    fn selected_alpn_proto(&self) -> Option<ALPN> {
        self.inner.selected_alpn_proto()
    }
}

impl GetTimingDigest for HeaderDeadline {
    fn get_timing_digest(&self) -> Vec<Option<TimingDigest>> {
        self.inner.get_timing_digest()
    }
    fn get_read_pending_time(&self) -> Duration {
        self.inner.get_read_pending_time()
    }
    fn get_write_pending_time(&self) -> Duration {
        self.inner.get_write_pending_time()
    }
}

impl GetProxyDigest for HeaderDeadline {
    fn get_proxy_digest(&self) -> Option<Arc<ProxyDigest>> {
        self.inner.get_proxy_digest()
    }
    fn set_proxy_digest(&mut self, digest: ProxyDigest) {
        self.inner.set_proxy_digest(digest)
    }
}

impl GetSocketDigest for HeaderDeadline {
    fn get_socket_digest(&self) -> Option<Arc<SocketDigest>> {
        self.inner.get_socket_digest()
    }
    fn set_socket_digest(&mut self, digest: SocketDigest) {
        self.inner.set_socket_digest(digest)
    }
}

#[async_trait]
impl Peek for HeaderDeadline {
    async fn try_peek(&mut self, buf: &mut [u8]) -> std::io::Result<bool> {
        self.inner.try_peek(buf).await
    }
}

/// A server application whose connections get a header deadline.
pub struct WithHeaderDeadline<A> {
    pub app: Arc<A>,
    pub timeout: Duration,
}

#[async_trait]
impl<A: ServerApp + Send + Sync + 'static> ServerApp for WithHeaderDeadline<A> {
    async fn process_new(
        self: &Arc<Self>,
        stream: Stream,
        shutdown: &ShutdownWatch,
    ) -> Option<Stream> {
        let stream: Stream = Box::new(HeaderDeadline::new(stream, self.timeout));
        self.app.process_new(stream, shutdown).await
    }

    async fn cleanup(&self) {
        self.app.cleanup().await
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use tokio::io::{AsyncReadExt, AsyncWriteExt};

    async fn pair(timeout: Duration) -> (HeaderDeadline, tokio::net::TcpStream) {
        let l = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let client = tokio::net::TcpStream::connect(l.local_addr().unwrap())
            .await
            .unwrap();
        let (server, _) = l.accept().await.unwrap();
        let server = pingora::protocols::l4::stream::Stream::from(server);
        (HeaderDeadline::new(Box::new(server), timeout), client)
    }

    #[tokio::test(start_paused = true)]
    async fn trickled_headers_time_out() {
        let (mut s, mut c) = pair(Duration::from_secs(60)).await;
        let mut buf = [0u8; 64];
        c.write_all(b"GET / HTTP/1.1\r\nHost: x\r\n").await.unwrap();
        assert!(s.read(&mut buf).await.unwrap() > 0);
        // a byte every 30s keeps each read alive, not the headers
        tokio::time::advance(Duration::from_secs(30)).await;
        c.write_all(b"X").await.unwrap();
        assert_eq!(s.read(&mut buf).await.unwrap(), 1);
        tokio::time::advance(Duration::from_secs(31)).await;
        c.write_all(b"Y").await.unwrap();
        let e = s.read(&mut buf).await.unwrap_err();
        assert_eq!(e.kind(), std::io::ErrorKind::TimedOut);
    }

    #[tokio::test(start_paused = true)]
    async fn bodies_and_kept_alive_requests() {
        let (mut s, mut c) = pair(Duration::from_secs(60)).await;
        let mut buf = [0u8; 256];
        // the empty line split across reads
        c.write_all(b"POST / HTTP/1.1\r\nContent-Length: 3\r\n\r")
            .await
            .unwrap();
        assert!(s.read(&mut buf).await.unwrap() > 0);
        c.write_all(b"\nab").await.unwrap();
        assert!(s.read(&mut buf).await.unwrap() > 0);
        // the body is not on the clock
        tokio::time::advance(Duration::from_secs(120)).await;
        c.write_all(b"c").await.unwrap();
        assert_eq!(s.read(&mut buf).await.unwrap(), 1);
        // 100-continue does not start the next request; a response does
        s.write_all(b"HTTP/1.1 100 Continue\r\n\r\n").await.unwrap();
        assert!(matches!(s.state, State::Free));
        s.write_all(b"HTTP/1.1 200 OK\r\ncontent-length: 0\r\n\r\n")
            .await
            .unwrap();
        assert!(matches!(s.state, State::Next));
        // idle between requests is not on this clock either
        tokio::time::advance(Duration::from_secs(120)).await;
        c.write_all(b"GET / HTTP/1.1\r\n").await.unwrap();
        assert!(s.read(&mut buf).await.unwrap() > 0);
        assert!(matches!(s.state, State::Headers));
        tokio::time::advance(Duration::from_secs(61)).await;
        c.write_all(b"Host: x\r\n").await.unwrap();
        assert!(s.read(&mut buf).await.is_err());
    }

    #[tokio::test(start_paused = true)]
    async fn http2_preface_frees_the_connection() {
        let (mut s, mut c) = pair(Duration::from_secs(60)).await;
        let mut buf = [0u8; 64];
        c.write_all(b"PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n")
            .await
            .unwrap();
        assert!(s.read(&mut buf).await.unwrap() > 0);
        tokio::time::advance(Duration::from_secs(300)).await;
        c.write_all(b"frame").await.unwrap();
        assert_eq!(s.read(&mut buf).await.unwrap(), 5);
    }
}
