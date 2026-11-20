package ptyhost

import "sync"

const defaultRingBufferBytes = 512 * 1024

// ringBuffer stores the most recent max bytes written to it in chronological order.
type ringBuffer struct {
	mu   sync.Mutex
	buf  []byte
	max  int
	head int
	full bool
}

func newRingBuffer(maxBytes int) *ringBuffer {
	if maxBytes <= 0 {
		maxBytes = defaultRingBufferBytes
	}
	return &ringBuffer{
		buf: make([]byte, maxBytes),
		max: maxBytes,
	}
}

func (r *ringBuffer) Write(p []byte) {
	if len(p) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	if len(p) >= r.max {
		copy(r.buf, p[len(p)-r.max:])
		r.head = 0
		r.full = true
		return
	}

	first := min(len(p), r.max-r.head)
	copy(r.buf[r.head:r.head+first], p[:first])
	rest := len(p) - first
	if rest > 0 {
		copy(r.buf[0:rest], p[first:])
	}
	next := r.head + len(p)
	if next >= r.max {
		r.full = true
		next -= r.max
	}
	r.head = next
}

// Bytes returns a newly allocated chronological copy of buffered bytes.
func (r *ringBuffer) Bytes() []byte {
	r.mu.Lock()
	defer r.mu.Unlock()

	if !r.full {
		if r.head == 0 {
			return nil
		}
		out := make([]byte, r.head)
		copy(out, r.buf[:r.head])
		return out
	}

	out := make([]byte, r.max)
	tailLen := r.max - r.head
	copy(out[:tailLen], r.buf[r.head:])
	copy(out[tailLen:], r.buf[:r.head])
	return out
}

func (r *ringBuffer) Reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.head = 0
	r.full = false
}
