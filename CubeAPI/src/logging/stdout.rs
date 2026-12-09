// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

//! NDJSON stdout log backend.
//!
//! Writes are handled by a dedicated Tokio task so request handlers never
//! block on stdout I/O; `log` only enqueues the event.

use async_trait::async_trait;
use tokio::io::{AsyncWrite, AsyncWriteExt};
use tokio::sync::{mpsc, oneshot};

use super::{LogEvent, Logger};

enum Msg {
    Event(LogEvent),
    Flush(oneshot::Sender<()>),
}

pub struct StdoutLogger {
    tx: mpsc::UnboundedSender<Msg>,
}

impl StdoutLogger {
    pub fn new() -> Self {
        Self::with_writer(tokio::io::stdout())
    }

    /// Spawns a background task that owns `writer`; all events are serialized
    /// and written sequentially so concurrent logs cannot interleave.
    pub fn with_writer<W>(writer: W) -> Self
    where
        W: AsyncWrite + Unpin + Send + 'static,
    {
        let (tx, mut rx) = mpsc::unbounded_channel::<Msg>();

        tokio::spawn(async move {
            let mut writer = writer;
            while let Some(msg) = rx.recv().await {
                match msg {
                    Msg::Event(event) => {
                        let mut line = match serde_json::to_string(&event) {
                            Ok(line) => line,
                            Err(e) => {
                                // stderr, not stdout: never write diagnostics back
                                // into the structured log stream.
                                eprintln!("cube-api: StdoutLogger: serialise error: {e}");
                                continue;
                            }
                        };
                        line.push('\n');

                        if let Err(e) = writer.write_all(line.as_bytes()).await {
                            eprintln!("cube-api: StdoutLogger: write error: {e}");
                            continue;
                        }
                        if let Err(e) = writer.flush().await {
                            eprintln!("cube-api: StdoutLogger: flush error: {e}");
                        }
                    }
                    Msg::Flush(reply) => {
                        if let Err(e) = writer.flush().await {
                            eprintln!("cube-api: StdoutLogger: flush error: {e}");
                        }
                        let _ = reply.send(());
                    }
                }
            }
        });

        Self { tx }
    }
}

impl Default for StdoutLogger {
    fn default() -> Self {
        Self::new()
    }
}

#[async_trait]
impl Logger for StdoutLogger {
    async fn log(&self, event: LogEvent) {
        if self.tx.send(Msg::Event(event)).is_err() {
            eprintln!("cube-api: StdoutLogger: writer task has stopped; dropping log event");
        }
    }

    async fn flush(&self) {
        let (reply, rx) = oneshot::channel();
        if self.tx.send(Msg::Flush(reply)).is_err() {
            return;
        }
        let _ = rx.await;
    }

    fn name(&self) -> &'static str {
        "stdout"
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::logging::LogLevel;
    use std::sync::Arc;
    use std::sync::Mutex as StdMutex;
    use std::task::{Context, Poll};
    use tokio::io::AsyncWrite;

    #[derive(Clone, Default)]
    struct CaptureWriter(Arc<StdMutex<Vec<u8>>>);

    impl CaptureWriter {
        fn contents(&self) -> String {
            String::from_utf8(self.0.lock().unwrap().clone()).unwrap()
        }
    }

    impl AsyncWrite for CaptureWriter {
        fn poll_write(
            self: std::pin::Pin<&mut Self>,
            _cx: &mut Context<'_>,
            buf: &[u8],
        ) -> Poll<std::io::Result<usize>> {
            self.0.lock().unwrap().extend_from_slice(buf);
            Poll::Ready(Ok(buf.len()))
        }

        fn poll_flush(
            self: std::pin::Pin<&mut Self>,
            _cx: &mut Context<'_>,
        ) -> Poll<std::io::Result<()>> {
            Poll::Ready(Ok(()))
        }

        fn poll_shutdown(
            self: std::pin::Pin<&mut Self>,
            _cx: &mut Context<'_>,
        ) -> Poll<std::io::Result<()>> {
            Poll::Ready(Ok(()))
        }
    }

    #[tokio::test]
    async fn emits_one_ndjson_line() {
        let capture = CaptureWriter::default();
        let logger = StdoutLogger::with_writer(capture.clone());

        logger
            .log(LogEvent::new(LogLevel::Info, "sandbox.created").field("sandbox_id", "sb-1"))
            .await;
        logger.flush().await;

        let output = capture.contents();
        assert_eq!(
            output.lines().count(),
            1,
            "want exactly one line: {output:?}"
        );
        let value: serde_json::Value =
            serde_json::from_str(output.lines().next().unwrap()).unwrap();
        assert_eq!(value["level"], "info");
        assert_eq!(value["event"], "sandbox.created");
        assert_eq!(value["sandbox_id"], "sb-1");
    }

    #[tokio::test]
    async fn writes_concurrent_events_as_intact_lines() {
        let capture = CaptureWriter::default();
        let logger = std::sync::Arc::new(StdoutLogger::with_writer(capture.clone()));

        let mut handles = Vec::new();
        for i in 0..20 {
            let logger = logger.clone();
            handles.push(tokio::spawn(async move {
                logger
                    .log(LogEvent::new(LogLevel::Info, "test.event").field("i", i.to_string()))
                    .await;
            }));
        }
        for handle in handles {
            handle.await.unwrap();
        }
        logger.flush().await;

        let output = capture.contents();
        assert_eq!(
            output.lines().count(),
            20,
            "want 20 intact lines: {output:?}"
        );
        for line in output.lines() {
            let value: serde_json::Value = serde_json::from_str(line).unwrap();
            assert_eq!(value["event"], "test.event");
        }
    }
}
