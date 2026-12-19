// Exercise the CLI binary against a controlled loopback relay.
use std::fs;
use std::io::Write;
use std::net::TcpListener;
use std::process::{Command, Stdio};
use std::time::{Duration, SystemTime, UNIX_EPOCH};
use tokio_tungstenite::tungstenite::{
    accept_hdr,
    handshake::server::{Request, Response},
    protocol::{frame::coding::CloseCode, CloseFrame},
    Message,
};

#[test]
fn checkpoint_changes_only_after_accepted_attachment() {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let url = format!("ws://{}/ws", listener.local_addr().unwrap());
    let path = std::env::temp_dir().join(format!(
        "moo-v1-{}-{}",
        std::process::id(),
        SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .unwrap()
            .as_nanos()
    ));
    for (request, response, fresh) in [
        ("HELLO upstream", "READY 123", false),
        ("RESUME upstream 123", "history_expired", false),
        ("HELLO upstream", "READY 130", true),
    ] {
        let mut command = Command::new(env!("CARGO_BIN_EXE_moo-cli"));
        command
            .args(["connect", "--ws-url", &url, "--state-file"])
            .arg(&path);
        if fresh {
            command.arg("--no-resume");
        }
        let mut child = command
            .stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .stderr(Stdio::piped())
            .spawn()
            .unwrap();
        child.stdin.take().unwrap().write_all(b"/quit\n").unwrap();
        let (tcp, _) = listener.accept().unwrap();
        tcp.set_read_timeout(Some(Duration::from_secs(3))).unwrap();
        let mut ws = accept_hdr(tcp, |req: &Request, mut reply: Response| {
            assert_eq!(req.headers()["Sec-WebSocket-Protocol"], "moo-continuity-v1");
            reply.headers_mut().insert(
                "Sec-WebSocket-Protocol",
                "moo-continuity-v1".parse().unwrap(),
            );
            Ok(reply)
        })
        .unwrap();
        ws.send(Message::Text("WELCOME upstream".into())).unwrap();
        assert_eq!(ws.read().unwrap(), Message::Text(request.into()));
        if response == "history_expired" {
            let previous = fs::read(&path).unwrap();
            ws.close(Some(CloseFrame {
                code: CloseCode::Policy,
                reason: response.into(),
            }))
            .unwrap();
            assert!(matches!(ws.read().unwrap(), Message::Close(_)));
            let output = child.wait_with_output().unwrap();
            assert!(!output.status.success());
            assert!(String::from_utf8_lossy(&output.stderr).contains("1008 history_expired"));
            assert_eq!(fs::read(&path).unwrap(), previous);
        } else {
            ws.send(Message::Text(response.into())).unwrap();
            assert!(matches!(ws.read().unwrap(), Message::Close(_)));
            // The server may report ConnectionClosed after flushing the reply.
            let _ = ws.flush();
            let output = child.wait_with_output().unwrap();
            assert!(
                output.status.success(),
                "{}",
                String::from_utf8_lossy(&output.stderr)
            );
            let state: serde_json::Value =
                serde_json::from_slice(&fs::read(&path).unwrap()).unwrap();
            assert_eq!(state["last_offset"], response[6..].parse::<u64>().unwrap());
            assert_eq!(state["session_id"], "upstream");
        }
    }
    fs::remove_file(path).unwrap();
}

#[test]
fn missing_subprotocol_cannot_start_a_session() {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let url = format!("ws://{}/ws", listener.local_addr().unwrap());
    let mut child = Command::new(env!("CARGO_BIN_EXE_moo-cli"))
        .args(["connect", "--ws-url", &url])
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .spawn()
        .unwrap();
    child.stdin.take().unwrap().write_all(b"look\n").unwrap();
    let (tcp, _) = listener.accept().unwrap();
    tcp.set_read_timeout(Some(Duration::from_secs(3))).unwrap();
    let mut ws = tokio_tungstenite::tungstenite::accept(tcp).unwrap();
    let output = child.wait_with_output().unwrap();
    assert!(!output.status.success());
    assert!(!String::from_utf8_lossy(&output.stdout).contains("ready:"));
    assert!(
        ws.read().is_err(),
        "unexpected protocol traffic after unnegotiated upgrade"
    );
}
