use std::fmt::Debug;
use std::future::{poll_fn, Future};
use std::net::SocketAddr;
use std::pin::pin;
use std::task::Poll;

use wasip3::clocks::monotonic_clock::{now, wait_for};
use wasip3::sockets::ip_name_lookup::resolve_addresses;
use wasip3::sockets::types::{
    IpAddressFamily as Family, IpSocketAddress as Addr, Ipv4SocketAddress, Ipv6SocketAddress, TcpSocket, UdpSocket,
};
use wasip3::wit_bindgen::block_on;
use wasip3::wit_stream;

fn v4(a: [u8; 4], port: u16) -> Addr {
    Addr::Ipv4(Ipv4SocketAddress { port, address: (a[0], a[1], a[2], a[3]) })
}

fn v6(w: [u16; 8], port: u16) -> Addr {
    Addr::Ipv6(Ipv6SocketAddress {
        port,
        flow_info: 0,
        address: (w[0], w[1], w[2], w[3], w[4], w[5], w[6], w[7]),
        scope_id: 0,
    })
}

fn addr(a: SocketAddr) -> Addr {
    match a {
        SocketAddr::V4(a) => v4(a.ip().octets(), a.port()),
        SocketAddr::V6(a) => v6(a.ip().segments(), a.port()),
    }
}

/// same reports whether a and b print alike: the bindings' types have no
/// PartialEq.
fn same(a: &impl Debug, b: &impl Debug) -> bool {
    format!("{a:?}") == format!("{b:?}")
}

/// first is a's output, or None once b finishes first: a is then dropped,
/// which cancels its call.
async fn first<A: Future, B: Future>(a: A, b: B) -> Option<A::Output> {
    let mut a = pin!(a);
    let mut b = pin!(b);
    poll_fn(|cx| {
        if let Poll::Ready(v) = a.as_mut().poll(cx) {
            return Poll::Ready(Some(v));
        }
        if b.as_mut().poll(cx).is_ready() {
            return Poll::Ready(None);
        }
        Poll::Pending
    })
    .await
}

const SOON: u64 = 20_000_000;

/// spin keeps the guest busy for ns without yielding, so nothing the host
/// finishes meanwhile reaches it until it is done.
fn spin(ns: u64) {
    let end = now() + ns;
    while now() < end {}
}

pub fn denied() {
    println!("tcp: {:?}", TcpSocket::create(Family::Ipv4).map(|_| ()));
    println!("udp: {:?}", UdpSocket::create(Family::Ipv4).map(|_| ()));
    println!("lookup: {:?}", block_on(resolve_addresses("wazy.test".into())));
}

pub fn run(tcp_echo: SocketAddr, udp_echo: SocketAddr) {
    block_on(async {
        tcp(tcp_echo).await;
        udp(udp_echo).await;
        lookup().await;
    })
}

async fn tcp(echo: SocketAddr) {
    let p = |name: &str, v: String| println!("tcp {name}: {v}");
    let t = TcpSocket::create(Family::Ipv4).unwrap();
    p("family", format!("{:?} listening={}", t.get_address_family(), t.get_is_listening()));
    p("unbound local", format!("{:?}", t.get_local_address()));
    p("unconnected remote", format!("{:?}", t.get_remote_address()));
    p("bind v6 on v4", format!("{:?}", t.bind(v6([0, 0, 0, 0, 0, 0, 0, 1], 0))));
    p("bind multicast", format!("{:?}", t.bind(v4([224, 0, 0, 1], 0))));
    p("bind refused", format!("{:?}", t.bind(v4([127, 0, 0, 1], 1))));
    p("bind", format!("{:?}", t.bind(v4([127, 0, 0, 1], 0))));
    p("bind again", format!("{:?}", t.bind(v4([127, 0, 0, 1], 0))));
    p("backlog", format!("{:?} {:?}", t.set_listen_backlog_size(0), t.set_listen_backlog_size(16)));
    p(
        "defaults",
        format!(
            "{:?} {:?} {:?} {:?} {:?} {:?} {:?}",
            t.get_keep_alive_enabled(),
            t.get_keep_alive_idle_time(),
            t.get_keep_alive_interval(),
            t.get_keep_alive_count(),
            t.get_hop_limit(),
            t.get_receive_buffer_size(),
            t.get_send_buffer_size()
        ),
    );
    p(
        "zeros",
        format!(
            "{:?} {:?} {:?} {:?} {:?} {:?}",
            t.set_keep_alive_idle_time(0),
            t.set_keep_alive_interval(0),
            t.set_keep_alive_count(0),
            t.set_hop_limit(0),
            t.set_receive_buffer_size(0),
            t.set_send_buffer_size(0)
        ),
    );
    p(
        "sets",
        format!(
            "{:?} {:?} {:?} {:?} {:?} {:?} {:?}",
            t.set_keep_alive_enabled(true),
            t.set_keep_alive_idle_time(30_000_000_000),
            t.set_keep_alive_interval(5_000_000_000),
            t.set_keep_alive_count(3),
            t.set_hop_limit(9),
            t.set_receive_buffer_size(1 << 16),
            t.set_send_buffer_size(1 << 16)
        ),
    );
    p(
        "set",
        format!(
            "{:?} {:?} {:?} {:?} {:?}",
            t.get_keep_alive_enabled(),
            t.get_keep_alive_idle_time(),
            t.get_keep_alive_interval(),
            t.get_keep_alive_count(),
            t.get_hop_limit()
        ),
    );
    let local = t.get_local_address().unwrap();
    let mut accepted = t.listen().unwrap();
    p("listening", format!("{}", t.get_is_listening()));
    p("listen again", format!("{:?}", t.listen().map(|_| ())));
    p("connect listening", format!("{:?}", t.connect(local).await));
    p("backlog listening", format!("{:?}", t.set_listen_backlog_size(8)));

    // An implicit bind, by a listen with no bind before it.
    let i = TcpSocket::create(Family::Ipv4).unwrap();
    let _implicit = i.listen().unwrap();
    p("implicit bind", format!("{}", matches!(i.get_local_address(), Ok(Addr::Ipv4(a)) if a.port != 0)));

    // A connection accepted with the listener's options.
    let c = TcpSocket::create(Family::Ipv4).unwrap();
    p("connect", format!("{:?}", c.connect(local).await));
    p("connect again", format!("{:?}", c.connect(local).await));
    p("backlog connected", format!("{:?}", c.set_listen_backlog_size(8)));
    let a = accepted.next().await.unwrap();
    p("accepted", format!("{:?} keep-alive={:?} hop={:?}", same(&a.get_remote_address(), &c.get_local_address()), a.get_keep_alive_enabled(), a.get_hop_limit()));
    p("set live", format!("{:?} {:?} {:?}", a.set_hop_limit(12), a.set_receive_buffer_size(1 << 15), a.set_keep_alive_enabled(false)));
    drop(accepted);

    // One send and one receive a connection.
    let (mut tx, rx) = wit_stream::new::<u8>();
    let sent = c.send(rx);
    let (_tx2, rx2) = wit_stream::new::<u8>();
    p("send again", format!("{:?}", c.send(rx2).await));
    tx.write_all(b"x".to_vec()).await;
    drop(tx);
    p("sent", format!("{:?}", sent.await));
    let (mut data, done) = a.receive();
    p("received", format!("{:?}", data.next().await));
    let (_, again) = a.receive();
    p("receive again", format!("{:?}", again.await));
    p("receive end", format!("{:?} {:?}", data.next().await, done.await));

    // Calls that need a connection.
    let u = TcpSocket::create(Family::Ipv4).unwrap();
    let (_tx, rx) = wit_stream::new::<u8>();
    p("send unconnected", format!("{:?}", u.send(rx).await));
    let (_, done) = u.receive();
    p("receive unconnected", format!("{:?}", done.await));
    p("connect unspecified", format!("{:?}", u.connect(v4([0, 0, 0, 0], 80)).await));
    p("connect port 0", format!("{:?}", u.connect(v4([127, 0, 0, 1], 0)).await));
    p("connect v6 on v4", format!("{:?}", u.connect(v6([0, 0, 0, 0, 0, 0, 0, 1], 80)).await));

    // A dial that never answers, cancelled.
    let s = TcpSocket::create(Family::Ipv4).unwrap();
    p("connect cancelled", format!("{:?}", first(s.connect(v4([192, 0, 2, 9], 9)), wait_for(SOON)).await));
    p("after cancel", format!("{:?}", s.connect(addr(echo)).await));

    // A dial that fails.
    let f = TcpSocket::create(Family::Ipv4).unwrap();
    p("dial fails", format!("{:?}", f.connect(v4([192, 0, 2, 8], 8)).await));
    p("after failure", format!("{:?}", f.get_local_address()));

    // A bound socket's connection is made from its address.
    let b = TcpSocket::create(Family::Ipv4).unwrap();
    b.bind(v4([127, 0, 0, 1], 0)).unwrap();
    let from = b.get_local_address().unwrap();
    p("bound connect", format!("{:?} from bound={}", b.connect(addr(echo)).await, same(&b.get_local_address(), &Ok::<_, ()>(from))));
    p("remote", format!("{}", same(&b.get_remote_address(), &Ok::<_, ()>(addr(echo)))));

    // IPv6.
    let six = TcpSocket::create(Family::Ipv6).unwrap();
    p("v6 bind v4", format!("{:?}", six.bind(v4([127, 0, 0, 1], 0))));
    p("v6 bind mapped", format!("{:?}", six.bind(v6([0, 0, 0, 0, 0, 0xffff, 0x7f00, 1], 0))));
    p("v6 bind", format!("{:?}", six.bind(v6([0, 0, 0, 0, 0, 0, 0, 1], 0))));
    p("v6 local", format!("{}", matches!(six.get_local_address(), Ok(Addr::Ipv6(a)) if a.address.7 == 1 && a.port != 0)));

    // A listener whose stream is dropped closes what it accepts.
    let d = TcpSocket::create(Family::Ipv4).unwrap();
    d.bind(v4([127, 0, 0, 1], 0)).unwrap();
    drop(d.listen().unwrap());
    let c = TcpSocket::create(Family::Ipv4).unwrap();
    p("unheard connect", format!("{:?}", c.connect(d.get_local_address().unwrap()).await));
    let (mut data, done) = c.receive();
    p("unheard receive", format!("{:?} {:?}", data.next().await, done.await));

    // A listener goes with its socket, ending its stream.
    let e = TcpSocket::create(Family::Ipv4).unwrap();
    e.bind(v4([127, 0, 0, 1], 0)).unwrap();
    let mut incoming = e.listen().unwrap();
    drop(e);
    p("listener dropped", format!("{}", incoming.next().await.is_none()));
}

async fn udp(echo: SocketAddr) {
    let p = |name: &str, v: String| println!("udp {name}: {v}");
    let u = UdpSocket::create(Family::Ipv4).unwrap();
    p("family", format!("{:?}", u.get_address_family()));
    p("unbound local", format!("{:?}", u.get_local_address()));
    p("unbound receive", format!("{:?}", u.receive().await));
    p("disconnect unconnected", format!("{:?}", u.disconnect()));
    p("unconnected remote", format!("{:?}", u.get_remote_address()));
    p("send nowhere", format!("{:?}", u.send(b"x".to_vec(), None).await));
    p("send unspecified", format!("{:?}", u.send(b"x".to_vec(), Some(v4([0, 0, 0, 0], 9))).await));
    p("defaults", format!("{:?} {:?} {:?}", u.get_unicast_hop_limit(), u.get_receive_buffer_size(), u.get_send_buffer_size()));
    p("zeros", format!("{:?} {:?} {:?}", u.set_unicast_hop_limit(0), u.set_receive_buffer_size(0), u.set_send_buffer_size(0)));
    p("sets", format!("{:?} {:?} {:?}", u.set_unicast_hop_limit(7), u.set_receive_buffer_size(1 << 16), u.set_send_buffer_size(1 << 16)));
    p("bind v6 on v4", format!("{:?}", u.bind(v6([0, 0, 0, 0, 0, 0, 0, 1], 0))));
    p("bind refused", format!("{:?}", u.bind(v4([127, 0, 0, 1], 1))));
    p("bind", format!("{:?}", u.bind(v4([127, 0, 0, 1], 0))));
    p("bind again", format!("{:?}", u.bind(v4([127, 0, 0, 1], 0))));
    p("set bound", format!("{:?} {:?}", u.set_unicast_hop_limit(8), u.get_unicast_hop_limit()));
    p("connect unspecified", format!("{:?}", u.connect(v4([0, 0, 0, 0], 9))));
    p("connect", format!("{:?}", u.connect(addr(echo))));
    p("send elsewhere", format!("{:?}", u.send(b"x".to_vec(), Some(v4([127, 0, 0, 1], 9))).await));
    p("send to peer", format!("{:?}", u.send(b"peer".to_vec(), Some(addr(echo))).await));
    p("receive", format!("{:?}", u.receive().await.map(|(d, a)| (String::from_utf8(d).unwrap(), same(&a, &addr(echo))))));
    p("too large", format!("{:?}", u.send(vec![0; 70_000], None).await));
    p("disconnect", format!("{:?} {:?}", u.disconnect(), u.get_remote_address()));

    // A receive with nothing to read, cancelled; the next one still reads.
    p("receive cancelled", format!("{:?}", first(u.receive(), wait_for(SOON)).await));
    let me = u.get_local_address().unwrap();
    p("send to self", format!("{:?}", u.send(b"self".to_vec(), Some(me)).await));
    p("receive after cancel", format!("{:?}", u.receive().await.map(|(d, _)| String::from_utf8(d).unwrap())));

    // A datagram waiting when a receive starts and is cancelled at once, in
    // one turn, is the next receive's.
    p("send waiting", format!("{:?}", u.send(b"waiting".to_vec(), Some(me)).await));
    wait_for(SOON).await;
    p("receive cancelled at once", format!("{:?}", first(u.receive(), std::future::ready(())).await));
    p("receive waiting", format!("{:?}", u.receive().await.map(|(d, _)| String::from_utf8(d).unwrap())));
    p("send kept", format!("{:?}", u.send(b"kept".to_vec(), Some(me)).await));
    wait_for(SOON).await;
    first(u.receive(), std::future::ready(())).await;
    wait_for(SOON).await;
    p("receive kept", format!("{:?}", u.receive().await.map(|(d, _)| String::from_utf8(d).unwrap())));

    // A datagram the host took for a receive the guest cancels before it
    // hears of it is the next receive's.
    let mut recv = Box::pin(u.receive());
    let mut send = Box::pin(u.send(b"taken".to_vec(), Some(me)));
    poll_fn(|cx| {
        let _ = recv.as_mut().poll(cx);
        let _ = send.as_mut().poll(cx);
        Poll::Ready(())
    })
    .await;
    spin(SOON);
    drop(recv);
    p("send taken", format!("{:?}", send.await));
    p("receive taken", format!("{:?}", u.receive().await.map(|(d, _)| String::from_utf8(d).unwrap())));

    // A connected socket's receive passes over what others send it, kept
    // or not.
    let k = UdpSocket::create(Family::Ipv4).unwrap();
    k.bind(v4([127, 0, 0, 1], 0)).unwrap();
    let at = k.get_local_address().unwrap();
    let stray = UdpSocket::create(Family::Ipv4).unwrap();
    p("stray kept", format!("{:?}", stray.send(b"stray".to_vec(), Some(at)).await));
    wait_for(SOON).await;
    first(k.receive(), std::future::ready(())).await;
    k.connect(addr(echo)).unwrap();
    p("stray waiting", format!("{:?}", stray.send(b"stray".to_vec(), Some(at)).await));
    p("peer after strays", format!("{:?}", k.send(b"peer".to_vec(), None).await));
    wait_for(SOON).await;
    p("receive past strays", format!("{:?}", k.receive().await.map(|(d, _)| String::from_utf8(d).unwrap())));

    // A read the system fails is the receive's error.
    let e = UdpSocket::create(Family::Ipv4).unwrap();
    e.bind(v4([127, 0, 0, 1], 2)).unwrap();
    p("unreadable", format!("{:?}", e.receive().await.map(|_| ())));

    // A send that cannot bind the socket fails as the bind did.
    let six = UdpSocket::create(Family::Ipv6).unwrap();
    p("send unbindable", format!("{:?}", six.send(b"x".to_vec(), Some(v6([0, 0, 0, 0, 0, 0, 0, 1], 9))).await));

    // Implicit binds, by connect and by send.
    let c = UdpSocket::create(Family::Ipv4).unwrap();
    p("implicit connect", format!("{:?} {}", c.connect(addr(echo)), c.get_local_address().is_ok()));
    let s = UdpSocket::create(Family::Ipv4).unwrap();
    p("implicit send", format!("{:?} {}", s.send(b"y".to_vec(), Some(addr(echo))).await, s.get_local_address().is_ok()));
}

async fn lookup() {
    let p = |name: &str, v: String| println!("lookup {name}: {v}");
    for name in ["", "a..b", "-x.test", "x-.test", "a_b.test", "fe80::1%1", "127.0.0.1", "[::1]", "bücher.test", "BÜCHER.test.", "empty.test", "temp.test", "perm.test", "odd.test", "nowhere.test"] {
        p(name, format!("{:?}", resolve_addresses(name.into()).await));
    }
    p(&"x".repeat(64), format!("{:?}", resolve_addresses(format!("{}.test", "x".repeat(64))).await.map(|_| ())));
    p("long", format!("{:?}", resolve_addresses(["abc"; 64].join(".")).await.map(|_| ())));
    p("cancelled", format!("{:?}", first(resolve_addresses("slow.test".into()), wait_for(SOON)).await));
}
