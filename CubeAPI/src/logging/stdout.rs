// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

//! NDJSON stdout log backend.

use std::sync::Arc;

use async_trait::async_trait;
use tokio::io::{AsyncWrite, AsyncWriteExt};
use tokio::sync::Mutex;

use super::{LogEvent, Logger};

pub struct StdoutLogger<W = tokio::io::Stdout> {
    writer: Arc<Mutex<W>>,
}

impl<W> StdoutLogger<W> {
    pub fn with_writer(writer: W) -> Self {
        Self {
            writer: Arc::new(Mutex::new(writer)),
        }
    }
}

impl StdoutLogger<tokio::io::Stdout> {
    pub fn new() -> Self {
        Self::with_writer(tokio::io::stdout())
    }
}

impl Default for StdoutLogger<tokio::io::Stdout> {
    fn default() -> Self {
        Self::new()
    }
}

#[async_trait]
impl<W> Logger for StdoutLogger<W>
where
    W: AsyncWrite + Unpin + Send + 'static,
{
    async fn log(&self, event: LogEvent) {
        let mut line = match serde_json::to_string(&event) {
            Ok(line) => line,
            Err(e) => {
                tracing::error!("StdoutLogger: serialise error: {}", e);
                return;
            }
        };
        line.push('\n');

        let mut writer = self.writer.lock().await;
        if let Err(e) = writer.write_all(line.as_bytes()).await {
            tracing::error!("StdoutLogger: write error: {}", e);
            return;
        }
        if let Err(e) = writer.flush().await {
            tracing::error!("StdoutLogger: flush error: {}", e);
        }
    }

    async fn flush(&self) {
        let mut writer = self.writer.lock().await;
        let _ = writer.flush().await;
    }

    fn name(&self) -> &'static str {
        "stdout"
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::logging::LogLevel;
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
}
