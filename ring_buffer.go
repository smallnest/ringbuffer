// Copyright 2019 smallnest. All rights reserved.
// Use of this source code is governed by a MIT-style
// license that can be found in the LICENSE file.

package ringbuffer

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"
	"unsafe"
)

var (
	// ErrTooMuchDataToWrite is returned by a non-blocking Write when the data to write
	// is more than the buffer's free space. It is never returned in overwrite mode,
	// where the oldest data is discarded to make room instead.
	ErrTooMuchDataToWrite = errors.New("too much data to write")

	// ErrIsFull is returned when the buffer is full and not blocking.
	ErrIsFull = errors.New("ringbuffer is full")

	// ErrIsEmpty is returned when the buffer is empty and not blocking.
	ErrIsEmpty = errors.New("ringbuffer is empty")

	// ErrIsNotEmpty is returned when the buffer is not empty and not blocking.
	ErrIsNotEmpty = errors.New("ringbuffer is not empty")

	// ErrAcquireLock is returned when the lock is not acquired on Try operations.
	ErrAcquireLock = errors.New("unable to acquire lock")

	// ErrWriteOnClosed is returned when write on a closed ringbuffer.
	ErrWriteOnClosed = errors.New("write on closed ringbuffer")

	// ErrReaderClosed is returned when a ReadClosed closed the ringbuffer.
	ErrReaderClosed = errors.New("reader closed")

	// ErrReset is returned when Reset() is called, causing pending operations to abort.
	ErrReset = errors.New("reset called")
)

// RingBuffer is a circular buffer that implements io.ReaderWriter interface.
// It operates like a buffered pipe, where data is written to a RingBuffer
// and can be read back from another goroutine.
// It is safe to concurrently read and write RingBuffer.
type RingBuffer struct {
	buf        []byte
	size       int
	r          int // next position to read
	w          int // next position to write
	isFull     bool
	err        error
	block      bool
	overwrite  bool          // when true, overwrite old data when buffer is full
	rTimeout   time.Duration // Applies to writes (waits for the read condition)
	wTimeout   time.Duration // Applies to read (wait for the write condition)
	noClOnTo   bool          // do not set buffer in error on a timeout
	mu         sync.Mutex
	writeMu    sync.Mutex // serializes the write side so ReadFrom can release mu while blocked in rd.Read
	wg         sync.WaitGroup
	readCond   *sync.Cond    // Signaled when data has been read.
	writeCond  *sync.Cond    // Signaled when data has been written.
	notify     chan struct{} // Signaled when data is written or state changes; see Notify.
	generation int64         // Incremented on Reset() to invalidate current waiters
	sending    bool          // WriteTo is in w.Write with a slice of buf, without holding mu
}

// New returns a new RingBuffer whose buffer has the given size.
func New(size int) *RingBuffer {
	return &RingBuffer{
		buf:    make([]byte, size),
		size:   size,
		notify: make(chan struct{}, 1),
	}
}

// NewBuffer returns a new RingBuffer whose buffer is provided.
func NewBuffer(b []byte) *RingBuffer {
	return &RingBuffer{
		buf:    b,
		size:   len(b),
		notify: make(chan struct{}, 1),
	}
}

// SetBlocking sets the blocking mode of the ring buffer.
// If block is true, Read and Write will block when there is no data to read or no space to write.
// If block is false, Read and Write will return ErrIsEmpty or ErrIsFull immediately.
// By default, the ring buffer is not blocking.
// In overwrite mode there is always space, since the oldest data can be discarded
// (see SetOverwrite). Write therefore never blocks in that mode.
// This setting should be called before any Read or Write operation or after a Reset.
func (r *RingBuffer) SetBlocking(block bool) *RingBuffer {
	r.block = block
	if block {
		r.readCond = sync.NewCond(&r.mu)
		r.writeCond = sync.NewCond(&r.mu)
	}
	return r
}

// SetOverwrite sets the overwrite mode of the ring buffer.
// If overwrite is true, Write operations will overwrite the oldest data when the buffer is full,
// similar to a traditional circular buffer. The read pointer will advance to skip overwritten data.
// Because room is always made by discarding the oldest data, a blocking Write never waits for a
// reader in this mode.
// A write that does not fit keeps the last size bytes of the data: the bytes before them are
// overwritten by the bytes that follow, so the write is reported as fully accepted
// (n == len(p), err == nil) even though those leading bytes were never copied.
// If overwrite is false (default), Write will return ErrIsFull or block (if blocking mode is enabled).
func (r *RingBuffer) SetOverwrite(overwrite bool) *RingBuffer {
	r.overwrite = overwrite
	return r
}

// WithCancel sets a context to cancel the ring buffer.
// When the context is canceled, the ring buffer will be closed with the context error.
// A goroutine will be started and run until the provided context is canceled.
func (r *RingBuffer) WithCancel(ctx context.Context) *RingBuffer {
	go func() {
		<-ctx.Done()
		r.CloseWithError(ctx.Err())
	}()
	return r
}

// WithTimeout will set a blocking read/write timeout.
// If no reads or writes occur within the timeout,
// the ringbuffer will be closed and context.DeadlineExceeded will be returned.
// A timeout of 0 or less will disable timeouts (default).
func (r *RingBuffer) WithTimeout(d time.Duration) *RingBuffer {
	r.mu.Lock()
	r.rTimeout = d
	r.wTimeout = d
	r.mu.Unlock()
	return r
}

// WithReadTimeout will set a blocking read timeout.
// Reads refers to any call that reads data from the buffer.
// If no writes occur within the timeout,
// the ringbuffer will be closed and context.DeadlineExceeded will be returned.
// A timeout of 0 or less will disable timeouts (default).
func (r *RingBuffer) WithReadTimeout(d time.Duration) *RingBuffer {
	r.mu.Lock()
	// Read operations wait for writes to complete,
	// therefore we set the wTimeout.
	r.wTimeout = d
	r.mu.Unlock()
	return r
}

// WithWriteTimeout will set a blocking write timeout.
// Write refers to any call that writes data into the buffer.
// If no reads occur within the timeout,
// the ringbuffer will be closed and context.DeadlineExceeded will be returned.
// A timeout of 0 or less will disable timeouts (default).
func (r *RingBuffer) WithWriteTimeout(d time.Duration) *RingBuffer {
	r.mu.Lock()
	// Write operations wait for reads to complete,
	// therefore we set the rTimeout.
	r.rTimeout = d
	r.mu.Unlock()
	return r
}

// WithNoCloseOnTimeout will set the ringbuffer to not close on timeout.
// By default, the ringbuffer will close on timeout and return context.DeadlineExceeded.
// When this option is set, the ringbuffer will not close on timeout (but still return
// context.DeadlineExceeded) and will continue to operate.
// This is useful when you want to handle timeouts without closing the ringbuffer.
func (r *RingBuffer) WithNoCloseOnTimeout() *RingBuffer {
	r.mu.Lock()
	r.noClOnTo = true
	r.mu.Unlock()
	return r
}

func (r *RingBuffer) setErr(err error, locked bool) error {
	if !locked {
		r.mu.Lock()
		defer r.mu.Unlock()
	}
	if r.err != nil && r.err != io.EOF {
		return r.err
	}

	switch err {
	// Internal errors are transient
	case nil, ErrIsEmpty, ErrIsFull, ErrAcquireLock, ErrTooMuchDataToWrite, ErrIsNotEmpty:
		return err
	default:
		r.err = err
		// The conds only exist in blocking mode (see SetBlocking), so this guard
		// is nil-safety rather than policy. notify is allocated by both
		// constructors and must fire in either mode: a consumer selecting on
		// Notify still has to learn that the buffer closed.
		if r.block {
			r.readCond.Broadcast()
			r.writeCond.Broadcast()
		}
		r.signalNotify()
	}
	return err
}

func (r *RingBuffer) readErr(locked bool) error {
	if !locked {
		r.mu.Lock()
		defer r.mu.Unlock()
	}
	if r.err != nil {
		if r.err == io.EOF {
			if r.w == r.r && !r.isFull {
				return io.EOF
			}
			return nil
		}
		return r.err
	}
	return nil
}

// Read reads up to len(p) bytes into p. It returns the number of bytes read (0 <= n <= len(p)) and any error encountered.
// Even if Read returns n < len(p), it may use all of p as scratch space during the call.
// If some data is available but not len(p) bytes, Read conventionally returns what is available instead of waiting for more.
// When Read encounters an error or end-of-file condition after successfully reading n > 0 bytes, it returns the number of bytes read.
// It may return the (non-nil) error from the same call or return the error (and n == 0) from a subsequent call.
// Callers should always process the n > 0 bytes returned before considering the error err.
// Doing so correctly handles I/O errors that happen after reading some bytes and also both of the allowed EOF behaviors.
func (r *RingBuffer) Read(p []byte) (n int, err error) {
	if len(p) == 0 {
		return 0, r.readErr(false)
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.readErr(true); err != nil {
		return 0, err
	}

	r.wg.Add(1)
	defer r.wg.Done()
	n, err = r.read(p)
	for err == ErrIsEmpty && r.block {
		// Record the generation before waiting. If Reset() increments the generation,
		// we will detect it after waking up and continue waiting (as if nothing happened).
		myGen := r.generation
		if !r.waitWrite() {
			return 0, context.DeadlineExceeded
		}
		// If generation changed, Reset() happened while we were waiting.
		// Go back to waiting - the buffer was reset and we should continue as normal.
		if myGen != r.generation {
			continue
		}
		if err = r.readErr(true); err != nil {
			break
		}
		n, err = r.read(p)
	}
	if r.block && n > 0 {
		r.readCond.Broadcast()
	}
	return n, err
}

// TryRead read up to len(p) bytes into p like Read, but it is never blocking.
// If it does not succeed to acquire the lock, it returns ErrAcquireLock.
func (r *RingBuffer) TryRead(p []byte) (n int, err error) {
	ok := r.mu.TryLock()
	if !ok {
		return 0, ErrAcquireLock
	}
	defer r.mu.Unlock()
	if err := r.readErr(true); err != nil {
		return 0, err
	}
	if len(p) == 0 {
		return 0, r.readErr(true)
	}

	n, err = r.read(p)
	if r.block && n > 0 {
		r.readCond.Broadcast()
	}
	return n, err
}

// copyFromBuffer copies data from the ring buffer to dst without modifying the read pointer.
// Returns the number of bytes copied. Does not check for errors.
func (r *RingBuffer) copyFromBuffer(dst []byte) int {
	if r.w == r.r && !r.isFull {
		return 0
	}

	var n int
	if r.w > r.r {
		n = r.w - r.r
		n = min(n, len(dst))

		copy(dst, r.buf[r.r:r.r+n])
		return n
	}

	n = r.size - r.r + r.w
	n = min(n, len(dst))

	if r.r+n <= r.size {
		copy(dst, r.buf[r.r:r.r+n])
	} else {
		c1 := r.size - r.r
		copy(dst, r.buf[r.r:r.size])
		c2 := n - c1
		copy(dst[c1:], r.buf[0:c2])
	}
	return n
}

func (r *RingBuffer) read(p []byte) (n int, err error) {
	if r.w == r.r && !r.isFull {
		return 0, ErrIsEmpty
	}

	n = r.copyFromBuffer(p)
	if n == 0 {
		return 0, ErrIsEmpty
	}

	r.r = (r.r + n) % r.size
	r.isFull = false

	return n, r.readErr(true)
}

// Returns true if a read may have happened.
// Returns false if waited longer than rTimeout.
// Must be called when locked and returns locked.
func (r *RingBuffer) waitRead() (ok bool) {
	if r.rTimeout <= 0 {
		r.readCond.Wait()
		return true
	}
	start := time.Now()
	defer time.AfterFunc(r.rTimeout, r.readCond.Broadcast).Stop()

	r.readCond.Wait()
	if time.Since(start) >= r.rTimeout {
		if !r.noClOnTo {
			r.setErr(context.DeadlineExceeded, true) //nolint errcheck
		}
		return false
	}
	return true
}

// ReadByte reads and returns the next byte from the input or ErrIsEmpty.
func (r *RingBuffer) ReadByte() (b byte, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err = r.readErr(true); err != nil {
		return 0, err
	}
	for r.w == r.r && !r.isFull {
		if r.block {
			// Record the generation before waiting. If Reset() increments the generation,
			// we will detect it after waking up and continue waiting.
			myGen := r.generation
			if !r.waitWrite() {
				return 0, context.DeadlineExceeded
			}
			// If generation changed, Reset() happened while we were waiting.
			// Go back to waiting - the buffer was reset.
			if myGen != r.generation {
				continue
			}
			err = r.readErr(true)
			if err != nil {
				return 0, err
			}
			continue
		}
		return 0, ErrIsEmpty
	}
	b = r.buf[r.r]
	r.r++
	if r.r == r.size {
		r.r = 0
	}

	r.isFull = false
	if r.block {
		r.readCond.Broadcast()
	}
	return b, r.readErr(true)
}

// checkWriteErr checks if the buffer has an error that should prevent writes.
// Returns the appropriate error to return (nil if write can proceed).
// Must be called with mutex held.
func (r *RingBuffer) checkWriteErr() error {
	if r.err == nil {
		return nil
	}
	if r.err == io.EOF {
		return ErrWriteOnClosed
	}
	return r.err
}

// Write writes len(p) bytes from p to the underlying buf.
// It returns the number of bytes written from p (0 <= n <= len(p))
// and any error encountered that caused the write to stop early.
// If blocking n < len(p) will be returned only if an error occurred.
// Write returns a non-nil error if it returns n < len(p).
// Write will not modify the slice data, even temporarily.
// In overwrite mode Write never blocks and never fails; see SetOverwrite for
// which bytes of an oversized write survive.
func (r *RingBuffer) Write(p []byte) (n int, err error) {
	if len(p) == 0 {
		return 0, r.setErr(nil, false)
	}
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.checkWriteErr(); err != nil {
		return 0, err
	}
	// Count the dropped bytes as written: they are accepted, then overwritten by
	// the bytes that follow them.
	p, wrote := r.fitOverwrite(p)
	for len(p) > 0 {
		n, err = r.write(p)
		wrote += n
		if !r.block || err == nil {
			break
		}
		err = r.setErr(err, true)
		// r.block is true here: the check above breaks out otherwise.
		if err == ErrIsFull || err == ErrTooMuchDataToWrite {
			// Record the generation before waiting. If Reset() increments the generation,
			// we will detect it after waking up and continue waiting.
			myGen := r.generation
			r.writeCond.Broadcast()
			if !r.waitRead() {
				return wrote, context.DeadlineExceeded
			}
			// If generation changed, Reset() happened while we were waiting.
			// Go back to waiting - the buffer was reset.
			if myGen != r.generation {
				p = p[n:]
				err = nil
				continue
			}
			p = p[n:]
			err = nil
			continue
		}
		break
	}
	if r.block && wrote > 0 {
		r.writeCond.Broadcast()
	}

	return wrote, r.setErr(err, true)
}

// Grow the buffer grow the current buffer by creating a new one and moving the data.
// Calling Grow will unblock writes
func (r *RingBuffer) Grow(n int) {
	r.mu.Lock()
	r.grow(n)
	r.mu.Unlock()
}

func (r *RingBuffer) grow(n int) {
	if n <= 0 {
		return
	}
	length := r.length()
	newSize := r.size + n
	newBuf := make([]byte, newSize)

	if length > 0 {
		if r.isFull {
			k := copy(newBuf, r.buf[r.r:r.size])
			copy(newBuf[k:], r.buf[:r.r])
		} else if r.w > r.r {
			copy(newBuf, r.buf[r.r:r.w])
		} else {
			k := copy(newBuf, r.buf[r.r:r.size])
			copy(newBuf[k:], r.buf[:r.w])
		}
	}

	r.buf = newBuf
	r.size = newSize
	r.r = 0
	r.w = length

	r.isFull = length == newSize
	if r.block && r.readCond != nil {
		r.readCond.Broadcast()
	}

}

// waitWrite will wait for a write event.
// Returns true if a write may have happened.
// Returns false if waited longer than wTimeout.
// Must be called when locked and returns locked.
func (r *RingBuffer) waitWrite() (ok bool) {
	if r.wTimeout <= 0 {
		r.writeCond.Wait()
		return true
	}

	start := time.Now()
	defer time.AfterFunc(r.wTimeout, r.writeCond.Broadcast).Stop()

	r.writeCond.Wait()
	if time.Since(start) >= r.wTimeout {
		if !r.noClOnTo {
			r.setErr(context.DeadlineExceeded, true) //nolint errcheck
		}
		return false
	}
	return true
}

// ReadFrom will fulfill the write side of the ringbuffer.
// This will do writes directly into the buffer,
// therefore avoiding a mem-copy when using the Write.
//
// ReadFrom will not automatically close the buffer even after returning.
// For that call CloseWriter().
//
// ReadFrom reads data from r until EOF or error.
// The return value n is the number of bytes read.
// Any error except EOF encountered during the read is also returned,
// and the error will cause the Read side to fail as well.
// ReadFrom only available in blocking mode.
//
// While a ReadFrom is in progress the read pointer is released between reads, so
// Read, Peek, Length, Free and IsEmpty stay responsive even when the source is
// idle and blocked in Read. Concurrent Write/WriteByte calls are serialized
// against ReadFrom and wait while a single read into the buffer is in flight.
func (r *RingBuffer) ReadFrom(rd io.Reader) (n int64, err error) {
	if !r.block {
		return 0, errors.New("RingBuffer: ReadFrom only available in blocking mode")
	}
	// ReadFrom is the write side for its whole duration. Serialize against other
	// writers so we can release r.mu while blocked in rd.Read without a
	// concurrent Write scribbling into the window we reserved or moving r.w out
	// from under our snapshot. The read/inspection side never takes writeMu, so
	// it is unaffected.
	r.writeMu.Lock()
	defer r.writeMu.Unlock()

	zeroReads := 0
	for {
		r.mu.Lock()
		if err = r.readErr(true); err != nil {
			r.mu.Unlock()
			return n, err
		}
		if r.isFull {
			// Wait for a read.
			if !r.waitRead() {
				r.mu.Unlock()
				return n, context.DeadlineExceeded
			}
			r.mu.Unlock()
			continue
		}

		// Reserve the contiguous free window and snapshot what we will commit
		// against. The window is free space beyond the write pointer, disjoint
		// from the committed [r, w) region that readers and Peek/Length touch.
		var toRead []byte
		if r.w >= r.r {
			// After reader, read until end of buffer.
			toRead = r.buf[r.w:]
		} else {
			// Before reader, read until reader.
			if r.w >= r.size || r.r > r.size {
				// Pointers are corrupted, return error to prevent panic.
				r.mu.Unlock()
				return n, errors.New("RingBuffer: internal state corrupted")
			}
			toRead = r.buf[r.w:r.r]
		}
		startW := r.w
		size := r.size
		gen := r.generation
		r.mu.Unlock()

		// Read with no lock held: this is where an idle source blocks, and where
		// every other method must stay responsive.
		nr, rerr := rd.Read(toRead)

		r.mu.Lock()
		if r.generation != gen {
			// Reset() happened while we were blocked in rd.Read. The snapshot is
			// stale and any bytes read belong to a buffer that no longer exists;
			// drop them and recompute against the fresh state.
			r.mu.Unlock()
			continue
		}
		// Commit, also when the bytes came with an error.
		if nr > 0 {
			if r.size == size {
				// writeMu keeps us the only writer, so startW == r.w still holds.
				r.w = (startW + nr) % r.size
				r.isFull = r.r == r.w
			} else {
				// Grow() moved the data to a new buffer while we were blocked in
				// rd.Read, so the bytes are in the old one. Copy them over. They
				// always fit: they fitted before, and Grow only adds space.
				r.write(toRead[:nr]) //nolint errcheck
			}
			n += int64(nr)
		}
		if rerr != nil && rerr != io.EOF {
			err = r.setErr(rerr, true)
			r.mu.Unlock()
			break
		}
		if nr == 0 && rerr == nil {
			zeroReads++
			if zeroReads >= 100 {
				err = r.setErr(io.ErrNoProgress, true)
			}
			r.mu.Unlock()
			continue
		}
		zeroReads = 0

		r.writeCond.Broadcast()
		r.signalNotify()
		eof := rerr == io.EOF
		r.mu.Unlock()
		if eof {
			// We do not close.
			break
		}
	}
	return n, err
}

// WriteTo writes data to w until there's no more data to write or
// when an error occurs. The return value n is the number of bytes
// written. Any error encountered during the write is also returned.
//
// If a non-nil error is returned the write side will also see the error.
func (r *RingBuffer) WriteTo(w io.Writer) (n int64, err error) {
	if !r.block {
		return 0, errors.New("RingBuffer: WriteTo only available in blocking mode")
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	// Don't write more than half, to unblock reads earlier.
	maxWrite := len(r.buf) / 2
	// But write at least 8K if possible
	if maxWrite < 8<<10 {
		maxWrite = len(r.buf)
	}
	for {
		if err = r.readErr(true); err != nil {
			break
		}
		if r.r == r.w && !r.isFull {
			// Wait for a write to make space
			if !r.waitWrite() {
				return n, context.DeadlineExceeded
			}
			continue
		}

		var toWrite []byte
		if r.r >= r.w {
			// After writer, we can write until end of buffer
			toWrite = r.buf[r.r:]
		} else {
			// Before reader, we can read until writer.
			toWrite = r.buf[r.r:r.w]
		}
		if len(toWrite) > maxWrite {
			toWrite = toWrite[:maxWrite]
		}
		gen := r.generation
		r.sending = true
		// Unlock while reading
		r.mu.Unlock()
		nr, werr := w.Write(toWrite)
		r.mu.Lock()
		r.sending = false
		if werr != nil {
			n += int64(nr)
			err = r.setErr(werr, true)
			break
		}
		if nr != len(toWrite) {
			n += int64(nr)
			err = r.setErr(io.ErrShortWrite, true)
			break
		}
		if r.generation != gen {
			// Reset() happened while we were blocked in w.Write. The bytes are
			// written, so count them, but the read pointer now belongs to the
			// fresh state and must not move.
			n += int64(nr)
			continue
		}
		r.r += nr
		if r.r == r.size {
			r.r = 0
		}
		r.isFull = false
		n += int64(nr)
		r.readCond.Broadcast()
	}
	if err == io.EOF {
		err = nil
	}
	return n, err
}

// Copy will pipe all data from the reader to the writer through the ringbuffer.
// The ringbuffer will switch to blocking mode.
// Reads and writes will be done async.
// No internal mem-copies are used for the transfer.
//
// Calling CloseWithError will cancel the transfer and make the function return when
// any ongoing reads or writes have finished.
//
// Calling Read or Write functions concurrently with running this will lead to unpredictable results.
func (r *RingBuffer) Copy(dst io.Writer, src io.Reader) (written int64, err error) {
	r.SetBlocking(true)
	var wg sync.WaitGroup
	wg.Go(func() {
		_, _ = r.ReadFrom(src) //nolint errcheck
		r.CloseWriter()
	})
	defer wg.Wait()
	return r.WriteTo(dst)
}

// TryWrite writes len(p) bytes from p to the underlying buf like Write, but it is not blocking.
// If it does not succeed to acquire the lock, it returns ErrAcquireLock.
func (r *RingBuffer) TryWrite(p []byte) (n int, err error) {
	if len(p) == 0 {
		return 0, r.setErr(nil, false)
	}
	if !r.writeMu.TryLock() {
		return 0, ErrAcquireLock
	}
	defer r.writeMu.Unlock()
	ok := r.mu.TryLock()
	if !ok {
		return 0, ErrAcquireLock
	}
	defer r.mu.Unlock()
	if err := r.checkWriteErr(); err != nil {
		return 0, err
	}

	p, dropped := r.fitOverwrite(p)
	written, err := r.write(p)
	if r.block && written > 0 {
		r.writeCond.Broadcast()
	}
	return dropped + written, r.setErr(err, true)
}

// fitOverwrite trims p for a write in overwrite mode. The buffer keeps only the
// last size bytes of a write that does not fit: the bytes before them are
// overwritten by the bytes that follow them, so copying them would be wasted
// work. The dropped bytes are still part of what the caller wrote, hence the
// returned count.
// A zero-sized buffer is left alone, since it cannot keep anything anyway.
// Must be called with the mutex held.
func (r *RingBuffer) fitOverwrite(p []byte) ([]byte, int) {
	if !r.overwrite || r.size == 0 || len(p) <= r.size {
		return p, 0
	}
	dropped := len(p) - r.size
	return p[dropped:], dropped
}

func (r *RingBuffer) write(p []byte) (n int, err error) {
	// In overwrite mode, we always allow writing by discarding old data
	if r.overwrite && len(p) > 0 {
		var avail int
		if r.w == r.r && r.isFull {
			// Buffer is full, no space available
			avail = 0
		} else if r.w >= r.r {
			avail = r.size - r.w + r.r
		} else {
			avail = r.r - r.w
		}

		// If we need more space than available, discard old data
		if len(p) > avail {
			// Advance read pointer to make room
			needed := len(p) - avail
			// Never discard more than the buffer actually holds.
			if used := r.size - avail; needed > used {
				needed = used
			}
			r.r = (r.r + needed) % r.size
			// If buffer was full, it's no longer full after advancing read pointer
			r.isFull = false
		}
	}

	if r.isFull {
		return 0, ErrIsFull
	}

	var avail int
	if r.w >= r.r {
		avail = r.size - r.w + r.r
	} else {
		avail = r.r - r.w
	}

	if len(p) > avail {
		err = ErrTooMuchDataToWrite
		p = p[:avail]
	}
	n = len(p)

	if r.w >= r.r {
		c1 := r.size - r.w
		if c1 >= n {
			copy(r.buf[r.w:], p)
			r.w += n
		} else {
			copy(r.buf[r.w:], p[:c1])
			c2 := n - c1
			copy(r.buf[0:], p[c1:])
			r.w = c2
		}
	} else {
		copy(r.buf[r.w:], p)
		r.w += n
	}

	if r.w == r.size {
		r.w = 0
	}
	if r.w == r.r {
		r.isFull = true
	}

	if n > 0 {
		r.signalNotify()
	}

	return n, err
}

// WriteByte writes one byte into buffer, and returns ErrIsFull if the buffer is full.
func (r *RingBuffer) WriteByte(c byte) error {
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.checkWriteErr(); err != nil {
		return err
	}
	err := r.writeByte(c)
	for err == ErrIsFull && r.block {
		// Record the generation before waiting. If Reset() increments the generation,
		// we will detect it after waking up and continue waiting.
		myGen := r.generation
		if !r.waitRead() {
			return context.DeadlineExceeded
		}
		// If generation changed, Reset() happened while we were waiting.
		// Go back to waiting - the buffer was reset.
		if myGen != r.generation {
			err = r.writeByte(c)
			continue
		}
		err = r.setErr(r.writeByte(c), true)
	}
	if r.block && err == nil {
		r.writeCond.Broadcast()
	}
	return err
}

// TryWriteByte writes one byte into buffer without blocking.
// If it does not succeed to acquire the lock, it returns ErrAcquireLock.
func (r *RingBuffer) TryWriteByte(c byte) error {
	if !r.writeMu.TryLock() {
		return ErrAcquireLock
	}
	defer r.writeMu.Unlock()
	ok := r.mu.TryLock()
	if !ok {
		return ErrAcquireLock
	}
	defer r.mu.Unlock()
	if err := r.checkWriteErr(); err != nil {
		return err
	}

	err := r.writeByte(c)
	if err == nil && r.block {
		r.writeCond.Broadcast()
	}
	return err
}

func (r *RingBuffer) writeByte(c byte) error {
	if r.err != nil {
		return r.err
	}
	if r.w == r.r && r.isFull {
		// In overwrite mode, discard the oldest byte and write the new one
		if r.overwrite {
			r.r++
			if r.r == r.size {
				r.r = 0
			}
		} else {
			return ErrIsFull
		}
	}
	r.buf[r.w] = c
	r.w++

	if r.w == r.size {
		r.w = 0
	}
	if r.w == r.r {
		r.isFull = true
	}

	r.signalNotify()

	return nil
}

// Length returns the number of bytes that can be read without blocking.
func (r *RingBuffer) Length() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.length()
}

// Capacity returns the size of the underlying buffer.
func (r *RingBuffer) Capacity() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.size
}

// Free returns the number of bytes that can be written without blocking.
func (r *RingBuffer) Free() int {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.w == r.r {
		if r.isFull {
			return 0
		}
		return r.size
	}

	if r.w < r.r {
		return r.r - r.w
	}

	return r.size - r.w + r.r
}

// WriteString writes the contents of the string s to buffer, which accepts a slice of bytes.
func (r *RingBuffer) WriteString(s string) (n int, err error) {
	x := (*[2]uintptr)(unsafe.Pointer(&s))
	h := [3]uintptr{x[0], x[1], x[1]}
	buf := *(*[]byte)(unsafe.Pointer(&h))
	return r.Write(buf)
}

// Bytes returns all available read bytes.
// It does not move the read pointer and only copy the available data.
// If the dst is big enough, it will be used as destination,
// otherwise a new buffer will be allocated.
func (r *RingBuffer) Bytes(dst []byte) []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	getDst := func(n int) []byte {
		if cap(dst) < n {
			return make([]byte, n)
		}
		return dst[:n]
	}

	if r.w == r.r {
		if r.isFull {
			buf := getDst(r.size)
			copy(buf, r.buf[r.r:])
			copy(buf[r.size-r.r:], r.buf[:r.w])
			return buf
		}
		return nil
	}

	if r.w > r.r {
		buf := getDst(r.w - r.r)
		copy(buf, r.buf[r.r:r.w])
		return buf
	}

	n := r.size - r.r + r.w
	buf := getDst(n)

	if r.r+n < r.size {
		copy(buf, r.buf[r.r:r.r+n])
	} else {
		c1 := r.size - r.r
		copy(buf, r.buf[r.r:r.size])
		c2 := n - c1
		copy(buf[c1:], r.buf[0:c2])
	}

	return buf
}

// IsFull returns true when the ringbuffer is full.
func (r *RingBuffer) IsFull() bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.isFull
}

// IsEmpty returns true when the ringbuffer is empty.
func (r *RingBuffer) IsEmpty() bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	return !r.isFull && r.w == r.r
}

// CloseWithError closes the writer; reads will return
// no bytes and the error err, or EOF if err is nil.
//
// CloseWithError never overwrites the previous error if it exists
// and always returns nil.
func (r *RingBuffer) CloseWithError(err error) {
	if err == nil {
		err = io.EOF
	}
	r.setErr(err, false) //nolint errcheck
}

// CloseWriter closes the writer.
// Reads will return any remaining bytes and io.EOF.
func (r *RingBuffer) CloseWriter() {
	r.setErr(io.EOF, false) //nolint errcheck
}

// Flush waits for the buffer to be empty and fully read.
// If not blocking ErrIsNotEmpty will be returned if the buffer still contains data.
func (r *RingBuffer) Flush() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for r.w != r.r || r.isFull {
		err := r.readErr(true)
		if err != nil {
			if err == io.EOF {
				err = nil
			}
			return err
		}
		if !r.block {
			return ErrIsNotEmpty
		}
		if !r.waitRead() {
			return context.DeadlineExceeded
		}
	}

	err := r.readErr(true)
	if err == io.EOF {
		return nil
	}
	return err
}

// Reset the read pointer and writer pointer to zero.
func (r *RingBuffer) Reset() {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.block {
		// In blocking mode, increment generation to invalidate current waiters.
		// They will wake up, see the generation changed, and go back to waiting.
		// This makes Reset() transparent to waiters - they continue waiting as if nothing happened.
		//
		// Note: We don't wait for wg.Wait() in blocking mode since waiters may
		// block indefinitely. The generation mechanism ensures they handle the reset correctly.
		r.generation++
		r.readCond.Broadcast()
		r.writeCond.Broadcast()
		r.signalNotify()
		if r.sending {
			// WriteTo is still sending from the old buffer. Leave it that one, so
			// that new writes do not change the bytes under it.
			r.buf = make([]byte, r.size)
			r.sending = false
		}
		r.r = 0
		r.w = 0
		r.err = nil
		r.isFull = false
		return
	}

	// In non-blocking mode, set error to return immediately to any readers/writers.
	r.setErr(ErrReset, true) //nolint errcheck

	// Unlock the mutex so readers/writers can finish.
	r.mu.Unlock()
	r.wg.Wait()
	r.mu.Lock()
	r.r = 0
	r.w = 0
	r.err = nil
	r.isFull = false
}

// WriteCloser returns a WriteCloser that writes to the ring buffer.
// When the returned WriteCloser is closed, it will wait for all data to be read before returning.
func (r *RingBuffer) WriteCloser() io.WriteCloser {
	return &writeCloser{RingBuffer: r}
}

type writeCloser struct {
	*RingBuffer
}

// Close provides a close method for the WriteCloser.
func (wc *writeCloser) Close() error {
	wc.CloseWriter()
	return wc.Flush()
}

// ReadCloser returns a io.ReadCloser that reads to the ring buffer.
// When the returned ReadCloser is closed, ErrReaderClosed will be returned on any writes done afterwards.
func (r *RingBuffer) ReadCloser() io.ReadCloser {
	return &readCloser{RingBuffer: r}
}

type readCloser struct {
	*RingBuffer
}

// Close provides a close method for the ReadCloser.
func (rc *readCloser) Close() error {
	rc.CloseWithError(ErrReaderClosed)
	err := rc.readErr(false)
	if err == ErrReaderClosed {
		err = nil
	}
	return err
}

// Notify returns a channel that is signaled whenever data is written to the
// buffer, or when the buffer is closed or reset.
//
// It exists for consumers that cannot simply block in Read. A consumer that must
// wait on several things at once — new data, plus events from elsewhere — needs
// every source of wakeup to be selectable, and a blocking read is not. Peek is
// also non-blocking by design, so a consumer that wants to look at data without
// consuming it has nothing to wait on. This channel is that wait.
//
// The channel has capacity 1 and signals coalesce: it reports that something
// changed, never how much or how often. A woken consumer must re-inspect the
// buffer rather than assume anything about its state. A signal may also arrive
// spuriously, so treat it as a hint to look, not as a promise of data.
//
// Signals are delivered regardless of blocking mode.
//
// Notify is not a broadcast: a send wakes exactly one receiver, so it is meant
// for a single waiting consumer. If several goroutines select on the same
// channel, one signal wakes only one of them and the others may keep waiting.
//
// Because a signal is spent by the receive, a wakeup must not be discarded
// without looking. Re-inspect the buffer before waiting again.
func (r *RingBuffer) Notify() <-chan struct{} {
	return r.notify
}

// signalNotify performs a non-blocking send on the notify channel. Safe to call
// with r.mu held: the send never blocks, since a pending signal already conveys
// everything a later one would.
//
// Placement differs from writeCond.Broadcast on purpose. Broadcasts live in the
// exported entry points; notify is signalled from the internal write() and
// writeByte() funnels instead, for two reasons:
//
//   - Coverage. writeByte has four callers and only two of them broadcast; the
//     rest are covered transitively, which takes tracing to confirm. Signalling
//     at the funnel means a new caller cannot be missed.
//   - Blocking mode. Most broadcasts sit inside `if r.block` guards, because the
//     conds are nil otherwise. Mirroring that placement would silence Notify for
//     a non-blocking buffer, which consumers are entitled to use.
//
// Extra signals cost nothing: the channel has capacity 1 and coalesces, and the
// documented contract is that a wakeup means "look", not "there is data".
func (r *RingBuffer) signalNotify() {
	select {
	case r.notify <- struct{}{}:
	default:
	}
}

// Peek reads up to len(p) bytes into p without moving the read pointer.
func (r *RingBuffer) Peek(p []byte) (n int, err error) {
	if len(p) == 0 {
		return 0, r.readErr(false)
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.readErr(true); err != nil {
		return 0, err
	}

	return r.peek(p)
}

func (r *RingBuffer) peek(p []byte) (n int, err error) {
	n = r.copyFromBuffer(p)
	if n == 0 {
		return 0, ErrIsEmpty
	}
	return n, r.readErr(true)
}

// PeekAt reads up to len(p) bytes into p, starting off bytes past the read
// pointer, without moving it.
//
// The offset is for a consumer that has to run ahead of what it can release.
// Where bytes stay buffered until something confirms them, the read pointer is
// wherever confirmation has reached — not where reading should resume — and the
// two can be far apart. Peek always starts at the read pointer, so such a
// consumer would otherwise have to ask for everything from there and discard
// the part it already has, copying the skipped prefix on every call.
//
// An offset at or past the end of the buffered data returns 0 and no error: it
// means the consumer has taken everything there is, which is an ordinary thing
// for it to ask. That is distinct from an empty buffer, which returns
// ErrIsEmpty exactly as Peek does.
func (r *RingBuffer) PeekAt(off int, p []byte) (n int, err error) {
	if len(p) == 0 || off < 0 {
		return 0, r.readErr(false)
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.readErr(true); err != nil {
		return 0, err
	}

	held := r.length()
	if held == 0 {
		// Nothing buffered at all, which is what Peek reports here too.
		return 0, ErrIsEmpty
	}
	if off >= held {
		// Buffered, but the consumer has already taken all of it. Not the same
		// condition as an empty buffer, and not an error: it is what a consumer
		// that has caught up sees every time it asks.
		return 0, nil
	}

	n = min(held-off, len(p))

	start := r.r + off
	if start >= r.size {
		start -= r.size
	}
	if start+n <= r.size {
		copy(p, r.buf[start:start+n])
	} else {
		c1 := r.size - start
		copy(p, r.buf[start:r.size])
		copy(p[c1:], r.buf[0:n-c1])
	}
	return n, r.readErr(true)
}

// length is Length without the lock, for callers that already hold it.
func (r *RingBuffer) length() int {
	if r.w == r.r {
		if r.isFull {
			return r.size
		}
		return 0
	}
	if r.w > r.r {
		return r.w - r.r
	}
	return r.size - r.r + r.w
}
