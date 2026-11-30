//! MyHarness Rust System-1 Decision Router (`laya-router`)
//!
//! Non-autoregressive, zero-Python, ultra-low-memory (<10 MB pure-Rust / ~200 MB with
//! `--features onnx` ModernBERT-large INT8) decision server implementing Laya/Jev
//! `Choice` and `Noul` primitives over HTTP (`POST /route`, `GET /health`).
//!
//! Usage:
//!   cargo run --release -- --port 8081
//!   # With exported Laya INT8 ONNX weights (scripts/export-laya-onnx.py):
//!   cargo run --release --features onnx -- --port 8081 --onnx models/laya-int8.onnx

mod onnx_engine;

use std::env;
use std::io::{BufRead, BufReader, Read, Write};
use std::net::{TcpListener, TcpStream};
use std::path::{Path, PathBuf};
use std::sync::Arc;
use std::thread;
use std::time::Instant;

/// Calibrated output of the System-1 Decision Router (matches Go `router.DecisionResult`).
#[derive(Debug, Clone, PartialEq)]
pub struct Decision {
    pub tier: &'static str,       // "local" | "cheap-api" | "frontier"
    pub read_only: bool,          // Noul probability >= 0.5
    pub effort: &'static str,     // "low" | "medium" | "high"
    pub confidence: f64,          // softmax probability of winning tier
    pub read_only_prob: f64,      // sigmoid probability of read_only Noul
    pub model: &'static str,      // "myharness-router-int8" or "laya-rust"
    pub latency_ms: f64,
}

impl Decision {
    fn to_json(&self) -> String {
        let reason = format!(
            "{}({}, read_only={}, effort={}, {:.2}ms)",
            self.model, self.tier, self.read_only, self.effort, self.latency_ms
        );
        format!(
            concat!(
                "{{\"tier\":\"{}\",\"read_only\":{},\"effort\":\"{}\",",
                "\"confidence\":{:.3},\"read_only_prob\":{:.3},",
                "\"model\":\"{}\",\"latency_ms\":{:.2},\"reason\":\"{}\"}}"
            ),
            self.tier,
            self.read_only,
            self.effort,
            self.confidence,
            self.read_only_prob,
            self.model,
            self.latency_ms,
            escape_json(&reason),
        )
    }
}

/// System-1 Decision Engine: runs the trained INT8 ONNX model (`--features onnx`) when loaded,
/// falling back cleanly to the built-in zero-dependency prototype head otherwise.
struct DecisionEngine {
    model_name: &'static str,
    #[cfg(feature = "onnx")]
    onnx: Option<onnx_engine::imp::OnnxEngine>,
}

impl DecisionEngine {
    fn new() -> Self {
        Self {
            model_name: "laya-rust",
            #[cfg(feature = "onnx")]
            onnx: None,
        }
    }

    #[cfg(feature = "onnx")]
    fn from_model_dir(dir: Option<&Path>) -> Self {
        if let Some(d) = dir {
            match onnx_engine::imp::OnnxEngine::load(d) {
                Ok(eng) => {
                    eprintln!("Loaded trained INT8 ONNX router from {}", d.display());
                    return Self {
                        model_name: "myharness-router-int8",
                        onnx: Some(eng),
                    };
                }
                Err(e) => {
                    eprintln!("Warning: could not load ONNX router from {}: {} (falling back to heuristic head)", d.display(), e);
                }
            }
        }
        Self::new()
    }

    #[cfg(not(feature = "onnx"))]
    fn from_model_dir(_dir: Option<&Path>) -> Self {
        Self::new()
    }

    fn predict(&self, prompt: &str, has_attachments: bool) -> Decision {
        #[cfg(feature = "onnx")]
        if let Some(ref eng) = self.onnx {
            if let Ok(d) = eng.predict(prompt, has_attachments) {
                return d;
            }
        }
        self.predict_fallback(prompt, has_attachments)
    }

    fn predict_fallback(&self, prompt: &str, has_attachments: bool) -> Decision {
        let t0 = Instant::now();
        let lower = prompt.to_lowercase();
        let words: Vec<&str> = lower
            .split(|c: char| !c.is_alphanumeric() && c != '_' && c != '-' && c != '.')
            .filter(|w| !w.is_empty())
            .collect();
        let char_len = prompt.chars().count();

        // --- 1. Noul head: P(read_only | prompt) ---
        let mut ro_logit: f64 = -0.35;
        let query_cues = [
            "what", "why", "how", "explain", "summarize", "describe", "review",
            "should", "changes", "suggest", "recommend", "compare", "list",
            "where", "which", "check", "analyze", "audit", "read", "tell",
            "credits", "cost", "status", "hi", "hello", "hey",
        ];
        let write_cues = [
            "implement", "create", "write", "add", "build", "fix", "refactor",
            "migrate", "rename", "move", "delete", "remove", "edit", "update",
            "patch", "compile", "make", "install", "push", "commit", "wire",
        ];
        for w in &words {
            if query_cues.contains(w) {
                ro_logit += 0.85;
            }
            if write_cues.contains(w) {
                ro_logit -= 1.05;
            }
        }
        if prompt.trim_end().ends_with('?') {
            ro_logit += 1.15;
        }
        if char_len <= 24 && words.len() <= 4 && !words.iter().any(|w| write_cues.contains(w)) {
            ro_logit += 1.0;
        }
        let read_only_prob = sigmoid(ro_logit);
        let read_only = read_only_prob >= 0.5;

        // --- 2. Choice head: softmax([local, cheap-api, frontier]) ---
        let mut tier_logits = [0.6_f64, 0.2_f64, -0.5_f64]; // slight prior toward cheap/local

        let local_cues = [
            "hi", "hello", "hey", "explain", "where", "list", "what", "summarize",
            "typo", "comment", "rename", "format", "status", "ping",
        ];
        let cheap_cues = [
            "review", "changes", "arxiv", "pdf", "paper", "test", "unit", "add",
            "flag", "endpoint", "helper", "docs", "readme", "parse", "script",
        ];
        let frontier_cues = [
            "refactor", "architecture", "redesign", "migrate", "concurrency",
            "deadlock", "race", "security", "distributed", "kernel", "compiler",
            "entire", "across", "multi-file", "rewrite", "optimize", "benchmark",
        ];

        for w in &words {
            if local_cues.contains(w) {
                tier_logits[0] += 0.65;
            }
            if cheap_cues.contains(w) {
                tier_logits[1] += 0.85;
            }
            if frontier_cues.contains(w) {
                tier_logits[2] += 1.35;
            }
        }
        if has_attachments {
            // PDFs/images benefit from at least cheap-api multimodal/long-context.
            tier_logits[0] -= 0.8;
            tier_logits[1] += 1.1;
        }
        if char_len > 360 {
            tier_logits[2] += 1.2;
        } else if char_len > 120 {
            tier_logits[1] += 0.5;
        } else if read_only && !has_attachments {
            tier_logits[0] += 0.8;
        }

        let tier_probs = softmax3(tier_logits);
        let (tier_idx, tier_conf) = argmax3(tier_probs);
        let tier = match tier_idx {
            0 => "local",
            1 => "cheap-api",
            _ => "frontier",
        };

        // --- 3. Choice head: softmax([low, medium, high]) reasoning effort ---
        let mut effort_logits = [0.2_f64, 0.3_f64, -0.6_f64];
        if read_only {
            effort_logits[0] += 1.4;
        }
        if tier == "frontier" {
            effort_logits[2] += 1.5;
        } else if tier == "cheap-api" && !read_only {
            effort_logits[1] += 0.8;
        } else if tier == "local" {
            effort_logits[0] += 0.9;
        }
        let effort_probs = softmax3(effort_logits);
        let (effort_idx, _) = argmax3(effort_probs);
        let effort = match effort_idx {
            0 => "low",
            1 => "medium",
            _ => "high",
        };

        Decision {
            tier,
            read_only,
            effort,
            confidence: tier_conf,
            read_only_prob,
            model: self.model_name,
            latency_ms: t0.elapsed().as_secs_f64() * 1000.0,
        }
    }
}

pub fn sigmoid(x: f64) -> f64 {
    1.0 / (1.0 + (-x).exp())
}

pub fn softmax3(logits: [f64; 3]) -> [f64; 3] {
    let max = logits[0].max(logits[1]).max(logits[2]);
    let e0 = (logits[0] - max).exp();
    let e1 = (logits[1] - max).exp();
    let e2 = (logits[2] - max).exp();
    let sum = e0 + e1 + e2;
    [e0 / sum, e1 / sum, e2 / sum]
}

pub fn argmax3(vals: [f64; 3]) -> (usize, f64) {
    let mut best_i = 0;
    let mut best_v = vals[0];
    for (i, &v) in vals.iter().enumerate().skip(1) {
        if v > best_v {
            best_i = i;
            best_v = v;
        }
    }
    (best_i, best_v)
}

fn escape_json(s: &str) -> String {
    let mut out = String::with_capacity(s.len());
    for c in s.chars() {
        match c {
            '"' => out.push_str("\\\""),
            '\\' => out.push_str("\\\\"),
            '\n' => out.push_str("\\n"),
            '\r' => out.push_str("\\r"),
            '\t' => out.push_str("\\t"),
            _ => out.push(c),
        }
    }
    out
}

/// Minimal zero-dependency JSON string/bool field extractor for `{"prompt":"...","has_attachments":true}`.
fn extract_json_string(body: &str, key: &str) -> Option<String> {
    let needle = format!("\"{}\"", key);
    let idx = body.find(&needle)?;
    let rest = &body[idx + needle.len()..];
    let colon = rest.find(':')?;
    let after = rest[colon + 1..].trim_start();
    if !after.starts_with('"') {
        return None;
    }
    let mut out = String::new();
    let mut chars = after[1..].chars();
    while let Some(c) = chars.next() {
        match c {
            '\\' => match chars.next() {
                Some('n') => out.push('\n'),
                Some('r') => out.push('\r'),
                Some('t') => out.push('\t'),
                Some('"') => out.push('"'),
                Some('\\') => out.push('\\'),
                Some(other) => out.push(other),
                None => break,
            },
            '"' => return Some(out),
            _ => out.push(c),
        }
    }
    None
}

fn extract_json_bool(body: &str, key: &str) -> bool {
    let needle = format!("\"{}\"", key);
    if let Some(idx) = body.find(&needle) {
        let rest = &body[idx + needle.len()..];
        if let Some(colon) = rest.find(':') {
            let after = rest[colon + 1..].trim_start();
            return after.starts_with("true");
        }
    }
    false
}

fn write_http_json(stream: &mut TcpStream, status: &str, body: &str) {
    let resp = format!(
        "HTTP/1.1 {}\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}",
        status,
        body.len(),
        body
    );
    let _ = stream.write_all(resp.as_bytes());
    let _ = stream.flush();
}

fn handle_client(mut stream: TcpStream, engine: Arc<DecisionEngine>) {
    let mut reader = BufReader::new(stream.try_clone().unwrap_or_else(|_| return_err_stream(&stream)));
    let mut request_line = String::new();
    if reader.read_line(&mut request_line).is_err() || request_line.is_empty() {
        return;
    }
    let parts: Vec<&str> = request_line.split_whitespace().collect();
    if parts.len() < 2 {
        write_http_json(&mut stream, "400 Bad Request", r#"{"error":"bad request"}"#);
        return;
    }
    let method = parts[0];
    let path = parts[1];

    let mut content_len: usize = 0;
    loop {
        let mut line = String::new();
        if reader.read_line(&mut line).unwrap_or(0) == 0 || line == "\r\n" || line == "\n" {
            break;
        }
        let lower = line.to_ascii_lowercase();
        if let Some(v) = lower.strip_prefix("content-length:") {
            content_len = v.trim().parse().unwrap_or(0);
        }
    }

    if method == "GET" && path == "/health" {
        let body = format!(r#"{{"status":"ok","model":"{}"}}"#, engine.model_name);
        write_http_json(&mut stream, "200 OK", &body);
        return;
    }

    if method == "POST" && path == "/route" {
        let mut buf = vec![0u8; content_len.min(1024 * 1024)];
        if content_len > 0 && reader.read_exact(&mut buf).is_err() {
            write_http_json(&mut stream, "400 Bad Request", r#"{"error":"incomplete body"}"#);
            return;
        }
        let body_str = String::from_utf8_lossy(&buf);
        let prompt = match extract_json_string(&body_str, "prompt") {
            Some(p) if !p.trim().is_empty() => p,
            _ => {
                write_http_json(&mut stream, "400 Bad Request", r#"{"error":"prompt is required"}"#);
                return;
            }
        };
        let has_attachments = extract_json_bool(&body_str, "has_attachments");
        let dec = engine.predict(&prompt, has_attachments);
        write_http_json(&mut stream, "200 OK", &dec.to_json());
        return;
    }

    write_http_json(&mut stream, "404 Not Found", r#"{"error":"not found"}"#);
}

fn return_err_stream(s: &TcpStream) -> TcpStream {
    s.try_clone().expect("clone tcp stream")
}

fn discover_model_dir(cli_override: Option<String>) -> Option<PathBuf> {
    if let Some(p) = cli_override {
        return Some(PathBuf::from(p));
    }
    if let Ok(p) = env::var("MYHARNESS_ROUTER_MODEL_DIR") {
        if !p.trim().is_empty() {
            return Some(PathBuf::from(p));
        }
    }
    let local = PathBuf::from("models/myharness-router");
    if local.join("router-int8.onnx").exists() {
        return Some(local);
    }
    if let Ok(home) = env::var("HOME") {
        let global = PathBuf::from(home).join(".harness/models/myharness-router");
        if global.join("router-int8.onnx").exists() {
            return Some(global);
        }
    }
    None
}

fn main() {
    let mut host = String::from("127.0.0.1");
    let mut port: u16 = 8081;
    let mut model_dir: Option<String> = None;
    let mut once_prompt: Option<String> = None;
    let mut once_attachments = false;

    let args: Vec<String> = env::args().collect();
    let mut i = 1;
    while i < args.len() {
        match args[i].as_str() {
            "--host" if i + 1 < args.len() => {
                host = args[i + 1].clone();
                i += 2;
            }
            "--port" if i + 1 < args.len() => {
                port = args[i + 1].parse().unwrap_or(8081);
                i += 2;
            }
            "--model" if i + 1 < args.len() => {
                model_dir = Some(args[i + 1].clone());
                i += 2;
            }
            "--predict" if i + 1 < args.len() => {
                once_prompt = Some(args[i + 1].clone());
                i += 2;
            }
            "--attachments" => {
                once_attachments = true;
                i += 1;
            }
            _ => i += 1,
        }
    }

    let resolved_dir = discover_model_dir(model_dir);
    let engine = Arc::new(DecisionEngine::from_model_dir(resolved_dir.as_deref()));

    if let Some(p) = once_prompt {
        let dec = engine.predict(&p, once_attachments);
        println!("{}", dec.to_json());
        return;
    }

    let addr = format!("{}:{}", host, port);
    let listener = TcpListener::bind(&addr).expect("failed to bind laya-router port");
    println!(
        "MyHarness laya-router ({}) ready on http://{} (POST /route, GET /health)",
        engine.model_name, addr
    );

    for stream in listener.incoming().flatten() {
        let eng = Arc::clone(&engine);
        thread::spawn(move || handle_client(stream, eng));
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn routes_read_only_query_to_low_effort() {
        let eng = DecisionEngine::new();
        let d = eng.predict("What changes should I make to paper/ieee.pdf for arXiv?", true);
        assert!(d.read_only, "expected read_only=true, got {:?}", d);
        assert_eq!(d.effort, "low");
        assert_eq!(d.tier, "cheap-api");
        assert!(d.confidence > 0.4);
    }

    #[test]
    fn routes_simple_greeting_to_local_low_effort() {
        let eng = DecisionEngine::new();
        let d = eng.predict("hi", false);
        assert!(d.read_only);
        assert_eq!(d.tier, "local");
        assert_eq!(d.effort, "low");
    }

    #[test]
    fn routes_complex_refactor_to_frontier_high_effort() {
        let eng = DecisionEngine::new();
        let d = eng.predict(
            "Refactor the entire distributed concurrency architecture across all packages to fix deadlock and race conditions",
            false,
        );
        assert!(!d.read_only);
        assert_eq!(d.tier, "frontier");
        assert_eq!(d.effort, "high");
    }

    #[test]
    fn json_extractor_handles_escapes() {
        let body = r#"{"prompt":"Check \"paper/ieee.pdf\"?\nPlease review","has_attachments":true}"#;
        let p = extract_json_string(body, "prompt").unwrap();
        assert_eq!(p, "Check \"paper/ieee.pdf\"?\nPlease review");
        assert!(extract_json_bool(body, "has_attachments"));
    }
}
