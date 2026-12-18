package tailbuf

import (
	"sync"
	"testing"
)

func TestBufferKeepsLastBytes(t *testing.T) {
	b := New(4)
	_, _ = b.Write([]byte("abc"))
	_, _ = b.Write([]byte("defg"))
	if got := b.String(); got != "defg" {
		t.Fatalf("String() = %q, want %q", got, "defg")
	}
	if !b.Wrapped() {
		t.Fatal("Wrapped() = false after dropping bytes")
	}
}

func TestBufferUnderLimitIsNotWrapped(t *testing.T) {
	b := New(8)
	_, _ = b.Write([]byte("abc"))
	if got := b.String(); got != "abc" {
		t.Fatalf("String() = %q, want %q", got, "abc")
	}
	if b.Wrapped() {
		t.Fatal("Wrapped() = true with nothing dropped")
	}
}

func TestBufferPartialOverflowKeepsLimit(t *testing.T) {
	b := New(5)
	_, _ = b.Write([]byte("abc"))
	_, _ = b.Write([]byte("de"))
	if b.Wrapped() {
		t.Fatal("Wrapped() = true at exactly the limit")
	}
	_, _ = b.Write([]byte("f"))
	if got := b.String(); got != "bcdef" {
		t.Fatalf("String() = %q, want %q", got, "bcdef")
	}
	if !b.Wrapped() {
		t.Fatal("Wrapped() = false after dropping bytes")
	}
}

func TestBufferZeroLimitDiscards(t *testing.T) {
	b := New(0)
	n, err := b.Write([]byte("abc"))
	if n != 3 || err != nil {
		t.Fatalf("Write = %d, %v; want 3, nil", n, err)
	}
	if got := b.String(); got != "" {
		t.Fatalf("String() = %q, want empty", got)
	}
}

func TestBufferConcurrentWrites(t *testing.T) {
	b := New(64)
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			for range 100 {
				_, _ = b.Write([]byte("1234567"))
			}
		})
	}
	wg.Wait()
	if got := len(b.String()); got != 64 {
		t.Fatalf("len(String()) = %d, want 64", got)
	}
}

func TestBufferManySmallWritesKeepLastLimitBytes(t *testing.T) {
	const limit = 10
	b := New(limit)
	var all []byte
	for i := range 50 {
		chunk := []byte{byte('a' + i%26), byte('A' + i%26), byte('0' + i%10)}[:1+i%3]
		all = append(all, chunk...)
		_, _ = b.Write(chunk)
	}
	if got, want := b.String(), string(all[len(all)-limit:]); got != want {
		t.Fatalf("String() = %q, want %q", got, want)
	}
	if !b.Wrapped() {
		t.Fatal("Wrapped() = false after dropping bytes")
	}
}

func TestBufferOversizedSingleWriteKeepsTail(t *testing.T) {
	b := New(5)
	n, err := b.Write([]byte("hello world"))
	if n != 11 || err != nil {
		t.Fatalf("Write = %d, %v; want 11, nil", n, err)
	}
	if got := b.String(); got != "world" {
		t.Fatalf("String() = %q, want %q", got, "world")
	}
	if !b.Wrapped() {
		t.Fatal("Wrapped() = false after an oversized write")
	}
}
