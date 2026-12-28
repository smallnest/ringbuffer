package ringbuffer

import (
	"bytes"
	"errors"
	"io"
	"testing"
	"time"
)

// TestReadFromGrowWhileSourceBlocked grows the buffer while ReadFrom is inside
// rd.Read. The bytes of that read land in the old buffer and must still come out
// in order.
func TestReadFromGrowWhileSourceBlocked(t *testing.T) {
	errSource := errors.New("source failed")

	for _, tc := range []struct {
		name  string
		grows int
		err   error // returned by the source together with the bytes
	}{
		{"no grow", 0, io.EOF},
		{"grow", 1, io.EOF},
		{"grow twice", 2, io.EOF},
		{"grow, then a read error", 1, errSource},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rb := New(8).SetBlocking(true)
			// Leave "ef" in the middle of the buffer, so that Grow has to move it.
			if _, err := rb.Write([]byte("abcdef")); err != nil {
				t.Fatalf("Write: %v", err)
			}
			if _, err := rb.Read(make([]byte, 4)); err != nil {
				t.Fatalf("Read: %v", err)
			}

			n, err := rb.ReadFrom(readerFunc(func(p []byte) (int, error) {
				// No lock is held here, so this is the same as another goroutine
				// calling Grow while the source is idle.
				for range tc.grows {
					rb.Grow(3)
				}
				return copy(p, "gh"), tc.err
			}))

			wantErr := tc.err
			if wantErr == io.EOF {
				wantErr = nil
			}
			if n != 2 || err != wantErr {
				t.Errorf("ReadFrom = %d, %v, want 2, %v", n, err, wantErr)
			}
			if got := string(rb.Bytes(nil)); got != "efgh" {
				t.Errorf("Bytes = %q, want %q", got, "efgh")
			}
		})
	}
}

// TestReadFromConcurrentWithGrow streams data through the buffer while another
// goroutine keeps growing it.
func TestReadFromConcurrentWithGrow(t *testing.T) {
	payload := make([]byte, 64<<10)
	for i := range payload {
		payload[i] = byte(i % 251)
	}

	rb := New(16).SetBlocking(true)
	go func() {
		rb.ReadFrom(bytes.NewReader(payload))
		rb.CloseWriter()
	}()

	stop := make(chan struct{})
	grown := make(chan struct{})
	go func() {
		defer close(grown)
		for range 200 {
			select {
			case <-stop:
				return
			case <-time.After(10 * time.Microsecond):
				rb.Grow(1)
			}
		}
	}()

	got, err := io.ReadAll(rb)
	close(stop)
	<-grown
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("read %d bytes that differ from the %d bytes sent", len(got), len(payload))
	}
}

// TestCapacityConcurrentWithGrow needs -race to fail: Grow changes the size that
// Capacity returns.
func TestCapacityConcurrentWithGrow(t *testing.T) {
	rb := New(1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 100 {
			rb.Grow(1)
		}
	}()
	for range 100 {
		_ = rb.Capacity()
	}
	<-done
	if got := rb.Capacity(); got != 101 {
		t.Fatalf("Capacity = %d, want 101", got)
	}
}
