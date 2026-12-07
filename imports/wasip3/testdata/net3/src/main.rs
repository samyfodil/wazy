//! net3 exercises wasi:sockets@0.3 for wazy's tests. Its arguments are a
//! TCP echo server's address and a UDP echo server's, both on loopback, and
//! a mode: "std" goes through Rust's std::net, "raw" calls the interface
//! through the wasip3 crate, where std does not reach, and "denied" is run
//! with no network allowed.
use std::io::{Read, Write};
use std::net::{Shutdown, SocketAddr, TcpListener, TcpStream, ToSocketAddrs, UdpSocket};

mod raw;

fn main() {
    let args: Vec<String> = std::env::args().collect();
    let tcp_echo: SocketAddr = args[1].parse().unwrap();
    let udp_echo: SocketAddr = args[2].parse().unwrap();
    match args[3].as_str() {
        "raw" => return raw::run(tcp_echo, udp_echo),
        "denied" => return raw::denied(),
        _ => {}
    }

    // A connection to the host's echo server.
    let mut s = TcpStream::connect(tcp_echo).unwrap();
    println!("peer matches: {}", s.peer_addr().unwrap() == tcp_echo);
    println!("local is loopback: {}", s.local_addr().unwrap().ip().is_loopback());
    s.write_all(b"hello over tcp").unwrap();
    s.shutdown(Shutdown::Write).unwrap();
    let mut got = String::new();
    s.read_to_string(&mut got).unwrap();
    println!("echoed: {got}");

    // A listener, and a connection to it from this same guest.
    let l = TcpListener::bind("127.0.0.1:0").unwrap();
    let addr = l.local_addr().unwrap();
    println!("listener port chosen: {}", addr.port() != 0);
    let mut c = TcpStream::connect(addr).unwrap();
    let (mut a, from) = l.accept().unwrap();
    println!("accepted from client: {}", from == c.local_addr().unwrap());
    c.write_all(b"ping").unwrap();
    let mut buf = [0u8; 4];
    a.read_exact(&mut buf).unwrap();
    println!("server read: {}", String::from_utf8_lossy(&buf));
    a.write_all(b"pong").unwrap();
    c.read_exact(&mut buf).unwrap();
    println!("client read: {}", String::from_utf8_lossy(&buf));
    drop(a);
    let mut rest = Vec::new();
    println!("eof after close: {}", c.read_to_end(&mut rest).map(|n| n == 0).unwrap_or(false));

    c.set_ttl(17).unwrap();
    println!("ttl: {}", c.ttl().unwrap());

    // A port nothing listens on.
    let free = TcpListener::bind("127.0.0.1:0").unwrap().local_addr().unwrap();
    println!("refused: {:?}", TcpStream::connect(free).map(|_| ()).map_err(|e| e.kind()));
    println!("in use: {:?}", TcpListener::bind(addr).map(|_| ()).map_err(|e| e.kind()));

    // UDP: to the host's echo server, unconnected and connected.
    let u = UdpSocket::bind("127.0.0.1:0").unwrap();
    u.send_to(b"hello over udp", udp_echo).unwrap();
    let mut dbuf = [0u8; 64];
    let (n, src) = u.recv_from(&mut dbuf).unwrap();
    println!("udp echoed: {} from echo: {}", String::from_utf8_lossy(&dbuf[..n]), src == udp_echo);
    u.connect(udp_echo).unwrap();
    println!("udp peer matches: {}", u.peer_addr().unwrap() == udp_echo);
    u.send(b"connected").unwrap();
    let n = u.recv(&mut dbuf).unwrap();
    println!("udp connected echo: {}", String::from_utf8_lossy(&dbuf[..n]));

    // UDP between two of the guest's own sockets.
    let v = UdpSocket::bind("127.0.0.1:0").unwrap();
    let w = UdpSocket::bind("127.0.0.1:0").unwrap();
    v.send_to(b"between", w.local_addr().unwrap()).unwrap();
    let (n, src) = w.recv_from(&mut dbuf).unwrap();
    println!("udp local: {} from v: {}", String::from_utf8_lossy(&dbuf[..n]), src == v.local_addr().unwrap());

    // Names.
    let named: Vec<SocketAddr> = "wazy.test:80".to_socket_addrs().unwrap().collect();
    println!("resolved: {named:?}");
    println!("literal: {:?}", "10.1.2.3:7".to_socket_addrs().unwrap().collect::<Vec<_>>());
    println!("unknown: {:?}", "nowhere.test:80".to_socket_addrs().map(|_| ()).map_err(|e| e.kind()));
}
