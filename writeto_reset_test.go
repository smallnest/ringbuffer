package ringbuffer

import (
	"slices"
	"testing"
)

// writerFunc adapts a function to io.Writer.
type writerFunc func(p []byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// TestWriteToResetWhileDestinationBlocked resets the buffer while WriteTo is
// inside w.Write. After that only data written after the Reset may come out.
func TestWriteToResetWhileDestinationBlocked(t *testing.T) {
	for _, tc := range []struct {
		name string
		next string // written right after the Reset
		want []string
	}{
		{"no new data", "", []string{"abcdef"}},
		{"new data shorter than the write in flight", "xyz", []string{"abcdef", "xyz"}},
		{"new data longer than the write in flight", "1234567", []string{"abcdef", "1234567"}},
		{"new data fills the buffer", "12345678", []string{"abcdef", "12345678"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rb := New(8).SetBlocking(true)
			if _, err := rb.WriteString("abcdef"); err != nil {
				t.Fatalf("WriteString: %v", err)
			}

			var got []string
			n, err := rb.WriteTo(writerFunc(func(p []byte) (int, error) {
				if len(got) == 0 {
					// No lock is held here, so this is the same as another
					// goroutine calling Reset while the destination is slow.
					rb.Reset()
					if _, err := rb.WriteString(tc.next); err != nil {
						t.Errorf("WriteString after Reset: %v", err)
					}
					rb.CloseWriter()
				}
				// Look at p only now: it must still hold the old bytes.
				got = append(got, string(p))
				return len(p), nil
			}))

			if want := int64(len("abcdef") + len(tc.next)); n != want || err != nil {
				t.Errorf("WriteTo = %d, %v, want %d, nil", n, err, want)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("destination got %q, want %q", got, tc.want)
			}
		})
	}
}

// TestResetReplacesBufferOnlyDuringWriteTo checks that Reset allocates a new
// buffer only while WriteTo is still using the current one.
func TestResetReplacesBufferOnlyDuringWriteTo(t *testing.T) {
	rb := New(8).SetBlocking(true)
	if _, err := rb.WriteString("abcdef"); err != nil {
		t.Fatalf("WriteString: %v", err)
	}
	first := &rb.buf[0]

	var second *byte
	if _, err := rb.WriteTo(writerFunc(func(p []byte) (int, error) {
		rb.Reset()
		second = &rb.buf[0]
		rb.Reset()
		if &rb.buf[0] != second {
			t.Error("second Reset replaced a buffer that WriteTo does not use")
		}
		rb.CloseWriter()
		return len(p), nil
	})); err != nil {
		t.Fatalf("WriteTo: %v", err)
	}
	if second == first {
		t.Error("Reset kept the buffer that WriteTo is sending from")
	}

	// A WriteTo that has returned does not use the buffer any more.
	rb.Reset()
	if _, err := rb.WriteString("gh"); err != nil {
		t.Fatalf("WriteString: %v", err)
	}
	rb.CloseWriter()
	if _, err := rb.WriteTo(writerFunc(func(p []byte) (int, error) {
		return len(p), nil
	})); err != nil {
		t.Fatalf("WriteTo: %v", err)
	}
	rb.Reset()
	if &rb.buf[0] != second {
		t.Error("Reset replaced the buffer after WriteTo returned")
	}
}
