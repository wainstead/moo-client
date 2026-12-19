use std::fs;
use std::path::{Path, PathBuf};

use clap::{Parser, Subcommand};
use futures_util::{SinkExt, StreamExt};
use moo_core::classify_line;
use serde::{Deserialize, Serialize};
use std::io::BufRead;
use tokio::sync::mpsc;
use tokio::time::{sleep, timeout, Duration, Instant};
use tokio_tungstenite::{
    connect_async,
    tungstenite::{client::IntoClientRequest, Message},
    MaybeTlsStream, WebSocketStream,
};
type Socket = WebSocketStream<MaybeTlsStream<tokio::net::TcpStream>>;
type Error = Box<dyn std::error::Error>;
const PROTOCOL: &str = "moo-continuity-v1";
const IO_WAIT: Duration = Duration::from_secs(10);
const HEARTBEAT: Duration = Duration::from_secs(30);

#[derive(Parser, Debug)]
#[command(name = "moo-cli")]
#[command(about = "Debug-first CLI for moo-client proxy")]
struct Cli {
    #[command(subcommand)]
    command: Commands,
}

#[derive(Subcommand, Debug)]
enum Commands {
    /// Connect to a proxy websocket endpoint and run interactive mode.
    Connect {
        #[arg(long, default_value = "ws://127.0.0.1:9000/ws")]
        ws_url: String,

        #[arg(long)]
        session_id: Option<String>,

        #[arg(long)]
        resume_offset: Option<u64>,

        #[arg(long)]
        state_file: Option<PathBuf>,

        /// Always request retained history (HELLO). Live-only attachment is unavailable.
        #[arg(long, conflicts_with = "resume_offset")]
        no_resume: bool,

        #[arg(long)]
        raw: bool,

        #[arg(long)]
        json: bool,

        #[arg(long)]
        trace: bool,
    },

    /// Run scripted scenario mode (for deterministic smoke/CI checks).
    Scenario {
        #[arg(long, default_value = "ws://127.0.0.1:9000/ws")]
        ws_url: String,

        #[arg(long)]
        session_id: Option<String>,

        #[arg(long)]
        resume_offset: Option<u64>,

        #[arg(long)]
        state_file: Option<PathBuf>,

        /// Always request retained history (HELLO). Live-only attachment is unavailable.
        #[arg(long, conflicts_with = "resume_offset")]
        no_resume: bool,

        #[arg(long)]
        raw: bool,

        #[arg(long)]
        json: bool,

        #[arg(long)]
        trace: bool,

        #[arg(long)]
        scenario_file: PathBuf,

        #[arg(long, default_value_t = 250)]
        step_ms: u64,
    },
}

#[derive(Debug)]
enum Outbound {
    RawLine(String),
    Quit,
}

#[derive(Debug)]
enum Command {
    Send(String),
    Ping,
    Offset,
    Wait(u64),
    Resume(u64),
    Reconnect(Option<u64>),
    Quit,
    Unknown(String),
}

#[derive(Debug)]
enum LoopControl {
    Exit,
    Reconnect,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
struct PersistedState {
    session_id: String,
    last_offset: u64,
}

#[derive(Debug, Clone)]
struct SessionState {
    session_id: String,
    current_offset: u64,
}

#[derive(Debug)]
struct ConnectConfig {
    ws_url: String,
    session_id: Option<String>,
    resume_offset: Option<u64>,
    state_file: Option<PathBuf>,
    no_resume: bool,
    raw: bool,
    json: bool,
    trace: bool,
}

enum InputMode {
    Stdin,
    Scenario { lines: Vec<String>, step_ms: u64 },
}

#[tokio::main]
async fn main() {
    let cli = Cli::parse();

    let result = match cli.command {
        Commands::Connect {
            ws_url,
            session_id,
            resume_offset,
            state_file,
            no_resume,
            raw,
            json,
            trace,
        } => {
            run_connect(
                ConnectConfig {
                    ws_url,
                    session_id,
                    resume_offset,
                    state_file,
                    no_resume,
                    raw,
                    json,
                    trace,
                },
                InputMode::Stdin,
            )
            .await
        }
        Commands::Scenario {
            ws_url,
            session_id,
            resume_offset,
            state_file,
            no_resume,
            raw,
            json,
            trace,
            scenario_file,
            step_ms,
        } => {
            let lines = match load_scenario_lines(&scenario_file) {
                Ok(v) => v,
                Err(err) => {
                    eprintln!(
                        "failed to load scenario file {}: {err}",
                        scenario_file.display()
                    );
                    std::process::exit(1);
                }
            };

            run_connect(
                ConnectConfig {
                    ws_url,
                    session_id,
                    resume_offset,
                    state_file,
                    no_resume,
                    raw,
                    json,
                    trace,
                },
                InputMode::Scenario { lines, step_ms },
            )
            .await
        }
    };

    if let Err(err) = result {
        eprintln!("moo-cli error: {err}");
        std::process::exit(1);
    }
}

async fn run_connect(
    config: ConnectConfig,
    input_mode: InputMode,
) -> Result<(), Box<dyn std::error::Error>> {
    let saved = load_state_if_enabled(config.state_file.as_deref())?;
    let mut expected_session = config.session_id.clone();
    let mut cursor = config.resume_offset;
    if !config.no_resume {
        if let Some(saved) = saved {
            if expected_session
                .as_ref()
                .is_some_and(|s| s != &saved.session_id)
            {
                return Err("explicit session conflicts with checkpoint".into());
            }
            expected_session = Some(saved.session_id);
            cursor = cursor.or(Some(saved.last_offset));
        }
    }
    if expected_session
        .as_ref()
        .is_some_and(|s| s.is_empty() || s.chars().any(char::is_whitespace))
    {
        return Err("session ID must be a single nonempty token".into());
    }
    if cursor.is_some() && expected_session.is_none() {
        return Err("a resume offset requires --session-id or a saved checkpoint".into());
    }

    let (tx, mut rx) = mpsc::unbounded_channel::<Outbound>();
    match input_mode {
        InputMode::Stdin => spawn_stdin_task(tx),
        InputMode::Scenario { lines, step_ms } => spawn_scenario_task(tx, lines, step_ms),
    }

    loop {
        let mut request = config.ws_url.as_str().into_client_request()?;
        request
            .headers_mut()
            .insert("Sec-WebSocket-Protocol", PROTOCOL.parse()?);
        let (mut socket, response) = timeout(IO_WAIT, connect_async(request)).await??;
        let mut selected = response.headers().get_all("Sec-WebSocket-Protocol").iter();
        if selected.next().and_then(|h| h.to_str().ok()) != Some(PROTOCOL)
            || selected.next().is_some()
        {
            return Err("relay did not select moo-continuity-v1".into());
        }
        let welcome = control(&mut socket).await?;
        let session = welcome
            .strip_prefix("WELCOME ")
            .filter(|s| !s.is_empty() && !s.chars().any(char::is_whitespace))
            .ok_or("expected WELCOME <session>")?;
        if config.raw {
            println!("raw-control: {welcome}");
        }
        println!("welcome: {session}");
        let bound = expected_session.as_deref().unwrap_or(session);
        let request = match cursor {
            Some(c) => format!("RESUME {bound} {c}"),
            None => format!("HELLO {bound}"),
        };
        send(&mut socket, Message::Text(request.clone())).await?;
        if config.trace {
            println!("trace: sent {request}");
        }
        let ready = control(&mut socket).await?;
        let start = ready_offset(&ready, cursor)?;
        if session != bound {
            return Err("relay accepted a mismatched session".into());
        }
        if config.raw {
            println!("raw-control: {ready}");
        }
        println!("ready: {start}");
        let mut state = SessionState {
            session_id: session.into(),
            current_offset: start,
        };
        save_state_if_enabled(config.state_file.as_deref(), &state)?;
        let mut next_cursor = None;
        let outcome =
            run_attached(&config, &mut state, &mut next_cursor, &mut socket, &mut rx).await?;
        graceful_close(&mut socket).await?;
        match outcome {
            LoopControl::Exit => break,
            LoopControl::Reconnect => {
                expected_session = Some(state.session_id);
                cursor = if config.no_resume {
                    None
                } else {
                    Some(next_cursor.unwrap_or(state.current_offset))
                };
            }
        }
    }
    Ok(())
}

fn ready_offset(line: &str, requested: Option<u64>) -> Result<u64, Error> {
    let digits = line
        .strip_prefix("READY ")
        .filter(|n| !n.is_empty() && n.bytes().all(|b| b.is_ascii_digit()))
        .ok_or("expected READY <offset>")?;
    let start = digits.parse()?;
    if requested.is_some_and(|n| n != start) {
        return Err("READY differs from requested checkpoint".into());
    }
    Ok(start)
}

async fn send(socket: &mut Socket, msg: Message) -> Result<(), Error> {
    timeout(IO_WAIT, socket.send(msg)).await??;
    Ok(())
}

async fn closed(
    socket: &mut Socket,
    frame: Option<tokio_tungstenite::tungstenite::protocol::CloseFrame<'_>>,
) -> Error {
    // Tungstenite queues the peer Close acknowledgement on read.
    let _ = timeout(IO_WAIT, socket.flush()).await;
    match frame {
        Some(f) => {
            let code = u16::from(f.code);
            let advice = match (code, f.reason.as_ref()) {
                (1008, "history_expired" | "session_changed") => {
                    "request retained history explicitly to start fresh"
                }
                (1008, "ahead_of_tip" | "invalid_offset") => {
                    "verify the session and requested cursor"
                }
                (1008, "slow_client") => "reconnect using the last applied checkpoint",
                (1011, "upstream_down") => "the upstream session ended",
                _ => "attachment ended",
            };
            format!("relay Close {code} {}: {advice}", f.reason).into()
        }
        None => "relay closed without a reason".into(),
    }
}

async fn control(socket: &mut Socket) -> Result<String, Error> {
    match timeout(IO_WAIT, socket.next())
        .await?
        .ok_or("EOF during attachment")??
    {
        Message::Text(line) => Ok(line),
        Message::Close(frame) => Err(closed(socket, frame).await),
        _ => Err("unexpected frame during attachment".into()),
    }
}

async fn graceful_close(socket: &mut Socket) -> Result<(), Error> {
    send(socket, Message::Close(None)).await?;
    timeout(IO_WAIT, async {
        while let Some(msg) = socket.next().await {
            if let Message::Close(frame) = msg? {
                if let Some(f) = frame {
                    if u16::from(f.code) != 1000 {
                        return Err(closed(socket, Some(f)).await);
                    }
                }
                return Ok(());
            }
        }
        Err::<(), Error>("EOF before Close acknowledgement".into())
    })
    .await?
}

async fn run_attached(
    config: &ConnectConfig,
    state: &mut SessionState,
    next_cursor: &mut Option<u64>,
    socket: &mut Socket,
    rx: &mut mpsc::UnboundedReceiver<Outbound>,
) -> Result<LoopControl, Error> {
    let mut heartbeat = tokio::time::interval_at(Instant::now() + HEARTBEAT, HEARTBEAT);
    heartbeat.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Delay);
    let mut awaiting_pong = false;
    let mut resume_input = Instant::now();
    let mut receive_buffer: Vec<u8> = Vec::new();

    loop {
        tokio::select! {
            _ = heartbeat.tick() => {
                if awaiting_pong {return Err("heartbeat timed out".into());}
                send(socket, Message::Text("PING".into())).await?;
                awaiting_pong = true;
            }
            maybe_out = async {tokio::time::sleep_until(resume_input).await; rx.recv().await} => {
                match maybe_out {
                    Some(Outbound::RawLine(line)) => {
                        match parse_command(&line) {
                            Command::Send(text) => {
                                if config.trace {
                                    println!("trace: SEND");
                                }
                                send(socket, Message::Text(format!("SEND {text}"))).await.map_err(|e| format!("SEND delivery uncertain: {e}"))?;
                            }
                            Command::Ping => {
                                if config.trace {
                                    println!("trace: sent PING");
                                }
                                send(socket, Message::Text("PING".into())).await?;
                            }
                            Command::Offset => {
                                println!("offset={}", state.current_offset);
                            }
                            Command::Wait(wait_ms) => {
                                if config.trace {
                                    println!("trace: wait {wait_ms}ms");
                                }
                                resume_input = Instant::now() + Duration::from_millis(wait_ms);
                            }
                            Command::Resume(new_offset) => {
                                if config.no_resume { return Err("offset override conflicts with --no-resume".into()); }
                                *next_cursor = Some(new_offset);
                                println!("resume_offset={new_offset}");
                            }
                            Command::Reconnect(maybe_offset) => {
                                if let Some(new_offset) = maybe_offset {
                                    if config.no_resume { return Err("offset override conflicts with --no-resume".into()); }
                                    *next_cursor = Some(new_offset);
                                    println!("resume_offset={new_offset}");
                                }
                                println!("reconnecting...");
                                if config.trace {
                                    println!("trace: reconnect requested");
                                }
                                return Ok(LoopControl::Reconnect);
                            }
                            Command::Quit => {
                                if config.trace {
                                    println!("trace: quit requested");
                                }
                                return Ok(LoopControl::Exit);
                            }
                            Command::Unknown(raw) => {
                                println!("unknown command: {raw}");
                            }
                        }
                    }
                    Some(Outbound::Quit) | None => {
                        if config.trace {
                            println!("trace: input ended");
                        }
                        return Ok(LoopControl::Exit);
                    }
                }
            }
            maybe_msg = socket.next() => {
                match maybe_msg {
                    Some(Ok(Message::Text(text))) => {
                        for line in text.split('\n') {
                            if line.is_empty() {
                                continue;
                            }
                            if config.raw {
                                println!("raw-control: {line}");
                            }
                            if line == "PONG" {
                                awaiting_pong = false;
                                if config.trace {
                                    println!("trace: recv PONG");
                                }
                                println!("pong");
                            } else {
                                return Err(format!("unexpected control after READY: {line}").into());
                            }
                        }
                    }
                    Some(Ok(Message::Binary(bin))) => {
                        if !bin.starts_with(b"DATA ") {
                            return Err("binary frame missing DATA prefix".into());
                        }
                        let payload = &bin[5..];
                        if config.raw {
                            println!("raw-data-bytes: {}", payload.len());
                        }
                        if config.trace {
                            println!(
                                "trace: recv DATA chunk={} offset_before={}",
                                payload.len(),
                                state.current_offset
                            );
                        }
                        receive_buffer.extend_from_slice(payload);

                        while let Some(newline_idx) = receive_buffer.iter().position(|b| *b == b'\n') {
                            let line_bytes: Vec<u8> = receive_buffer.drain(..=newline_idx).collect();
                            let text_bytes = &line_bytes[..line_bytes.len() - 1];
                            state.current_offset = state.current_offset.checked_add(line_bytes.len() as u64).ok_or("stream offset overflow")?;
                            save_state_if_enabled(config.state_file.as_deref(), state)?;

                            if let Ok(raw_line) = std::str::from_utf8(text_bytes) {
                                let line = raw_line.strip_suffix('\r').unwrap_or(raw_line);
                                if config.trace {
                                    println!("trace: next_offset={}", state.current_offset);
                                }
                                let event = classify_line(line, state.current_offset);
                                if config.json {
                                    println!("{}", serde_json::to_string(&event)?);
                                } else {
                                    println!("event: {:?}", event);
                                }
                            }
                        }
                    }
                    Some(Ok(Message::Close(frame))) => return Err(closed(socket, frame).await),
                    Some(Ok(Message::Ping(_))) => { timeout(IO_WAIT, socket.flush()).await??; }
                    Some(Ok(_)) => {}
                    Some(Err(err)) => return Err(Box::new(err)),
                    None => return Err("connection ended without Close".into()),
                }
            }
        }
    }
}

fn spawn_stdin_task(tx: mpsc::UnboundedSender<Outbound>) {
    // An idle terminal read must not keep the Tokio runtime alive on network failure.
    std::thread::spawn(move || {
        println!("interactive mode: type text to SEND, /ping, /offset, /wait <ms>, /reconnect [offset], /quit");
        for line in std::io::stdin().lock().lines() {
            let Ok(line) = line else { break };
            if tx.send(Outbound::RawLine(line)).is_err() {
                return;
            }
        }
        let _ = tx.send(Outbound::Quit);
    });
}

fn spawn_scenario_task(tx: mpsc::UnboundedSender<Outbound>, lines: Vec<String>, step_ms: u64) {
    tokio::spawn(async move {
        for line in lines {
            if tx.send(Outbound::RawLine(line)).is_err() {
                return;
            }
            sleep(Duration::from_millis(step_ms)).await;
        }
        let _ = tx.send(Outbound::Quit);
    });
}

fn load_scenario_lines(path: &Path) -> Result<Vec<String>, Box<dyn std::error::Error>> {
    let input = fs::read_to_string(path)?;
    let mut out = Vec::new();
    for raw in input.lines() {
        let line = raw.trim();
        if line.is_empty() || line.starts_with('#') {
            continue;
        }
        out.push(line.to_string());
    }
    Ok(out)
}

fn parse_command(line: &str) -> Command {
    if !line.starts_with('/') {
        return Command::Send(line.to_string());
    }
    if line == "/ping" {
        return Command::Ping;
    }
    if line == "/offset" {
        return Command::Offset;
    }
    if line == "/quit" {
        return Command::Quit;
    }
    if let Some(arg) = line.strip_prefix("/wait ") {
        return match arg.trim().parse::<u64>() {
            Ok(wait_ms) => Command::Wait(wait_ms),
            Err(_) => Command::Unknown(line.to_string()),
        };
    }
    if let Some(arg) = line.strip_prefix("/resume ") {
        return match arg.trim().parse::<u64>() {
            Ok(offset) => Command::Resume(offset),
            Err(_) => Command::Unknown(line.to_string()),
        };
    }
    if line == "/reconnect" {
        return Command::Reconnect(None);
    }
    if let Some(arg) = line.strip_prefix("/reconnect ") {
        return match arg.trim().parse::<u64>() {
            Ok(offset) => Command::Reconnect(Some(offset)),
            Err(_) => Command::Unknown(line.to_string()),
        };
    }
    Command::Unknown(line.to_string())
}

fn load_state_if_enabled(
    state_file: Option<&Path>,
) -> Result<Option<PersistedState>, Box<dyn std::error::Error>> {
    let Some(path) = state_file else {
        return Ok(None);
    };
    if !path.exists() {
        return Ok(None);
    }
    let raw = fs::read_to_string(path)?;
    if raw.trim().is_empty() {
        return Ok(None);
    }
    let state = serde_json::from_str::<PersistedState>(&raw)?;
    Ok(Some(state))
}

fn save_state_if_enabled(
    state_file: Option<&Path>,
    state: &SessionState,
) -> Result<(), Box<dyn std::error::Error>> {
    let Some(path) = state_file else {
        return Ok(());
    };
    if let Some(parent) = path.parent() {
        if !parent.as_os_str().is_empty() {
            fs::create_dir_all(parent)?;
        }
    }
    let payload = PersistedState {
        session_id: state.session_id.clone(),
        last_offset: state.current_offset,
    };
    let json = serde_json::to_string_pretty(&payload)?;
    fs::write(path, json)?;
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::{
        load_scenario_lines, load_state_if_enabled, parse_command, save_state_if_enabled, Command,
        SessionState,
    };
    use std::fs;
    use std::time::{SystemTime, UNIX_EPOCH};

    fn unique_path(prefix: &str) -> std::path::PathBuf {
        let nanos = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .map(|d| d.as_nanos())
            .unwrap_or(0);
        std::env::temp_dir().join(format!("{prefix}-{nanos}.tmp"))
    }

    #[test]
    fn parses_reconnect_with_offset() {
        match parse_command("/reconnect 42") {
            Command::Reconnect(Some(42)) => {}
            other => panic!("unexpected command: {other:?}"),
        }
    }

    #[test]
    fn parses_resume_with_offset() {
        match parse_command("/resume 123") {
            Command::Resume(123) => {}
            other => panic!("unexpected command: {other:?}"),
        }
    }

    #[test]
    fn ready_uses_absolute_floor_and_never_clamps_resume() {
        assert_eq!(super::ready_offset("READY 900", None).unwrap(), 900);
        assert_eq!(super::ready_offset("READY 0", Some(0)).unwrap(), 0);
        assert!(super::ready_offset("READY 5", Some(4)).is_err());
        assert!(super::ready_offset("READY +5", None).is_err());
    }

    #[test]
    fn parses_wait_with_millis() {
        match parse_command("/wait 250") {
            Command::Wait(250) => {}
            other => panic!("unexpected command: {other:?}"),
        }
    }

    #[test]
    fn state_file_round_trip() {
        let path = unique_path("moo-cli-state");
        let state = SessionState {
            session_id: "test-session".to_string(),
            current_offset: 999,
        };

        save_state_if_enabled(Some(path.as_path()), &state).expect("save state");
        let loaded = load_state_if_enabled(Some(path.as_path()))
            .expect("load state")
            .expect("state exists");

        assert_eq!(loaded.session_id, "test-session");
        assert_eq!(loaded.last_offset, 999);
        let _ = fs::remove_file(path);
    }

    #[test]
    fn scenario_loader_skips_comments_and_blank_lines() {
        let path = unique_path("moo-cli-scenario");
        fs::write(&path, "# comment\n\nlook\n/reconnect\n").expect("write scenario");

        let lines = load_scenario_lines(&path).expect("load scenario");
        assert_eq!(lines, vec!["look".to_string(), "/reconnect".to_string()]);

        let _ = fs::remove_file(path);
    }
}
