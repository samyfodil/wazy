//! A wasi:http 0.3 service for wazy's tests.
//!
//! GET /fetch sends a request to the URL in the x-upstream header and returns
//! the upstream's status and body. /proxy forwards the request -- method,
//! body and trailers -- to x-upstream and returns the upstream's response as
//! it is. /fields reports what wasi:http's fields, request-options and
//! setters accept and refuse. Anything else is echoed back: the method,
//! path, x-test header, body and x-trailer trailer, as a 201 with a
//! content-type header and an x-done trailer, the body written after handle
//! returns. /linger and /forever answer at once and keep their task running
//! after the body: /linger writes "linger done" to stderr 2 s later,
//! /forever never ends, and /spin never ends without ever waiting on the
//! host, yielding again and again.
use wasip3::clocks::monotonic_clock::wait_for;
use wasip3::http::client;
use wasip3::http::types::{ErrorCode, Fields, Method, Request, RequestOptions, Response, Scheme};
use wasip3::{wit_bindgen, wit_future, wit_stream};

wasip3::http::service::export!(Service);

struct Service;

impl wasip3::exports::http::handler::Guest for Service {
    async fn handle(request: Request) -> Result<Response, ErrorCode> {
        let path = request.get_path_with_query().unwrap_or_default();
        match path.as_str() {
            "/fetch" => return fetch(request).await,
            "/proxy" => return proxy(request).await,
            "/fields" => return fields(request).await,
            "/linger" => return linger(Linger::Once),
            "/forever" => return linger(Linger::Forever),
            "/spin" => return linger(Linger::Spin),
            _ => {}
        }
        let method = request.get_method();
        let x_test = request.get_headers().get("x-test");
        let (res_tx, res_rx) = wit_future::new(|| Ok(()));
        let (body, trailers) = Request::consume_body(request, res_rx);
        let body = body.collect().await;
        let trailer = match trailers.await? {
            Some(t) => t.get("x-trailer"),
            None => Vec::new(),
        };
        drop(res_tx);

        let out = format!(
            "{} {} x-test={:?} body={:?} trailer={:?}",
            method_name(&method),
            path,
            x_test.iter().map(|v| String::from_utf8_lossy(v).into_owned()).collect::<Vec<_>>(),
            String::from_utf8_lossy(&body),
            trailer.iter().map(|v| String::from_utf8_lossy(v).into_owned()).collect::<Vec<_>>(),
        );
        let headers = Fields::from_list(&[("content-type".into(), b"text/plain".to_vec())]).unwrap();
        let (mut tx, rx) = wit_stream::new();
        let (trailers_tx, trailers_rx) = wit_future::new(|| Ok(None));
        let (response, _) = Response::new(headers, Some(rx), trailers_rx);
        response.set_status_code(201).unwrap();
        wit_bindgen::spawn_local(async move {
            tx.write_all(out.into_bytes()).await;
            drop(tx);
            let t = Fields::from_list(&[("x-done".into(), b"yes".to_vec())]).unwrap();
            let _ = trailers_tx.write(Ok(Some(t))).await;
        });
        Ok(response)
    }
}

enum Linger {
    Once,
    Forever,
    Spin,
}

fn linger(mode: Linger) -> Result<Response, ErrorCode> {
    let (mut tx, rx) = wit_stream::new();
    let (trailers_tx, trailers_rx) = wit_future::new(|| Ok(None));
    let (response, _) = Response::new(Fields::new(), Some(rx), trailers_rx);
    drop(trailers_tx);
    wit_bindgen::spawn_local(async move {
        tx.write_all(b"lingering\n".to_vec()).await;
        drop(tx);
        loop {
            match mode {
                Linger::Spin => wit_bindgen::yield_async().await,
                _ => wait_for(2_000_000_000).await,
            }
            if let Linger::Once = mode {
                eprintln!("linger done");
                return;
            }
        }
    });
    Ok(response)
}

async fn fetch(request: Request) -> Result<Response, ErrorCode> {
    let upstream = request.get_headers().get("x-upstream");
    let url = String::from_utf8(upstream.into_iter().next().unwrap_or_default()).unwrap();
    let rest = url.strip_prefix("http://").unwrap();
    let (authority, path) = match rest.find('/') {
        Some(i) => (&rest[..i], &rest[i..]),
        None => (rest, "/"),
    };
    let (_, trailers_rx) = wit_future::new(|| Ok(None));
    let (out, _) = Request::new(Fields::new(), None, trailers_rx, None);
    out.set_method(&Method::Get).unwrap();
    out.set_scheme(Some(&Scheme::Http)).unwrap();
    out.set_authority(Some(authority)).unwrap();
    out.set_path_with_query(Some(path)).unwrap();
    let upstream = client::send(out).await?;
    let status = upstream.get_status_code();
    let (res_tx, res_rx) = wit_future::new(|| Ok(()));
    let (body, _) = Response::consume_body(upstream, res_rx);
    let body = body.collect().await;
    drop(res_tx);

    let (mut tx, rx) = wit_stream::new();
    let (_, trailers_rx) = wit_future::new(|| Ok(None));
    let (response, _) = Response::new(Fields::new(), Some(rx), trailers_rx);
    response.set_status_code(status).unwrap();
    wit_bindgen::spawn_local(async move {
        tx.write_all(body).await;
    });
    Ok(response)
}

fn upstream(request: &Request) -> (String, String) {
    let url = request.get_headers().get("x-upstream");
    let url = String::from_utf8(url.into_iter().next().unwrap_or_default()).unwrap();
    let rest = url.strip_prefix("http://").unwrap();
    match rest.find('/') {
        Some(i) => (rest[..i].to_string(), rest[i..].to_string()),
        None => (rest.to_string(), "/".to_string()),
    }
}

async fn proxy(request: Request) -> Result<Response, ErrorCode> {
    let (authority, path) = upstream(&request);
    let method = request.get_method();
    let (res_tx, res_rx) = wit_future::new(|| Ok(()));
    let (body, trailers) = Request::consume_body(request, res_rx);
    let options = RequestOptions::new();
    options.set_connect_timeout(Some(5_000_000_000)).unwrap();
    options.set_first_byte_timeout(Some(5_000_000_000)).unwrap();
    let headers = Fields::from_list(&[("x-proxied".into(), b"1".to_vec())]).unwrap();
    let (out, sent) = Request::new(headers, Some(body), trailers, Some(options));
    out.set_method(&method).unwrap();
    out.set_scheme(Some(&Scheme::Http)).unwrap();
    out.set_authority(Some(&authority)).unwrap();
    out.set_path_with_query(Some(&path)).unwrap();
    let response = client::send(out).await?;
    sent.await?;
    drop(res_tx);
    Ok(response)
}

async fn fields(request: Request) -> Result<Response, ErrorCode> {
    let mut out = Vec::new();
    let f = Fields::new();
    f.append("a", b"1").unwrap();
    f.append("A", b"2").unwrap();
    out.push(format!("get={:?}", f.get("a")));
    f.set("b", &[b"x".to_vec(), b"y".to_vec()]).unwrap();
    out.push(format!("has={} {}", f.has("B"), f.has("z")));
    out.push(format!("get-and-delete={:?}", f.get_and_delete("a").unwrap()));
    let c = f.clone();
    c.delete("b").unwrap();
    out.push(format!("all={:?} clone={:?}", f.copy_all(), c.copy_all()));
    out.push(format!("forbidden={:?}", f.append("Connection", b"x")));
    out.push(format!("bad-name={:?}", f.append("a b", b"x")));
    out.push(format!("bad-value={:?}", f.set("a", &[b"x\ny".to_vec()])));
    out.push(format!("from-list={:?}", Fields::from_list(&[("te".into(), b"x".to_vec())]).err()));
    let headers = request.get_headers();
    out.push(format!("immutable={:?} {:?}", headers.append("x", b"y"), headers.delete("x-test")));
    out.push(format!("scheme={:?} authority={}", request.get_scheme(), request.get_authority().is_some()));

    let o = RequestOptions::new();
    o.set_between_bytes_timeout(Some(7)).unwrap();
    let o2 = o.clone();
    out.push(format!("between={:?} {:?} connect={:?}", o.get_between_bytes_timeout(), o2.get_between_bytes_timeout(), o.get_connect_timeout()));
    let (_, trailers_rx) = wit_future::new(|| Ok(None));
    let (r, _) = Request::new(Fields::new(), None, trailers_rx, Some(o));
    let got = r.get_options().unwrap();
    out.push(format!("options={:?} {:?}", got.get_between_bytes_timeout(), got.set_first_byte_timeout(Some(1))));
    out.push(format!("method={:?} {:?} {:?}", r.set_method(&Method::Other("bad method".into())), r.set_method(&Method::Other("PURGE".into())), r.get_method()));
    out.push(format!("path={:?} {:?}", r.set_path_with_query(Some("/a b")), r.get_path_with_query()));
    out.push(format!("authority={:?} {:?}", r.set_authority(Some("a/b")), r.get_authority()));
    out.push(format!("default-options={}", Request::new(Fields::new(), None, wit_future::new(|| Ok(None)).1, None).0.get_options().is_none()));

    let (_, trailers_rx) = wit_future::new(|| Ok(None));
    let (response, _) = Response::new(Fields::new(), None, trailers_rx);
    out.push(format!("status={:?} {:?} {}", response.set_status_code(42), response.set_status_code(299), response.get_status_code()));
    let headers = response.get_headers();
    out.push(format!("response-headers={:?}", headers.append("x", b"y")));

    // A body consumed by the guest that made it.
    let (mut tx, rx) = wit_stream::new();
    let (trailers_tx, trailers_rx) = wit_future::new(|| Ok(None));
    let (own, sent) = Response::new(Fields::new(), Some(rx), trailers_rx);
    let (res_tx, res_rx) = wit_future::new(|| Ok(()));
    let (body, trailers) = Response::consume_body(own, res_rx);
    wit_bindgen::spawn_local(async move {
        tx.write_all(b"mine".to_vec()).await;
        drop(tx);
        let t = Fields::from_list(&[("x-own".into(), b"1".to_vec())]).unwrap();
        let _ = trailers_tx.write(Ok(Some(t))).await;
    });
    let body = body.collect().await;
    let trailers = trailers.await.map(|t| t.map(|t| t.get("x-own")));
    drop(res_tx);
    out.push(format!("own-body={:?} {:?} {:?}", String::from_utf8_lossy(&body), trailers, sent.await));
    let (_, trailers_rx) = wit_future::new(|| Ok(None));
    let (empty, _) = Response::new(Fields::new(), None, trailers_rx);
    let (_, res_rx) = wit_future::new(|| Ok(()));
    let (body, trailers) = Response::consume_body(empty, res_rx);
    out.push(format!("no-body={:?} {:?}", body.collect().await, trailers.await.map(|t| t.is_none())));
    let report = out.join("\n");
    let (mut tx, rx) = wit_stream::new();
    let (_, trailers_rx) = wit_future::new(|| Ok(None));
    let (response, _) = Response::new(Fields::new(), Some(rx), trailers_rx);
    wit_bindgen::spawn_local(async move {
        tx.write_all(report.into_bytes()).await;
    });
    Ok(response)
}

fn method_name(m: &Method) -> String {
    match m {
        Method::Get => "GET".into(),
        Method::Head => "HEAD".into(),
        Method::Post => "POST".into(),
        Method::Put => "PUT".into(),
        Method::Delete => "DELETE".into(),
        Method::Connect => "CONNECT".into(),
        Method::Options => "OPTIONS".into(),
        Method::Trace => "TRACE".into(),
        Method::Patch => "PATCH".into(),
        Method::Other(s) => s.clone(),
    }
}
