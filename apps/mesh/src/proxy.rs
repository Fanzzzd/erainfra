//! The stream protocol behind ALPN `erainfra/tcp/1`, and the byte pump both ends share.
//!
//! One QUIC bidirectional stream carries one TCP connection. The dialing side (a link) opens the
//! stream and writes a header naming the service:
//!
//! ```text
//! u16 big-endian  name length (1..=64)
//! bytes           service name
//! ```
//!
//! The accepting side (an exposure) answers with one status byte, then both directions carry raw
//! bytes until each side finishes its half. The link does not wait for the status before sending:
//! the header and the first client bytes leave together, which saves a round trip per connection,
//! and a refused stream simply discards them.

use std::future::poll_fn;
use std::io;
use std::ops::{Deref, DerefMut};
use std::pin::Pin;
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::sync::{Arc, Mutex, OnceLock};
use std::task::Poll;
use std::time::{Duration, Instant};

use iroh::endpoint::{RecvStream, SendStream};
use tokio::io::{AsyncRead, AsyncReadExt, AsyncWrite, AsyncWriteExt};

pub const STATUS_OK: u8 = 0;
pub const STATUS_UNKNOWN_SERVICE: u8 = 1;
pub const STATUS_TARGET_UNREACHABLE: u8 = 2;
pub const STATUS_BUSY: u8 = 3;
pub const STATUS_FORBIDDEN: u8 = 4;

pub fn status_text(status: u8) -> &'static str {
    match status {
        STATUS_OK => "ok",
        STATUS_UNKNOWN_SERVICE => "the peer exposes no such service",
        STATUS_TARGET_UNREACHABLE => "the peer could not reach the service's target",
        STATUS_BUSY => "the peer's exposure is at its connection limit",
        STATUS_FORBIDDEN => "this endpoint is not authorized for the peer's service",
        _ => "unknown status",
    }
}

/// How long the accepting side waits for a stream header before dropping the stream.
pub const HEADER_TIMEOUT: Duration = Duration::from_secs(10);

pub async fn write_header<W: AsyncWrite + Unpin>(w: &mut W, service: &str) -> io::Result<()> {
    let len =
        u16::try_from(service.len()).map_err(|_| io::Error::other("service name too long"))?;
    if service.len() <= 64 {
        let mut buf = [0u8; 2 + 64];
        buf[..2].copy_from_slice(&len.to_be_bytes());
        buf[2..2 + service.len()].copy_from_slice(service.as_bytes());
        return w.write_all(&buf[..2 + service.len()]).await;
    }
    let mut buf = Vec::with_capacity(2 + service.len());
    buf.extend_from_slice(&len.to_be_bytes());
    buf.extend_from_slice(service.as_bytes());
    w.write_all(&buf).await
}

pub async fn read_header<R: AsyncRead + Unpin>(r: &mut R) -> io::Result<String> {
    let len = r.read_u16().await? as usize;
    if len == 0 || len > 64 {
        return Err(io::Error::new(
            io::ErrorKind::InvalidData,
            "bad service name length",
        ));
    }
    let mut name = [0u8; 64];
    r.read_exact(&mut name[..len]).await?;
    std::str::from_utf8(&name[..len])
        .map(str::to_owned)
        .map_err(|_| io::Error::new(io::ErrorKind::InvalidData, "service name is not UTF-8"))
}

/// Zero-sized marker aligning the next field in a `#[repr(C)]` struct onto its own cache line.
/// 128 bytes covers both 64-byte x86_64 and 128-byte arm64 cache lines.
#[repr(align(128))]
#[derive(Debug, Default)]
struct CacheLineAlign;

/// Byte and connection counters for one link or exposure, reported by `status`.
///
/// `bytes_sent` and `bytes_received` sit on separate cache lines so bidirectional pumps running on
/// different cores do not bounce a shared cache line on every chunk.
#[repr(C)]
#[derive(Debug, Default)]
pub struct Counters {
    _align_sent: CacheLineAlign,
    /// Bytes sent into the mesh (towards the peer).
    pub bytes_sent: AtomicU64,
    _align_recv: CacheLineAlign,
    /// Bytes received from the mesh (from the peer).
    pub bytes_received: AtomicU64,
    _align_conn: CacheLineAlign,
    pub connections_active: AtomicU64,
    pub connections_total: AtomicU64,
    pub connections_refused: AtomicU64,
}

impl Counters {
    pub fn json(&self) -> serde_json::Value {
        serde_json::json!({
            "bytes_sent": self.bytes_sent.load(Ordering::Relaxed),
            "bytes_received": self.bytes_received.load(Ordering::Relaxed),
            "connections_active": self.connections_active.load(Ordering::Relaxed),
            "connections_total": self.connections_total.load(Ordering::Relaxed),
            "connections_refused": self.connections_refused.load(Ordering::Relaxed),
        })
    }
}

/// Marks one connection active for as long as it lives.
pub struct ActiveGuard(Arc<Counters>);

impl ActiveGuard {
    pub fn new(c: Arc<Counters>) -> Self {
        c.connections_active.fetch_add(1, Ordering::Relaxed);
        c.connections_total.fetch_add(1, Ordering::Relaxed);
        Self(c)
    }
}

impl Drop for ActiveGuard {
    fn drop(&mut self) {
        self.0.connections_active.fetch_sub(1, Ordering::Relaxed);
    }
}

struct Activity {
    active: AtomicBool,
}

impl Activity {
    fn new() -> Self {
        Self {
            active: AtomicBool::new(false),
        }
    }

    #[inline]
    fn touch(&self) {
        // Skip the atomic store when already marked active in this watchdog window, avoiding
        // cross-core cache-line writes and clock syscalls in the hot pump loop.
        if !self.active.load(Ordering::Relaxed) {
            self.active.store(true, Ordering::Relaxed);
        }
    }

    fn take_active(&self) -> bool {
        self.active.swap(false, Ordering::Relaxed)
    }
}

const PUMP_BUFFER: usize = 128 * 1024;
const BUFFER_POOL_CAP: usize = 64;
/// Number of zero-copy QUIC receive chunks drained per lock and flushed in one vectored write.
const RECV_CHUNKS: usize = 64;

struct BufferPool {
    buffers: Mutex<Vec<Box<[u8]>>>,
}

impl BufferPool {
    const fn new() -> Self {
        Self {
            buffers: Mutex::new(Vec::new()),
        }
    }

    fn checkout(&'static self) -> PooledBuf {
        let buf = self
            .buffers
            .lock()
            .unwrap_or_else(|e| e.into_inner())
            .pop()
            .unwrap_or_else(|| vec![0u8; PUMP_BUFFER].into_boxed_slice());
        PooledBuf {
            buf: Some(buf),
            pool: self,
        }
    }

    fn checkin(&self, buf: Box<[u8]>) {
        let mut guard = self.buffers.lock().unwrap_or_else(|e| e.into_inner());
        if guard.len() < BUFFER_POOL_CAP {
            guard.push(buf);
        }
    }
}

static PUMP_POOL: BufferPool = BufferPool::new();

struct PooledBuf {
    buf: Option<Box<[u8]>>,
    pool: &'static BufferPool,
}

impl Deref for PooledBuf {
    type Target = [u8];

    fn deref(&self) -> &[u8] {
        self.buf.as_deref().expect("pooled buffer present")
    }
}

impl DerefMut for PooledBuf {
    fn deref_mut(&mut self) -> &mut [u8] {
        self.buf.as_deref_mut().expect("pooled buffer present")
    }
}

impl Drop for PooledBuf {
    fn drop(&mut self) {
        if let Some(buf) = self.buf.take() {
            self.pool.checkin(buf);
        }
    }
}

/// Writes `chunks` into `w` without copying into an intermediate buffer, skipping `first_offset`
/// bytes from `chunks[0]`. Uses a single `write_all` when only one non-empty chunk remains and
/// vectored `writev` otherwise.
async fn write_all_chunks<W, B>(w: &mut W, chunks: &[B], first_offset: usize) -> io::Result<usize>
where
    W: AsyncWrite + Unpin,
    B: AsRef<[u8]>,
{
    let mut idx = 0;
    let mut off = first_offset;
    while idx < chunks.len() && off >= chunks[idx].as_ref().len() {
        idx += 1;
        off = 0;
    }
    if idx >= chunks.len() {
        return Ok(0);
    }
    if idx + 1 == chunks.len() {
        let data = &chunks[idx].as_ref()[off..];
        w.write_all(data).await?;
        return Ok(data.len());
    }

    let mut total = 0usize;
    poll_fn(|cx| {
        let mut iov = [io::IoSlice::new(&[]); RECV_CHUNKS];
        loop {
            let mut n_iov = 0;
            for (i, chunk) in chunks[idx..].iter().enumerate() {
                let bytes = chunk.as_ref();
                let slice = if i == 0 { &bytes[off..] } else { bytes };
                if !slice.is_empty() {
                    iov[n_iov] = io::IoSlice::new(slice);
                    n_iov += 1;
                    if n_iov == iov.len() {
                        break;
                    }
                }
            }
            if n_iov == 0 {
                return Poll::Ready(Ok(total));
            }
            let written = match Pin::new(&mut *w).poll_write_vectored(cx, &iov[..n_iov]) {
                Poll::Pending => return Poll::Pending,
                Poll::Ready(Err(e)) => return Poll::Ready(Err(e)),
                Poll::Ready(Ok(0)) => {
                    return Poll::Ready(Err(io::Error::new(
                        io::ErrorKind::WriteZero,
                        "write zero byte into writer",
                    )));
                }
                Poll::Ready(Ok(n)) => n,
            };
            total += written;
            let mut rem = written;
            while rem > 0 && idx < chunks.len() {
                let avail = chunks[idx].as_ref().len() - off;
                if rem < avail {
                    off += rem;
                    rem = 0;
                } else {
                    rem -= avail;
                    idx += 1;
                    off = 0;
                }
            }
            while idx < chunks.len() && chunks[idx].as_ref().is_empty() {
                idx += 1;
            }
            if idx >= chunks.len() {
                return Poll::Ready(Ok(total));
            }
        }
    })
    .await
}

async fn pump_tcp_to_quic<R>(
    mut local_read: R,
    mut mesh_write: SendStream,
    counter: &AtomicU64,
    activity: &Activity,
) -> io::Result<()>
where
    R: AsyncRead + Unpin,
{
    let mut buf = PUMP_POOL.checkout();
    loop {
        let n = local_read.read(&mut buf).await?;
        if n == 0 {
            break;
        }
        mesh_write.write_all(&buf[..n]).await?;
        counter.fetch_add(n as u64, Ordering::Relaxed);
        activity.touch();
    }
    drop(buf);
    // Propagate the local TCP FIN as a QUIC stream FIN.
    mesh_write.finish().map_err(io::Error::from)
}

async fn pump_quic_to_tcp<W>(
    mut mesh_read: RecvStream,
    mut local_write: W,
    counter: &AtomicU64,
    activity: &Activity,
    status_answer: Option<&OnceLock<u8>>,
) -> io::Result<()>
where
    W: AsyncWrite + Unpin,
{
    let mut chunks = std::array::from_fn::<_, RECV_CHUNKS, _>(|_| Default::default());
    let mut status_pending = status_answer;
    while let Some(n) = mesh_read.read_many_chunks(&mut chunks).await? {
        let mut start = 0;
        let mut first_offset = 0;
        if let Some(answer) = status_pending {
            while start < n && chunks[start].is_empty() {
                start += 1;
            }
            if start == n {
                continue;
            }
            let status = chunks[start][0];
            let _ = answer.set(status);
            if status != STATUS_OK {
                return Err(io::Error::new(
                    io::ErrorKind::ConnectionRefused,
                    status_text(status),
                ));
            }
            status_pending = None;
            first_offset = 1;
        }
        let written = write_all_chunks(&mut local_write, &chunks[start..n], first_offset).await?;
        for slot in &mut chunks[..n] {
            *slot = Default::default();
        }
        if written > 0 {
            counter.fetch_add(written as u64, Ordering::Relaxed);
            activity.touch();
        }
    }
    if status_pending.is_some() {
        return Err(io::Error::new(
            io::ErrorKind::UnexpectedEof,
            "the peer closed the stream without answering",
        ));
    }
    // Propagate the QUIC stream FIN as a local TCP FIN.
    local_write.shutdown().await
}

/// Copies both directions between a local TCP connection and a mesh QUIC stream until both halves
/// finish, either side fails, or nothing has moved in either direction for `idle`.
///
/// When `status_answer` is `Some`, the link side consumes the exposure's 1-byte status prefix from
/// the first received chunk before forwarding any payload bytes. A refusal turns into a
/// `ConnectionRefused` error, which ends the splice and closes the local TCP connection; the
/// status byte stays in `status_answer` for the log line.
pub async fn splice<LR, LW>(
    local_read: LR,
    local_write: LW,
    mesh_read: RecvStream,
    mesh_write: SendStream,
    counters: &Counters,
    idle: Duration,
    status_answer: Option<&OnceLock<u8>>,
) -> io::Result<()>
where
    LR: AsyncRead + Unpin,
    LW: AsyncWrite + Unpin,
{
    let activity = Activity::new();
    let up = pump_tcp_to_quic(local_read, mesh_write, &counters.bytes_sent, &activity);
    let down = pump_quic_to_tcp(
        mesh_read,
        local_write,
        &counters.bytes_received,
        &activity,
        status_answer,
    );
    let both = async { tokio::try_join!(up, down).map(|_| ()) };
    let watchdog = async {
        let tick = (idle / 4).clamp(Duration::from_millis(50), Duration::from_secs(30));
        let mut last_active = Instant::now();
        loop {
            tokio::time::sleep(tick).await;
            if activity.take_active() {
                last_active = Instant::now();
            } else if last_active.elapsed() >= idle {
                return io::Error::new(io::ErrorKind::TimedOut, "idle timeout");
            }
        }
    };
    tokio::select! {
        r = both => r,
        e = watchdog => Err(e),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    struct PartialVectoredWriter {
        max_per_write: usize,
        out: Vec<u8>,
        vectored_calls: usize,
    }

    impl AsyncWrite for PartialVectoredWriter {
        fn poll_write(
            mut self: Pin<&mut Self>,
            _cx: &mut std::task::Context<'_>,
            buf: &[u8],
        ) -> Poll<io::Result<usize>> {
            let n = buf.len().min(self.max_per_write);
            self.out.extend_from_slice(&buf[..n]);
            Poll::Ready(Ok(n))
        }

        fn poll_write_vectored(
            mut self: Pin<&mut Self>,
            _cx: &mut std::task::Context<'_>,
            bufs: &[io::IoSlice<'_>],
        ) -> Poll<io::Result<usize>> {
            self.vectored_calls += 1;
            let mut rem = self.max_per_write;
            let mut written = 0;
            for b in bufs {
                if rem == 0 {
                    break;
                }
                let take = b.len().min(rem);
                self.out.extend_from_slice(&b[..take]);
                written += take;
                rem -= take;
            }
            Poll::Ready(Ok(written))
        }

        fn is_write_vectored(&self) -> bool {
            true
        }

        fn poll_flush(
            self: Pin<&mut Self>,
            _cx: &mut std::task::Context<'_>,
        ) -> Poll<io::Result<()>> {
            Poll::Ready(Ok(()))
        }

        fn poll_shutdown(
            self: Pin<&mut Self>,
            _cx: &mut std::task::Context<'_>,
        ) -> Poll<io::Result<()>> {
            Poll::Ready(Ok(()))
        }
    }

    #[tokio::test]
    async fn write_all_chunks_handles_status_prefix_empty_chunks_and_partial_vectored_writes() {
        let mut w = PartialVectoredWriter {
            max_per_write: 3,
            out: Vec::new(),
            vectored_calls: 0,
        };
        let chunks: &[&[u8]] = &[b"\x00ab", b"", b"cdef", b"g"];
        let written = write_all_chunks(&mut w, chunks, 1).await.unwrap();
        assert_eq!(written, 7);
        assert_eq!(w.out, b"abcdefg");
        assert!(w.vectored_calls >= 3);

        // Standalone 1-byte status chunk writes nothing.
        let mut w = PartialVectoredWriter {
            max_per_write: 16,
            out: Vec::new(),
            vectored_calls: 0,
        };
        assert_eq!(write_all_chunks(&mut w, &[b"\x00"], 1).await.unwrap(), 0);
        assert!(w.out.is_empty());

        // Single-chunk fast path skips the status prefix without vectored overhead.
        let mut w = PartialVectoredWriter {
            max_per_write: 16,
            out: Vec::new(),
            vectored_calls: 0,
        };
        assert_eq!(
            write_all_chunks(&mut w, &[b"\x00hello"], 1).await.unwrap(),
            5
        );
        assert_eq!(w.out, b"hello");
        assert_eq!(w.vectored_calls, 0);

        // Zero-byte write errors with WriteZero instead of looping.
        let mut w = PartialVectoredWriter {
            max_per_write: 0,
            out: Vec::new(),
            vectored_calls: 0,
        };
        let err = write_all_chunks(&mut w, &[b"a", b"b"], 0)
            .await
            .unwrap_err();
        assert_eq!(err.kind(), io::ErrorKind::WriteZero);
    }

    #[test]
    fn counters_separate_hot_byte_atomics_by_cache_line() {
        let sent = std::mem::offset_of!(Counters, bytes_sent);
        let recv = std::mem::offset_of!(Counters, bytes_received);
        let conn = std::mem::offset_of!(Counters, connections_active);
        assert!(
            recv - sent >= 128,
            "bytes_sent={sent}, bytes_received={recv}"
        );
        assert!(
            conn - recv >= 128,
            "bytes_received={recv}, connections_active={conn}"
        );
    }

    #[test]
    fn buffer_pool_reuses_and_caps_buffers() {
        static TEST_POOL: BufferPool = BufferPool::new();
        let first_ptr = {
            let b = TEST_POOL.checkout();
            assert_eq!(b.len(), PUMP_BUFFER);
            b.as_ptr() as usize
        };
        let second_ptr = {
            let b = TEST_POOL.checkout();
            b.as_ptr() as usize
        };
        assert_eq!(first_ptr, second_ptr, "checked-in buffer should be reused");

        let checked_out: Vec<_> = (0..BUFFER_POOL_CAP + 8)
            .map(|_| TEST_POOL.checkout())
            .collect();
        drop(checked_out);
        assert_eq!(
            TEST_POOL.buffers.lock().unwrap().len(),
            BUFFER_POOL_CAP,
            "pool size must stay bounded"
        );
    }

    #[tokio::test]
    async fn header_round_trip() {
        let mut wire = Vec::new();
        write_header(&mut wire, "pg-main_1.x").await.unwrap();
        let mut slice: &[u8] = &wire;
        assert_eq!(read_header(&mut slice).await.unwrap(), "pg-main_1.x");
        assert!(slice.is_empty());

        let max_name = "a".repeat(64);
        wire.clear();
        write_header(&mut wire, &max_name).await.unwrap();
        let mut slice: &[u8] = &wire;
        assert_eq!(read_header(&mut slice).await.unwrap(), max_name);
    }
}
