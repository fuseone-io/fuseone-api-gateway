// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! Reading a TLS ClientHello before deciding what to do with a connection
//! (nginx's `ssl_preread`): the server name it asks for, and the bytes read,
//! replayed to whoever handles the connection next.

use std::io;
use std::pin::Pin;
use std::task::{Context, Poll};
use tokio::io::{AsyncRead, AsyncReadExt, AsyncWrite, ReadBuf};

/// The largest ClientHello read: one TLS record.
const MAX_RECORD: usize = 5 + 16384;

/// What the first bytes of a connection say.
#[derive(Debug, PartialEq)]
pub enum Hello {
    /// More bytes are needed.
    Incomplete,
    /// Not a TLS ClientHello.
    NotTls,
    /// A ClientHello, with the server name it asks for, if any.
    Tls(Option<String>),
}

/// Parses the ClientHello at the start of `buf` (the first record).
pub fn parse(buf: &[u8]) -> Hello {
    if buf.is_empty() {
        return Hello::Incomplete;
    }
    // handshake record, TLS 1.x
    if buf[0] != 0x16 {
        return Hello::NotTls;
    }
    if buf.len() < 5 {
        return Hello::Incomplete;
    }
    if buf[1] != 3 {
        return Hello::NotTls;
    }
    let len = u16::from_be_bytes([buf[3], buf[4]]) as usize;
    if buf.len() < 5 + len {
        return Hello::Incomplete;
    }
    match client_hello_sni(&buf[5..5 + len]) {
        Some(sni) => Hello::Tls(sni),
        None => Hello::NotTls,
    }
}

/// The server name of a ClientHello handshake message; `None` when it is
/// not one, `Some(None)` when it names no server.
fn client_hello_sni(msg: &[u8]) -> Option<Option<String>> {
    let mut r = Reader(msg);
    if r.u8()? != 1 {
        return None; // not a ClientHello
    }
    let n = r.u24()?;
    let body = r.take(n)?;
    let mut r = Reader(body);
    r.take(2 + 32)?; // version, random
    let n = r.u8()? as usize;
    r.take(n)?; // session id
    let n = r.u16()? as usize;
    r.take(n)?; // cipher suites
    let n = r.u8()? as usize;
    r.take(n)?; // compression methods
    if r.0.is_empty() {
        return Some(None); // no extensions
    }
    let n = r.u16()? as usize;
    let mut ext = Reader(r.take(n)?);
    while !ext.0.is_empty() {
        let kind = ext.u16()?;
        let n = ext.u16()? as usize;
        let data = ext.take(n)?;
        if kind != 0 {
            continue;
        }
        // server_name: a list of (type, name); type 0 is a host name
        let mut list = Reader(data);
        let n = list.u16()? as usize;
        let mut names = Reader(list.take(n)?);
        while !names.0.is_empty() {
            let kind = names.u8()?;
            let n = names.u16()? as usize;
            let name = names.take(n)?;
            if kind == 0 {
                return Some(std::str::from_utf8(name).ok().map(str::to_string));
            }
        }
        return Some(None);
    }
    Some(None)
}

struct Reader<'a>(&'a [u8]);

impl<'a> Reader<'a> {
    fn take(&mut self, n: usize) -> Option<&'a [u8]> {
        if self.0.len() < n {
            return None;
        }
        let (head, rest) = self.0.split_at(n);
        self.0 = rest;
        Some(head)
    }
    fn u8(&mut self) -> Option<u8> {
        self.take(1).map(|b| b[0])
    }
    fn u16(&mut self) -> Option<u16> {
        self.take(2).map(|b| u16::from_be_bytes([b[0], b[1]]))
    }
    fn u24(&mut self) -> Option<usize> {
        self.take(3)
            .map(|b| (b[0] as usize) << 16 | (b[1] as usize) << 8 | b[2] as usize)
    }
}

/// Reads from `s` until the ClientHello is whole or the bytes are not
/// one: what was read, and what it is.
pub async fn read<S: AsyncRead + Unpin>(s: &mut S) -> io::Result<(Vec<u8>, Hello)> {
    let mut buf = Vec::with_capacity(2048);
    loop {
        match parse(&buf) {
            Hello::Incomplete if buf.len() < MAX_RECORD => {}
            Hello::Incomplete => return Ok((buf, Hello::NotTls)),
            done => return Ok((buf, done)),
        }
        let mut chunk = [0u8; 4096];
        let n = s.read(&mut chunk).await?;
        if n == 0 {
            return Err(io::ErrorKind::UnexpectedEof.into());
        }
        buf.extend_from_slice(&chunk[..n]);
    }
}

/// A stream whose first bytes, already read, are given again.
pub struct Rewind<S> {
    prefix: Vec<u8>,
    pos: usize,
    inner: S,
}

impl<S> Rewind<S> {
    pub fn new(prefix: Vec<u8>, inner: S) -> Self {
        Rewind {
            prefix,
            pos: 0,
            inner,
        }
    }
}

impl<S: AsyncRead + Unpin> AsyncRead for Rewind<S> {
    fn poll_read(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        buf: &mut ReadBuf<'_>,
    ) -> Poll<io::Result<()>> {
        if self.pos < self.prefix.len() {
            let n = buf.remaining().min(self.prefix.len() - self.pos);
            let start = self.pos;
            buf.put_slice(&self.prefix[start..start + n]);
            self.pos += n;
            return Poll::Ready(Ok(()));
        }
        Pin::new(&mut self.inner).poll_read(cx, buf)
    }
}

impl<S: AsyncWrite + Unpin> AsyncWrite for Rewind<S> {
    fn poll_write(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        data: &[u8],
    ) -> Poll<io::Result<usize>> {
        Pin::new(&mut self.inner).poll_write(cx, data)
    }
    fn poll_flush(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<io::Result<()>> {
        Pin::new(&mut self.inner).poll_flush(cx)
    }
    fn poll_shutdown(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<io::Result<()>> {
        Pin::new(&mut self.inner).poll_shutdown(cx)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use tokio::io::AsyncWriteExt;
    use tokio::net::{TcpListener, TcpStream};

    /// The ClientHello OpenSSL sends for `sni` (none when empty).
    async fn client_hello(sni: &str) -> Vec<u8> {
        let l = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = l.local_addr().unwrap();
        let sni = sni.to_string();
        tokio::spawn(async move {
            let tcp = TcpStream::connect(addr).await.unwrap();
            let c = openssl::ssl::SslConnector::builder(openssl::ssl::SslMethod::tls())
                .unwrap()
                .build();
            let mut conf = c.configure().unwrap();
            conf.set_use_server_name_indication(!sni.is_empty());
            conf.set_verify_hostname(false);
            let ssl = conf
                .into_ssl(if sni.is_empty() { "x" } else { &sni })
                .unwrap();
            let mut s = tokio_openssl::SslStream::new(ssl, tcp).unwrap();
            let _ = Pin::new(&mut s).connect().await;
        });
        let (mut s, _) = l.accept().await.unwrap();
        let (bytes, hello) = read(&mut s).await.unwrap();
        assert!(matches!(hello, Hello::Tls(_)));
        bytes
    }

    #[tokio::test]
    async fn reads_the_server_name_of_a_client_hello() {
        let hello = client_hello("db.example.com").await;
        assert_eq!(parse(&hello), Hello::Tls(Some("db.example.com".into())));
        // byte by byte: incomplete until the record is whole
        assert_eq!(parse(&hello[..3]), Hello::Incomplete);
        assert_eq!(parse(&hello[..hello.len() - 1]), Hello::Incomplete);
        assert_eq!(parse(&client_hello("").await), Hello::Tls(None));
    }

    #[test]
    fn other_bytes_are_not_tls() {
        assert_eq!(parse(b"GET / HTTP/1.1\r\n"), Hello::NotTls);
        assert_eq!(parse(b"\x16\x01\x00"), Hello::Incomplete);
        assert_eq!(parse(b"\x16\x01\x00\x00\x00"), Hello::NotTls, "not TLS 1.x");
        // a handshake record that is not a ClientHello
        assert_eq!(
            parse(b"\x16\x03\x01\x00\x04\x02\x00\x00\x00"),
            Hello::NotTls
        );
        assert_eq!(parse(b""), Hello::Incomplete);
    }

    #[tokio::test]
    async fn rewind_gives_the_bytes_read_again() {
        let l = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let mut c = TcpStream::connect(l.local_addr().unwrap()).await.unwrap();
        let (s, _) = l.accept().await.unwrap();
        c.write_all(b"world").await.unwrap();
        drop(c);
        let mut r = Rewind::new(b"hello ".to_vec(), s);
        let mut all = String::new();
        r.read_to_string(&mut all).await.unwrap();
        assert_eq!(all, "hello world");
    }
}
