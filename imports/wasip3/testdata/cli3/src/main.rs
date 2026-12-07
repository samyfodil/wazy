use std::collections::HashMap;
use std::io::{Read, Write};
use std::time::{Duration, Instant, SystemTime, UNIX_EPOCH};

fn main() {
    let args: Vec<String> = std::env::args().skip(1).collect();
    println!("args={:?}", args);
    println!("FOO={:?}", std::env::var("FOO").ok());
    let mut input = Vec::new();
    std::io::stdin().read_to_end(&mut input).unwrap();
    let sum: u64 = input.iter().map(|&b| b as u64).sum();
    println!("stdin len={} sum={}", input.len(), sum);
    let t = Instant::now();
    std::thread::sleep(Duration::from_millis(30));
    println!("slept={}", t.elapsed() >= Duration::from_millis(30));
    println!("unix={}", SystemTime::now().duration_since(UNIX_EPOCH).unwrap().as_secs());
    let mut m = HashMap::new();
    m.insert(1, 2);
    println!("map={}", m.len());
    eprintln!("to stderr");
    std::io::stdout().write_all(&vec![b'x'; 200_000]).unwrap();
    println!();
    if let Some(code) = args.first().and_then(|a| a.parse::<i32>().ok()) {
        std::process::exit(code);
    }
}
