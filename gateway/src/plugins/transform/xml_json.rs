// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

//! `xml-json` (FuseOne's own, fuseone-gw only), after Gravitee's XML to
//! JSON policy: an XML answer (SOAP included) reaches the client as JSON.
//!
//! The document becomes `{"<root>": ...}`. An element with neither
//! attributes nor child elements is its text, trimmed; any other element
//! an object: attributes as `@name`, child elements by name (a list when
//! a name repeats), its text as `#text` (a list when child elements split
//! it). Values stay strings: no number or boolean is guessed, so leading
//! zeros and long identifiers are kept.
//!
//! Only the predefined entities and character references are read: a
//! document type's own entities are refused, never expanded. Nesting is
//! limited to [`MAX_DEPTH`] elements.
//!
//! The status is chosen with the headers, before the body is read: an
//! XML answer with status 500 (SOAP's faults) gets `fault_status`. If conversion
//! fails, the client gets `{"error_msg": ...}` with the status already chosen.
//! The converter checks only some XML rules. It accepts invalid element names.

use super::{response_body, xml_char};
use crate::plugins::{
    invalid, parse, BuildError, Consumers, Outcome, Plugin, PluginCtx, RequestInfo, ResponseHeader,
};
use quick_xml::events::Event;
use quick_xml::{Reader, XmlVersion};
use schemars::JsonSchema;
use serde::Deserialize;
use serde_json::{Map, Value};
use std::borrow::Cow;

const NAME: &str = "xml-json";

/// Deepest element nesting converted.
pub(crate) const MAX_DEPTH: usize = 128;
const DEFAULT_MAX_BODY: i64 = 8 << 20;

/// The configuration's JSON Schema.
pub(crate) fn schema() -> Value {
    crate::plugins::schema::of::<Conf>()
}

#[derive(Deserialize, JsonSchema)]
#[serde(deny_unknown_fields)]
struct Conf {
    /// Drop namespace prefixes from names, and the `xmlns` attributes.
    #[schemars(extend("default" = true))]
    strip_namespaces: Option<bool>,
    /// Answer with the content of a SOAP envelope's `Body` only.
    #[schemars(extend("default" = false))]
    unwrap_envelope: Option<bool>,
    /// Status of an XML answer the upstream sent with status 500 (a SOAP
    /// fault).
    #[schemars(range(min = 200, max = 599), extend("default" = 502))]
    fault_status: Option<i64>,
    /// Largest answer converted, in bytes, after decompression.
    #[schemars(range(min = 1, max = 67108864), extend("default" = 8388608))]
    max_body_size: Option<i64>,
}

/// How a document is converted.
#[derive(Clone, Copy, Debug)]
pub(crate) struct Options {
    pub strip_namespaces: bool,
    pub unwrap_envelope: bool,
}

pub struct XmlJson {
    options: Options,
    fault_status: u16,
    max_body: usize,
}

impl XmlJson {
    pub fn from_conf(conf: &Value) -> Result<Self, BuildError> {
        let c: Conf = parse(NAME, conf)?;
        let fault_status = c.fault_status.unwrap_or(502);
        if !(200..=599).contains(&fault_status) {
            return Err(invalid(NAME, "fault_status must be from 200 to 599"));
        }
        let max_body = c.max_body_size.unwrap_or(DEFAULT_MAX_BODY);
        if !(1..=response_body::MASK_LIMIT as i64).contains(&max_body) {
            return Err(invalid(
                NAME,
                format!(
                    "max_body_size must be from 1 to {}",
                    response_body::MASK_LIMIT
                ),
            ));
        }
        Ok(XmlJson {
            options: Options {
                strip_namespaces: c.strip_namespaces.unwrap_or(true),
                unwrap_envelope: c.unwrap_envelope.unwrap_or(false),
            },
            fault_status: fault_status as u16,
            max_body: max_body as usize,
        })
    }
}

/// `text/xml`, `application/xml` and any `+xml` media type
/// (`application/soap+xml`).
fn is_xml(content_type: &str) -> bool {
    let media = content_type
        .split(';')
        .next()
        .unwrap_or_default()
        .trim()
        .to_ascii_lowercase();
    media == "text/xml" || media == "application/xml" || media.ends_with("+xml")
}

/// An element being read.
struct Frame {
    name: String,
    fields: Map<String, Value>,
    has_fields: bool,
    texts: Vec<String>,
    text: String,
}

impl Frame {
    fn new(name: String) -> Self {
        Frame {
            name,
            fields: Map::new(),
            has_fields: false,
            texts: Vec::new(),
            text: String::new(),
        }
    }

    /// Ends a run of text (at a child element or the end tag).
    fn flush(&mut self) {
        let trimmed = self.text.trim_matches(is_xml_space);
        if !trimmed.is_empty() {
            self.texts.push(trimmed.to_string());
        }
        self.text.clear();
    }

    fn add(&mut self, key: String, value: Value) {
        self.has_fields = true;
        insert(&mut self.fields, key, value);
    }

    fn finish(mut self) -> (String, Value) {
        self.flush();
        if !self.has_fields {
            let text = self.texts.into_iter().next().unwrap_or_default();
            return (self.name, Value::String(text));
        }
        let mut texts = self.texts;
        match texts.len() {
            0 => {}
            1 => {
                let text = texts.pop().expect("one text");
                insert(&mut self.fields, "#text".into(), Value::String(text));
            }
            _ => {
                let list = texts.into_iter().map(Value::String).collect();
                insert(&mut self.fields, "#text".into(), Value::Array(list));
            }
        }
        (self.name, Value::Object(self.fields))
    }
}

fn is_xml_space(c: char) -> bool {
    matches!(c, ' ' | '\t' | '\r' | '\n')
}

/// A repeated name becomes a list, in document order.
fn insert(fields: &mut Map<String, Value>, key: String, value: Value) {
    match fields.get_mut(&key) {
        None => {
            fields.insert(key, value);
        }
        // converted elements are strings or objects: a list is a repeat
        Some(Value::Array(list)) => list.push(value),
        Some(existing) => {
            let first = existing.take();
            *existing = Value::Array(vec![first, value]);
        }
    }
}

/// The name a converted document uses for `qname`.
fn name(qname: &str, options: Options) -> String {
    match (options.strip_namespaces, qname.rsplit_once(':')) {
        (true, Some((_, local))) => local.to_string(),
        _ => qname.to_string(),
    }
}

fn local(qname: &str) -> &str {
    qname.rsplit_once(':').map_or(qname, |(_, l)| l)
}

/// Why a document was not converted.
#[derive(Debug, PartialEq)]
pub(crate) enum XmlError {
    NotUtf8,
    Malformed(String),
    UnknownEntity,
    TooDeep,
    NoRoot,
    SeveralRoots,
    TextOutsideRoot,
    Truncated,
    NotXmlChar,
}

impl std::fmt::Display for XmlError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            XmlError::NotUtf8 => f.write_str("the document is not UTF-8"),
            XmlError::Malformed(why) => write!(f, "malformed XML: {why}"),
            XmlError::UnknownEntity => f.write_str("an entity other than the predefined ones"),
            XmlError::TooDeep => write!(f, "elements nested deeper than {MAX_DEPTH}"),
            XmlError::NoRoot => f.write_str("no root element"),
            XmlError::SeveralRoots => f.write_str("more than one root element"),
            XmlError::TextOutsideRoot => f.write_str("text outside the root element"),
            XmlError::Truncated => f.write_str("the document ends inside an element"),
            XmlError::NotXmlChar => f.write_str("a character XML 1.0 does not allow"),
        }
    }
}

/// The JSON of an XML document.
pub(crate) fn convert(xml: &[u8], options: Options) -> Result<Value, XmlError> {
    let xml = std::str::from_utf8(xml).map_err(|_| XmlError::NotUtf8)?;
    let mut reader = Reader::from_str(xml);
    let malformed = |e: quick_xml::Error| XmlError::Malformed(e.to_string());
    let mut stack: Vec<Frame> = Vec::new();
    let mut root: Option<(String, Value)> = None;
    loop {
        let event = reader.read_event().map_err(malformed)?;
        match event {
            Event::Start(_) | Event::Empty(_) if stack.is_empty() && root.is_some() => {
                return Err(XmlError::SeveralRoots);
            }
            Event::Start(e) => {
                if stack.len() == MAX_DEPTH {
                    return Err(XmlError::TooDeep);
                }
                let frame = open(&e, options)?;
                if let Some(parent) = stack.last_mut() {
                    parent.flush();
                }
                stack.push(frame);
            }
            Event::Empty(e) => {
                if stack.len() == MAX_DEPTH {
                    return Err(XmlError::TooDeep);
                }
                let (key, value) = open(&e, options)?.finish();
                match stack.last_mut() {
                    Some(parent) => {
                        parent.flush();
                        parent.add(key, value);
                    }
                    None => root = Some((key, value)),
                }
            }
            Event::End(_) => {
                let (key, value) = stack.pop().expect("checked by the reader").finish();
                match stack.last_mut() {
                    Some(parent) => parent.add(key, value),
                    None => root = Some((key, value)),
                }
            }
            Event::Text(t) => {
                let text = xml_text(t.xml_content(XmlVersion::Implicit1_0))?;
                match stack.last_mut() {
                    Some(frame) => frame.text.push_str(&text),
                    None if text.trim_matches(is_xml_space).is_empty() => {}
                    None => return Err(XmlError::TextOutsideRoot),
                }
            }
            Event::CData(t) => match stack.last_mut() {
                Some(frame) => frame
                    .text
                    .push_str(&xml_text(t.xml_content(XmlVersion::Implicit1_0))?),
                None => return Err(XmlError::TextOutsideRoot),
            },
            Event::GeneralRef(r) => {
                let resolved = match r.resolve_char_ref().map_err(malformed)? {
                    Some(c) if xml_char(c) => c.to_string(),
                    Some(_) => return Err(XmlError::NotXmlChar),
                    None => quick_xml::escape::resolve_predefined_entity(&r)
                        .ok_or(XmlError::UnknownEntity)?
                        .to_string(),
                };
                match stack.last_mut() {
                    Some(frame) => frame.text.push_str(&resolved),
                    None => return Err(XmlError::TextOutsideRoot),
                }
            }
            Event::Comment(_) | Event::Decl(_) | Event::PI(_) | Event::DocType(_) => {}
            Event::Eof => break,
        }
    }
    if !stack.is_empty() {
        return Err(XmlError::Truncated);
    }
    let (key, value) = root.ok_or(XmlError::NoRoot)?;
    if options.unwrap_envelope {
        if let Some(body) = envelope_body(&key, &value) {
            return Ok(body);
        }
    }
    let mut doc = Map::new();
    doc.insert(key, value);
    Ok(Value::Object(doc))
}

/// `text`, a run of text or an attribute's value once its references are
/// resolved, unless it holds a character XML 1.0 does not allow: whether
/// written as it is or as a reference (`&#1;`).
fn xml_text(text: Cow<'_, str>) -> Result<Cow<'_, str>, XmlError> {
    if text.chars().all(xml_char) {
        Ok(text)
    } else {
        Err(XmlError::NotXmlChar)
    }
}

/// A frame for an element: its name and attributes.
fn open(e: &quick_xml::events::BytesStart, options: Options) -> Result<Frame, XmlError> {
    let malformed = |e: String| XmlError::Malformed(e);
    let qname = std::str::from_utf8(e.name().as_ref().as_bytes())
        .map_err(|_| XmlError::NotUtf8)?
        .to_string();
    let mut frame = Frame::new(name(&qname, options));
    for attr in e.attributes() {
        let attr = attr.map_err(|e| malformed(e.to_string()))?;
        let key: &str = attr.key.as_ref();
        let value = attr
            .normalized_value(XmlVersion::Implicit1_0)
            .map_err(|e| match e {
                quick_xml::Error::Escape(quick_xml::escape::EscapeError::UnrecognizedEntity(
                    ..,
                )) => XmlError::UnknownEntity,
                e => malformed(e.to_string()),
            })?;
        let value = xml_text(value)?;
        // Check namespace declarations even when the JSON omits them.
        if options.strip_namespaces && (key == "xmlns" || key.starts_with("xmlns:")) {
            continue;
        }
        frame.add(
            format!("@{}", name(key, options)),
            Value::String(value.into_owned()),
        );
    }
    Ok(frame)
}

/// The content of `Envelope`'s single `Body`, whatever their prefixes.
fn envelope_body(key: &str, value: &Value) -> Option<Value> {
    if local(key) != "Envelope" {
        return None;
    }
    let fields = value.as_object()?;
    let mut bodies = fields.iter().filter(|(k, _)| local(k) == "Body");
    let (_, body) = bodies.next()?;
    if bodies.next().is_some() {
        return None;
    }
    Some(match body {
        Value::Object(content) => Value::Object(content.clone()),
        Value::String(_) => Value::Object(Map::new()),
        // several Body elements
        _ => return None,
    })
}

impl Plugin for XmlJson {
    fn name(&self) -> &'static str {
        NAME
    }
    fn priority(&self) -> i32 {
        // before script's body phase (400) and data-masking (110): they
        // see JSON
        450
    }
    fn access(&self, _: &RequestInfo, _: &mut PluginCtx, _: &Consumers) -> Outcome {
        Outcome::Continue
    }
    fn request_phase(&self) -> bool {
        false
    }
    fn on_response(&self) -> bool {
        true
    }
    fn header_filter(
        &self,
        req: &RequestInfo,
        resp: &mut ResponseHeader,
        ctx: &mut PluginCtx,
    ) -> Option<usize> {
        let status = resp.status.as_u16();
        if req.method == "HEAD" || matches!(status, 204 | 304) || status < 200 {
            return None;
        }
        let mut types = resp.headers.get_all("content-type").iter();
        let (Some(ct), None) = (types.next(), types.next()) else {
            return None;
        };
        if !ct.to_str().is_ok_and(is_xml) {
            return None;
        }
        let _ = resp.insert_header("content-type", "application/json");
        for h in ["content-length", "last-modified", "etag"] {
            resp.remove_header(h);
        }
        if status == 500 {
            let _ = resp.set_status(self.fault_status);
        }
        response_body::remember(resp, ctx);
        resp.remove_header("content-encoding");
        ctx.response_mask_limit = Some(
            ctx.response_mask_limit
                .map_or(self.max_body, |limit| limit.min(self.max_body)),
        );
        if !response_body::supported(ctx) {
            response_body::discard(ctx, response_body::Discard::UnsupportedEncoding);
            let _ = resp.set_status(502);
        }
        Some(self.max_body)
    }
    fn body_filter(&self, body: &mut Vec<u8>, ctx: &mut PluginCtx) {
        if !response_body::decode_once(body, ctx, self.max_body) || body.is_empty() {
            return;
        }
        *body = match convert(body, self.options) {
            Ok(doc) => doc.to_string().into_bytes(),
            Err(e) => {
                log::warn!("{NAME}: the answer was not converted: {e}");
                let msg = format!("the upstream's answer is not valid XML: {e}");
                format!("{}\n", serde_json::json!({ "error_msg": msg })).into_bytes()
            }
        };
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    const STRIP: Options = Options {
        strip_namespaces: true,
        unwrap_envelope: false,
    };

    fn json(xml: &str) -> Value {
        convert(xml.as_bytes(), STRIP).unwrap()
    }

    fn refused(conf: Value) -> String {
        match XmlJson::from_conf(&conf) {
            Err(BuildError::Invalid(why)) => why,
            Err(_) => panic!("{conf}: not invalid"),
            Ok(_) => panic!("{conf}: accepted"),
        }
    }

    #[test]
    fn elements_attributes_and_text() {
        assert_eq!(json("<a>1</a>"), json!({"a": "1"}));
        assert_eq!(json("<a/>"), json!({"a": ""}));
        assert_eq!(json("<a>  007 \n</a>"), json!({"a": "007"}));
        assert_eq!(
            json(r#"<a id="7"><b>x</b><b>y</b><c/></a>"#),
            json!({"a": {"@id": "7", "b": ["x", "y"], "c": ""}})
        );
        assert_eq!(
            json(r#"<p n="1">one <b>two</b> three</p>"#),
            json!({"p": {"@n": "1", "b": "two", "#text": ["one", "three"]}})
        );
        assert_eq!(
            json(r#"<a k="v">t</a>"#),
            json!({"a": {"@k": "v", "#text": "t"}})
        );
        // three repeats stay one list
        assert_eq!(
            json("<l><i>1</i><i>2</i><i>3</i></l>"),
            json!({"l": {"i": ["1", "2", "3"]}})
        );
        // entities, character references, CDATA, comments
        assert_eq!(
            json(r#"<a t="&lt;&#65;&quot;">x &amp; y<!-- no --><![CDATA[ <z> ]]>&#x263A;</a>"#),
            json!({"a": {"@t": "<A\"", "#text": "x & y <z> \u{263A}"}})
        );
        // a declaration, a BOM, a document type, processing instructions
        assert_eq!(
            json("\u{FEFF}<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<!DOCTYPE a><?pi x?><a>1</a>\n"),
            json!({"a": "1"})
        );
    }

    #[test]
    fn namespaces_and_envelopes() {
        let soap = r#"<soap:Envelope xmlns:soap="http://schemas.xmlsoap.org/soap/envelope/">
            <soap:Header/>
            <soap:Body><m:GetUserResponse xmlns:m="urn:u"><m:id>0042</m:id></m:GetUserResponse></soap:Body>
        </soap:Envelope>"#;
        assert_eq!(
            json(soap),
            json!({"Envelope": {"Header": "", "Body": {"GetUserResponse": {"id": "0042"}}}})
        );
        let kept = Options {
            strip_namespaces: false,
            unwrap_envelope: false,
        };
        assert_eq!(
            convert(soap.as_bytes(), kept).unwrap()["soap:Envelope"]["soap:Body"],
            json!({"m:GetUserResponse": {"@xmlns:m": "urn:u", "m:id": "0042"}})
        );
        let unwrap = Options {
            strip_namespaces: true,
            unwrap_envelope: true,
        };
        assert_eq!(
            convert(soap.as_bytes(), unwrap).unwrap(),
            json!({"GetUserResponse": {"id": "0042"}})
        );
        // prefixes are not needed to find the body
        let unwrap_kept = Options {
            strip_namespaces: false,
            unwrap_envelope: true,
        };
        assert_eq!(
            convert(soap.as_bytes(), unwrap_kept).unwrap(),
            json!({"m:GetUserResponse": {"@xmlns:m": "urn:u", "m:id": "0042"}})
        );
        let fault = r#"<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope"><s:Body>
            <s:Fault><s:Code><s:Value>s:Sender</s:Value></s:Code></s:Fault></s:Body></s:Envelope>"#;
        assert_eq!(
            convert(fault.as_bytes(), unwrap).unwrap(),
            json!({"Fault": {"Code": {"Value": "s:Sender"}}})
        );
        // an empty body, and documents that are not envelopes
        assert_eq!(
            convert(b"<Envelope><Body/></Envelope>", unwrap).unwrap(),
            json!({})
        );
        assert_eq!(
            convert(b"<doc><Body>1</Body></doc>", unwrap).unwrap(),
            json!({"doc": {"Body": "1"}})
        );
        assert_eq!(
            convert(b"<Envelope><Body/><Body/></Envelope>", unwrap).unwrap(),
            json!({"Envelope": {"Body": ["", ""]}})
        );
    }

    #[test]
    fn documents_that_are_not_converted() {
        let err = |xml: &[u8]| convert(xml, STRIP).unwrap_err();
        assert_eq!(err(b"\xff<a/>"), XmlError::NotUtf8);
        assert!(matches!(err(b"<a><b></a>"), XmlError::Malformed(_)));
        assert!(matches!(err(b"<a>x & y</a>"), XmlError::Malformed(_)));
        assert_eq!(err(b"<a>&ext;</a>"), XmlError::UnknownEntity);
        assert_eq!(err(b"<a t=\"&ext;\"/>"), XmlError::UnknownEntity);
        // a document type's entities are not expanded
        assert_eq!(
            err(b"<!DOCTYPE a [<!ENTITY x \"boom\">]><a>&x;</a>"),
            XmlError::UnknownEntity
        );
        assert_eq!(err(b"<a><b>"), XmlError::Truncated);
        assert_eq!(err(b""), XmlError::NoRoot);
        assert_eq!(err(b"<!-- only -->"), XmlError::NoRoot);
        assert_eq!(err(b"<a/><b/>"), XmlError::SeveralRoots);
        assert_eq!(err(b"<a/>tail"), XmlError::TextOutsideRoot);
        assert!(matches!(
            err(br#"<a x="1" x="2"/>"#),
            XmlError::Malformed(_)
        ));
        let deep = |n: usize| format!("{}{}", "<a>".repeat(n), "</a>".repeat(n));
        assert!(convert(deep(MAX_DEPTH).as_bytes(), STRIP).is_ok());
        assert_eq!(err(deep(MAX_DEPTH + 1).as_bytes()), XmlError::TooDeep);
        let deep_empty = format!(
            "{}<b/>{}",
            "<a>".repeat(MAX_DEPTH),
            "</a>".repeat(MAX_DEPTH)
        );
        assert_eq!(err(deep_empty.as_bytes()), XmlError::TooDeep);
    }

    #[test]
    fn characters_xml_1_0_forbids_are_refused() {
        let err = |xml: &[u8]| convert(xml, STRIP).unwrap_err();
        // by reference, in text and in attributes
        for xml in [
            &b"<a>&#1;</a>"[..],
            b"<a>&#x1;</a>",
            b"<a>&#xFFFE;</a>",
            b"<a t=\"&#1;\"/>",
            b"<a><b t=\"x&#x1F;\">ok</b></a>",
            // and as they are
            b"<a>\x01</a>",
            b"<a t=\"\x0b\"/>",
            b"<a><![CDATA[\x02]]></a>",
        ] {
            assert_eq!(
                err(xml),
                XmlError::NotXmlChar,
                "{}",
                String::from_utf8_lossy(xml)
            );
        }
        // the characters XML allows, referenced or not
        let ok = convert(
            "<a t=\"&#9;&#xA;\">&#xD7FF;&#x10FFFF;\u{E000}\t</a>".as_bytes(),
            STRIP,
        )
        .unwrap();
        assert_eq!(ok["a"]["#text"], "\u{D7FF}\u{10FFFF}\u{E000}");
        assert_eq!(ok["a"]["@t"], "\t\n");
    }

    #[test]
    fn stripped_namespace_declarations_are_checked() {
        for xml in [
            r#"<a xmlns="urn:x&#1;"/>"#,
            "<a xmlns=\"urn:x\x01\"/>",
            r#"<a><p:b xmlns:p="urn:x&#xFFFE;">ok</p:b></a>"#,
            "<a><p:b xmlns:p=\"urn:x\x1F\">ok</p:b></a>",
        ] {
            for strip_namespaces in [false, true] {
                let options = Options {
                    strip_namespaces,
                    ..STRIP
                };
                assert_eq!(
                    convert(xml.as_bytes(), options),
                    Err(XmlError::NotXmlChar),
                    "{xml:?}, strip_namespaces={strip_namespaces}"
                );
            }
        }
        assert_eq!(
            json(r#"<a xmlns="urn:x" xmlns:p="urn:y"><p:b>ok</p:b></a>"#),
            json!({"a": {"b": "ok"}})
        );
    }

    #[test]
    fn the_configuration_is_checked() {
        assert!(refused(json!({"fault_status": 199})).contains("fault_status"));
        assert!(refused(json!({"fault_status": 600})).contains("fault_status"));
        assert!(refused(json!({"max_body_size": 0})).contains("max_body_size"));
        assert!(refused(json!({"max_body_size": 67108865})).contains("max_body_size"));
        assert!(refused(json!({"strip": true})).contains("strip"));
        let p = XmlJson::from_conf(&json!({})).unwrap();
        assert_eq!((p.fault_status, p.max_body), (502, 8 << 20));
        assert!(p.options.strip_namespaces && !p.options.unwrap_envelope);
    }

    #[test]
    fn xml_media_types() {
        for ct in [
            "text/xml",
            "application/xml; charset=utf-8",
            "Application/SOAP+XML; action=x",
        ] {
            assert!(is_xml(ct), "{ct}");
        }
        for ct in [
            "application/json",
            "text/html",
            "application/xml-dtd",
            "text/xmlx",
        ] {
            assert!(!is_xml(ct), "{ct}");
        }
    }

    fn header(
        conf: Value,
        status: u16,
        headers: &[(&str, &str)],
        method: &str,
    ) -> (Option<usize>, ResponseHeader, PluginCtx) {
        let p = XmlJson::from_conf(&conf).unwrap();
        let mut resp = ResponseHeader::build(status, None).unwrap();
        for (k, v) in headers {
            resp.append_header(k.to_string(), *v).unwrap();
        }
        let req = crate::plugins::testutil::Req::get("/").method(method);
        let mut ctx = PluginCtx::default();
        let wanted = p.header_filter(&req.info(), &mut resp, &mut ctx);
        (wanted, resp, ctx)
    }

    fn get<'a>(resp: &'a ResponseHeader, name: &str) -> Option<&'a str> {
        resp.headers.get(name).and_then(|v| v.to_str().ok())
    }

    #[test]
    fn the_answers_converted_and_their_headers() {
        let xml = [
            ("content-type", "text/xml; charset=utf-8"),
            ("content-length", "9"),
            ("etag", "\"e\""),
        ];
        let (wanted, resp, ctx) = header(json!({"max_body_size": 100}), 200, &xml, "GET");
        assert_eq!(wanted, Some(100));
        assert_eq!(get(&resp, "content-type"), Some("application/json"));
        assert_eq!(
            (get(&resp, "content-length"), get(&resp, "etag")),
            (None, None)
        );
        assert_eq!(ctx.response_mask_limit, Some(100));
        // faults
        let (_, resp, _) = header(json!({}), 500, &xml, "GET");
        assert_eq!(resp.status.as_u16(), 502);
        let (_, resp, _) = header(json!({"fault_status": 500}), 500, &xml, "POST");
        assert_eq!(resp.status.as_u16(), 500);
        let (_, resp, _) = header(json!({}), 503, &xml, "GET");
        assert_eq!(resp.status.as_u16(), 503);
        // not converted
        for (status, headers, method) in [
            (200, &[("content-type", "application/json")][..], "GET"),
            (200, &[][..], "GET"),
            (
                200,
                &[("content-type", "text/xml"), ("content-type", "text/xml")][..],
                "GET",
            ),
            (200, &xml[..], "HEAD"),
            (204, &xml[..], "GET"),
            (304, &xml[..], "GET"),
        ] {
            let (wanted, resp, _) = header(json!({}), status, headers, method);
            assert_eq!(wanted, None, "{status} {headers:?} {method}");
            assert_eq!(get(&resp, "content-type"), headers.first().map(|(_, v)| *v));
        }
        // an encoding the gateway cannot read
        let (_, resp, ctx) = header(
            json!({}),
            200,
            &[("content-type", "text/xml"), ("content-encoding", "zstd")],
            "GET",
        );
        assert_eq!(resp.status.as_u16(), 502);
        assert_eq!(
            ctx.response_body_discarded,
            Some(response_body::Discard::UnsupportedEncoding)
        );
    }

    #[test]
    fn bodies_are_decoded_and_converted() {
        use flate2::{write::GzEncoder, Compression};
        use std::io::Write;
        let p = XmlJson::from_conf(&json!({})).unwrap();
        let mut gz = GzEncoder::new(Vec::new(), Compression::default());
        gz.write_all(b"<a>1</a>").unwrap();
        let mut body = gz.finish().unwrap();
        let mut ctx = PluginCtx {
            response_encoding: Some("gzip".into()),
            ..PluginCtx::default()
        };
        p.body_filter(&mut body, &mut ctx);
        assert_eq!(body, br#"{"a":"1"}"#);

        let mut body = b"<a>".to_vec();
        p.body_filter(&mut body, &mut PluginCtx::default());
        let answer: Value = serde_json::from_slice(&body).unwrap();
        assert!(answer["error_msg"]
            .as_str()
            .unwrap()
            .contains("ends inside an element"));

        let mut body = Vec::new();
        p.body_filter(&mut body, &mut PluginCtx::default());
        assert!(body.is_empty());
    }
}
