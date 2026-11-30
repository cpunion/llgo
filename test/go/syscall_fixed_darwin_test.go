package gotest

import (
	"syscall"
	"testing"
)

func TestDarwinFixedSyscallReadWrite(t *testing.T) {
	var pipe [2]int
	if err := syscall.Pipe(pipe[:]); err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(pipe[0])
	defer syscall.Close(pipe[1])
	if err := syscall.SetNonblock(pipe[0], true); err != nil {
		t.Fatal(err)
	}
	var buf [3]byte
	if n, err := syscall.Read(-1, buf[:]); n != -1 || err != syscall.EBADF {
		t.Fatalf("Read invalid descriptor = %d, %v", n, err)
	}
	if n, err := syscall.Read(pipe[0], buf[:]); n != -1 || err != syscall.EAGAIN {
		t.Fatalf("Read empty pipe = %d, %v", n, err)
	}
	if n, err := syscall.Write(pipe[1], []byte("ab")); n != 2 || err != nil {
		t.Fatalf("Write = %d, %v", n, err)
	}
	if n, err := syscall.Read(pipe[0], nil); n != 0 || err != nil {
		t.Fatalf("Read zero bytes = %d, %v", n, err)
	}
	if n, err := syscall.Read(pipe[0], buf[:]); n != 2 || err != nil || string(buf[:2]) != "ab" {
		t.Fatalf("Read = %d, %v, %q", n, err, buf)
	}
}
