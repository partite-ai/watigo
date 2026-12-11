//! A wasip2 command for testing watigo's wasi:sockets, through Rust's
//! std::net: what it does is chosen by its first argument. Errors are
//! printed as "error <kind>", so that the tests can check them.
use std::io::{Read, Write};
use std::net::{Shutdown, SocketAddr, TcpListener, TcpStream, ToSocketAddrs, UdpSocket};

fn main() {
    let args: Vec<String> = std::env::args().collect();
    let cmd = args.get(1).map(String::as_str).unwrap_or("");
    let arg = |i: usize| args[i].as_str();
    match cmd {
        // Connect to an echo server, send a message, shut down sending,
        // and print what comes back.
        "tcp-echo" => {
            let addr: SocketAddr = arg(2).parse().unwrap();
            let mut s = ok(TcpStream::connect(addr));
            s.write_all(arg(3).as_bytes()).unwrap();
            s.shutdown(Shutdown::Write).unwrap();
            let mut reply = String::new();
            s.read_to_string(&mut reply).unwrap();
            let local = s.local_addr().unwrap();
            println!("{} {} {}", reply, s.peer_addr().unwrap() == addr, local.ip() == addr.ip());
        }
        // Listen, print the address, accept one connection, and send back
        // what it sends, upper-cased.
        "tcp-serve" => {
            let l = ok(TcpListener::bind(arg(2)));
            println!("listening {}", l.local_addr().unwrap());
            std::io::stdout().flush().unwrap();
            let (mut c, peer) = ok(l.accept());
            let mut b = Vec::new();
            c.read_to_end(&mut b).unwrap();
            c.write_all(&b.to_ascii_uppercase()).unwrap();
            drop(c);
            println!("served {} from {}", b.len(), peer.ip());
        }
        // Send a datagram to an echo server, unconnected and then
        // connected, and print the replies.
        "udp-echo" => {
            let addr: SocketAddr = arg(3).parse().unwrap();
            let s = ok(UdpSocket::bind(arg(2)));
            let mut buf = [0u8; 2048];
            s.send_to(arg(4).as_bytes(), addr).unwrap();
            let (n, from) = s.recv_from(&mut buf).unwrap();
            let a = String::from_utf8_lossy(&buf[..n]).into_owned();
            ok(s.connect(addr));
            s.send(format!("{}!", arg(4)).as_bytes()).unwrap();
            let n = s.recv(&mut buf).unwrap();
            let b = String::from_utf8_lossy(&buf[..n]).into_owned();
            println!("{} {} {}", a, from == addr, b);
        }
        // Resolve a name; print its addresses, sorted.
        "lookup" => {
            let mut ips: Vec<String> = ok((arg(2), 0).to_socket_addrs()).map(|a| a.ip().to_string()).collect();
            ips.sort();
            println!("{}", ips.join(","));
        }
        "tcp-connect" => {
            ok(TcpStream::connect(arg(2)));
            println!("ok");
        }
        "tcp-bind" => {
            let l = ok(TcpListener::bind(arg(2)));
            println!("ok {}", l.local_addr().unwrap().ip());
        }
        "udp-send" => {
            let s = ok(UdpSocket::bind(arg(2)));
            ok(s.send_to(b"x", arg(3)));
            println!("ok");
        }
        // Hold as many connections as possible, up to a count.
        "tcp-many" => {
            let n: usize = arg(3).parse().unwrap();
            let mut held = Vec::new();
            for _ in 0..n {
                match TcpStream::connect(arg(2)) {
                    Ok(s) => held.push(s),
                    Err(e) => {
                        println!("{} error {:?}", held.len(), e.kind());
                        return;
                    }
                }
            }
            println!("{} ok", held.len());
        }
        _ => {
            eprintln!("unknown command {cmd:?}");
            std::process::exit(1);
        }
    }
}

/// ok is r's value, or else prints its error and exits.
fn ok<T>(r: std::io::Result<T>) -> T {
    match r {
        Ok(v) => v,
        Err(e) => {
            println!("error {:?}", e.kind());
            std::process::exit(0);
        }
    }
}
