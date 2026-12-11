//! A wasi:http proxy for testing watigo's WASI. Its routes:
//!
//! - /echo: 200, the request's method, path and x-in header in response
//!   headers, and its body upper-cased.
//! - /fetch: sends a request to the URL in the x-target header, with this
//!   request's method and body, and responds with the upstream's status,
//!   x-test header and body. An error is a 502 with the error-code. It
//!   sends the request, then writes the body: a body buffers only 1MiB
//!   until it's sent, as in wasmtime.
//! - /early: writes and finishes the body before setting the response.
//! - /trailers: a body in three writes, and a trailer.
//! - /fail: responds with an error-code.
//! - /trap: panics without responding.
//! - /peek: starts a read of the request body without waiting for it,
//!   drops the body, and responds "peeked".
//! - /clone: clones the request's headers, appends x-size bytes to the
//!   clone, and responds "grown".
//! - /info: responds with the request's scheme, authority and method.
//! - /content-length: responds "hello" with a content-length header of each
//!   value in x-cl (comma-separated).
//! - /unfinished: sets the response, writes "partial", and drops the body
//!   without finishing it.
//! - /unfinished-trap: sets the response, writes "partial", and panics.
//! - /no-response: returns without setting the response.
//! - /keep: keeps the response-outparam and returns without setting it;
//!   /set-kept, in a later call, sets the one kept.
//!
//! These use streams without blocking, as async runtimes do:
//!
//! - /poll-stdin: polls stdin and a 200 ms timer; responds "timer", or
//!   "stdin:" and what it read.
//! - /two: GETs the x-target-a and x-target-b URLs at once, reads both
//!   bodies as they become ready, and responds with the chunks in the
//!   order read: "a:...,b:...".
//! - /duplex: POSTs to x-target, writing "ping1", "ping2", "ping3" while
//!   reading the response, and responds with what it read.

wit_bindgen::generate!({ world: "proxy", path: "wit", generate_all });

use exports::wasi::http::incoming_handler::Guest;
use wasi::http::outgoing_handler;
use wasi::http::types::{
    ErrorCode, Fields, IncomingBody, IncomingRequest, Method, OutgoingBody, OutgoingRequest,
    OutgoingResponse, ResponseOutparam, Scheme,
};
use wasi::clocks::monotonic_clock;
use wasi::http::types::FutureIncomingResponse;
use wasi::io::poll::{self, Pollable};
use wasi::io::streams::{InputStream, OutputStream, StreamError};

struct Component;

thread_local! {
    static KEPT: std::cell::RefCell<Option<ResponseOutparam>> = const { std::cell::RefCell::new(None) };
}

fn read_all(s: &InputStream) -> Vec<u8> {
    let mut out = Vec::new();
    loop {
        match s.blocking_read(64 * 1024) {
            Ok(b) => out.extend_from_slice(&b),
            Err(StreamError::Closed) => return out,
            Err(e) => panic!("read: {e:?}"),
        }
    }
}

fn write_all(s: &OutputStream, mut b: &[u8]) {
    while !b.is_empty() {
        let n = (s.check_write().unwrap() as usize).min(b.len()).min(4096);
        if n == 0 {
            s.subscribe().block();
            continue;
        }
        s.write(&b[..n]).unwrap();
        b = &b[n..];
    }
    s.blocking_flush().unwrap();
}

fn request_body(req: &IncomingRequest) -> Vec<u8> {
    let body = req.consume().unwrap();
    let data = {
        let s = body.stream().unwrap();
        read_all(&s)
    };
    IncomingBody::finish(body);
    data
}

fn header(fields: &Fields, name: &str) -> Option<String> {
    fields.get(name).first().map(|v| String::from_utf8_lossy(v).into_owned())
}

fn method_name(m: &Method) -> String {
    match m {
        Method::Get => "GET".into(),
        Method::Post => "POST".into(),
        Method::Put => "PUT".into(),
        Method::Other(s) => s.clone(),
        _ => "OTHER".into(),
    }
}

fn respond(out: ResponseOutparam, status: u16, headers: &[(&str, &str)], body: &[u8]) {
    let h = Fields::new();
    for (k, v) in headers {
        h.append(k, v.as_bytes()).unwrap();
    }
    let resp = OutgoingResponse::new(h);
    resp.set_status_code(status).unwrap();
    let b = resp.body().unwrap();
    ResponseOutparam::set(out, Ok(resp));
    {
        let s = b.write().unwrap();
        write_all(&s, body);
    }
    OutgoingBody::finish(b, None).unwrap();
}

fn fetch(req: &IncomingRequest) -> Result<(u16, Option<String>, Vec<u8>), ErrorCode> {
    let target = header(&req.headers(), "x-target").expect("x-target");
    let (scheme, rest) = target.split_once("://").unwrap();
    let (authority, path) = match rest.find('/') {
        Some(i) => (&rest[..i], &rest[i..]),
        None => (rest, "/"),
    };
    let method = req.method();
    let body = request_body(req);

    let out = OutgoingRequest::new(Fields::from_list(&[("x-test".into(), b"from-guest".to_vec())]).unwrap());
    out.set_method(&method).unwrap();
    out.set_scheme(Some(&if scheme == "https" { Scheme::Https } else { Scheme::Http })).unwrap();
    out.set_authority(Some(authority)).unwrap();
    out.set_path_with_query(Some(path)).unwrap();
    let ob = out.body().unwrap();
    // The request is sent, then its body written as the client reads it.
    let fut = outgoing_handler::handle(out, None)?;
    {
        let s = ob.write().unwrap();
        write_all(&s, &body);
    }
    OutgoingBody::finish(ob, None).unwrap();
    let resp = loop {
        if let Some(r) = fut.get() {
            break r.unwrap()?;
        }
        fut.subscribe().block();
    };
    let status = resp.status();
    let x = header(&resp.headers(), "x-test");
    let ib = resp.consume().unwrap();
    let data = {
        let s = ib.stream().unwrap();
        read_all(&s)
    };
    IncomingBody::finish(ib);
    Ok((status, x, data))
}

fn new_request(target: &str, method: &Method) -> OutgoingRequest {
    let (scheme, rest) = target.split_once("://").unwrap();
    let (authority, path) = match rest.find('/') {
        Some(i) => (&rest[..i], &rest[i..]),
        None => (rest, "/"),
    };
    let out = OutgoingRequest::new(Fields::new());
    out.set_method(method).unwrap();
    out.set_scheme(Some(&if scheme == "https" { Scheme::Https } else { Scheme::Http })).unwrap();
    out.set_authority(Some(authority)).unwrap();
    out.set_path_with_query(Some(path)).unwrap();
    out
}

fn wait_response(fut: &FutureIncomingResponse) -> wasi::http::types::IncomingResponse {
    loop {
        if let Some(r) = fut.get() {
            return r.unwrap().unwrap();
        }
        fut.subscribe().block();
    }
}

fn poll_stdin() -> String {
    let stdin = wasi::cli::stdin::get_stdin();
    let ready = {
        let s = stdin.subscribe();
        let t = monotonic_clock::subscribe_duration(200_000_000);
        poll::poll(&[&s, &t])
    };
    if !ready.contains(&0) {
        return "timer".into();
    }
    match stdin.read(100) {
        Ok(b) => format!("stdin:{}", String::from_utf8_lossy(&b)),
        Err(e) => format!("stdin:{e:?}"),
    }
}

fn two(req: &IncomingRequest) -> String {
    let h = req.headers();
    let fa = outgoing_handler::handle(new_request(&header(&h, "x-target-a").unwrap(), &Method::Get), None).unwrap();
    let fb = outgoing_handler::handle(new_request(&header(&h, "x-target-b").unwrap(), &Method::Get), None).unwrap();
    let (ra, rb) = (wait_response(&fa), wait_response(&fb));
    let (ba, bb) = (ra.consume().unwrap(), rb.consume().unwrap());
    let (sa, sb) = (ba.stream().unwrap(), bb.stream().unwrap());
    let streams = [&sa, &sb];
    let names = ["a", "b"];
    let mut open = [true, true];
    let mut log = Vec::new();
    while open.iter().any(|o| *o) {
        let ready: Vec<usize> = {
            let subs: Vec<(usize, Pollable)> =
                (0..2).filter(|i| open[*i]).map(|i| (i, streams[i].subscribe())).collect();
            let refs: Vec<&Pollable> = subs.iter().map(|(_, p)| p).collect();
            poll::poll(&refs).iter().map(|r| subs[*r as usize].0).collect()
        };
        for i in ready {
            match streams[i].read(4096) {
                Ok(b) if !b.is_empty() => log.push(format!("{}:{}", names[i], String::from_utf8_lossy(&b))),
                Ok(_) => {}
                Err(StreamError::Closed) => open[i] = false,
                Err(e) => panic!("read: {e:?}"),
            }
        }
    }
    log.join(",")
}

fn duplex(req: &IncomingRequest) -> Vec<u8> {
    let out = new_request(&header(&req.headers(), "x-target").unwrap(), &Method::Post);
    let mut body = Some(out.body().unwrap());
    let fut = outgoing_handler::handle(out, None).unwrap();
    let resp = wait_response(&fut);
    let ib = resp.consume().unwrap();
    let rs = ib.stream().unwrap();
    let mut ws = Some(body.as_ref().unwrap().write().unwrap());
    let mut pings = ["ping1", "ping2", "ping3"].into_iter();
    let mut got = Vec::new();
    loop {
        let ready = {
            let rp = rs.subscribe();
            let wp = ws.as_ref().map(|w| w.subscribe());
            let mut ps = vec![&rp];
            if let Some(w) = &wp {
                ps.push(w);
            }
            poll::poll(&ps)
        };
        if ready.contains(&0) {
            match rs.read(4096) {
                Ok(b) => got.extend(b),
                Err(StreamError::Closed) => break,
                Err(e) => panic!("read: {e:?}"),
            }
        }
        if ready.contains(&1) {
            match pings.next() {
                Some(p) => {
                    let w = ws.as_ref().unwrap();
                    assert!(w.check_write().unwrap() >= p.len() as u64);
                    w.write(p.as_bytes()).unwrap();
                    w.flush().unwrap();
                }
                None => {
                    ws = None;
                    OutgoingBody::finish(body.take().unwrap(), None).unwrap();
                }
            }
        }
    }
    got
}

impl Guest for Component {
    fn handle(req: IncomingRequest, out: ResponseOutparam) {
        let path = req.path_with_query().unwrap_or_default();
        let route = path.split('?').next().unwrap().to_string();
        match route.as_str() {
            "/echo" => {
                let m = method_name(&req.method());
                let x = header(&req.headers(), "x-in").unwrap_or_default();
                let body = request_body(&req).to_ascii_uppercase();
                respond(out, 200, &[("x-method", &m), ("x-path", &path), ("x-in", &x)], &body);
            }
            "/fetch" => match fetch(&req) {
                Ok((status, x, body)) => {
                    let x = x.unwrap_or_default();
                    respond(out, status, &[("x-upstream", &x)], &body)
                }
                Err(e) => respond(out, 502, &[], format!("{e:?}").as_bytes()),
            },
            "/early" => {
                let resp = OutgoingResponse::new(Fields::new());
                let b = resp.body().unwrap();
                {
                    let s = b.write().unwrap();
                    write_all(&s, b"written early");
                }
                OutgoingBody::finish(b, None).unwrap();
                ResponseOutparam::set(out, Ok(resp));
            }
            "/trailers" => {
                let resp = OutgoingResponse::new(Fields::new());
                let b = resp.body().unwrap();
                ResponseOutparam::set(out, Ok(resp));
                {
                    let s = b.write().unwrap();
                    for part in [&b"one "[..], b"two ", b"three"] {
                        write_all(&s, part);
                    }
                }
                let t = Fields::from_list(&[("x-trailer".into(), b"done".to_vec())]).unwrap();
                OutgoingBody::finish(b, Some(t)).unwrap();
            }
            "/clone" => {
                let headers = req.headers();
                let n: usize = header(&headers, "x-size").and_then(|s| s.parse().ok()).unwrap_or(0);
                let grown = headers.clone();
                grown.append("x-grown", &vec![b'v'; n]).unwrap();
                respond(out, 200, &[], b"grown");
            }
            "/peek" => {
                // Starts a read of the body, which waits for the client,
                // and drops it.
                let body = req.consume().unwrap();
                {
                    let s = body.stream().unwrap();
                    let _ = s.read(1);
                }
                drop(body);
                respond(out, 200, &[], b"peeked");
            }
            "/poll-stdin" => respond(out, 200, &[], poll_stdin().as_bytes()),
            "/two" => respond(out, 200, &[], two(&req).as_bytes()),
            "/duplex" => respond(out, 200, &[], &duplex(&req)),
            "/info" => {
                let info = format!("{:?} {:?} {}", req.scheme(), req.authority(), method_name(&req.method()));
                respond(out, 200, &[], info.as_bytes());
            }
            "/content-length" => {
                let cl = header(&req.headers(), "x-cl").unwrap_or_default();
                let h = Fields::new();
                for v in cl.split(',') {
                    h.append("content-length", v.as_bytes()).unwrap();
                }
                let resp = OutgoingResponse::new(h);
                let b = resp.body().unwrap();
                ResponseOutparam::set(out, Ok(resp));
                {
                    let s = b.write().unwrap();
                    write_all(&s, b"hello");
                }
                OutgoingBody::finish(b, None).unwrap();
            }
            "/unfinished" | "/unfinished-trap" => {
                let resp = OutgoingResponse::new(Fields::new());
                let b = resp.body().unwrap();
                ResponseOutparam::set(out, Ok(resp));
                {
                    let s = b.write().unwrap();
                    write_all(&s, b"partial");
                }
                if route == "/unfinished-trap" {
                    panic!("trap while writing the body");
                }
                drop(b);
            }
            "/no-response" => drop(out),
            "/keep" => KEPT.with(|k| *k.borrow_mut() = Some(out)),
            "/set-kept" => {
                let kept = KEPT.with(|k| k.borrow_mut().take()).expect("nothing kept");
                ResponseOutparam::set(kept, Ok(OutgoingResponse::new(Fields::new())));
                respond(out, 200, &[], b"set");
            }
            "/fail" => ResponseOutparam::set(out, Err(ErrorCode::InternalError(Some("boom".into())))),
            "/trap" => panic!("trap requested"),
            _ => respond(out, 404, &[], b"no such route"),
        }
    }
}

export!(Component);
