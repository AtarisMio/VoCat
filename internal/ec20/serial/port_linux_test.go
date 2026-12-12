package serial

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

var _ io.ReadWriteCloser = (*Port)(nil)

// Open only accepts physical ttyUSB paths. The PTY exercises the same Linux
// code under that path check, without opening or probing any real device.
func pseudoTTY(t *testing.T) (*os.File, string) {
	t.Helper()
	fd, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	master := os.NewFile(uintptr(fd), "ptmx")
	t.Cleanup(func() { master.Close() })
	if err = unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	index, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	return master, fmt.Sprintf("/dev/pts/%d", index)
}

func openSlave(t *testing.T, path string) *Port {
	t.Helper()
	p, err := openTTY(path, unix.B115200)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := p.Close(); err != nil {
			t.Error(err)
		}
	})
	return p
}

func TestDeviceValidation(t *testing.T) {
	for path, want := range map[string]bool{
		"/dev/ttyUSB0": true, "/dev/ttyUSB120": true, "/dev/ttyUSB": false,
		"/dev/ttyUSB-1": false, "/dev/ttyUSB1/../null": false,
		"/dev/ttyUSB+0": false, "/dev/tty": false, "ttyUSB0": false,
	} {
		if usbPath(path) != want {
			t.Errorf("unexpected path check for %q", path)
		}
	}
	if _, err := Open("/dev/null", 115200); !errors.Is(err, unix.ENODEV) {
		t.Fatalf("non-ttyUSB: %v", err)
	}
	if _, err := Open("/dev/null", 0); !errors.Is(err, unix.EINVAL) {
		t.Fatalf("invalid baud: %v", err)
	}
}

func TestReadWriteAndFlush(t *testing.T) {
	master, path := pseudoTTY(t)
	p := openSlave(t, path)
	cfg, err := unix.IoctlGetTermios(p.fd, unix.TCGETS)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Cflag&unix.CBAUD != unix.B115200 || cfg.Cflag&(unix.HUPCL|unix.CRTSCTS) != 0 || cfg.Lflag&(unix.ECHO|unix.ICANON) != 0 {
		t.Fatalf("unexpected termios: %+v", cfg)
	}
	if err := p.SetReadTimeout(100 * time.Millisecond); err != nil {
		t.Fatal(err)
	}
	raw := []byte{0, '\r', '\n', 3, 17, 19, 26, 27, 128, 255}
	if _, err := master.Write(raw); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, len(raw))
	if n, err := p.Read(buf); err != nil || n != len(raw) || !bytes.Equal(buf, raw) {
		t.Fatalf("read n=%d err=%v data=%x", n, err, buf)
	}
	if n, err := p.Write(raw); err != nil || n != len(raw) {
		t.Fatalf("write n=%d err=%v", n, err)
	}
	if err := p.Drain(); err != nil {
		t.Fatal(err)
	}
	if err := master.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(master, buf); err != nil || !bytes.Equal(buf, raw) {
		t.Fatalf("master read err=%v data=%x", err, buf)
	}
	if _, err := master.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := p.wait(unix.POLLIN, time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := p.ResetInputBuffer(); err != nil {
		t.Fatal(err)
	}
	if err := p.SetReadTimeout(-time.Second); !errors.Is(err, unix.EINVAL) {
		t.Fatalf("invalid timeout: %v", err)
	}
	for _, timeout := range []time.Duration{0, 25 * time.Millisecond} {
		if err := p.SetReadTimeout(timeout); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		n, err := p.Read(buf)
		d := time.Since(start)
		if n != 0 || err != nil || d < timeout || d > 500*time.Millisecond {
			t.Fatalf("timeout %v: read n=%d err=%v after %v", timeout, n, err, d)
		}
	}
}

func TestBusyAndReopen(t *testing.T) {
	_, path := pseudoTTY(t)
	// Simulate an existing probe that neither holds flock nor uses TIOCEXCL.
	probe, err := unix.Open(path, unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if probe >= 0 {
			unix.Close(probe)
		}
	}()
	before, err := unix.IoctlGetTermios(probe, unix.TCGETS)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := openTTY(path, unix.B115200); !errors.Is(err, unix.EBUSY) {
		t.Fatalf("existing user: %v", err)
	}
	after, err := unix.IoctlGetTermios(probe, unix.TCGETS)
	if err != nil || *after != *before {
		t.Fatalf("busy tty changed: %v", err)
	}
	unix.Close(probe)
	probe = -1
	p := openSlave(t, path)
	if _, err := openTTY(path, unix.B9600); !errors.Is(err, unix.EBUSY) {
		t.Fatalf("double open: %v", err)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	openSlave(t, path)
}

func TestConcurrentClose(t *testing.T) {
	_, path := pseudoTTY(t)
	p := openSlave(t, path)
	results := make(chan error, 4)
	go func() {
		_, err := p.Read(make([]byte, 1))
		results <- err
	}()
	go func() {
		_, err := p.Write(make([]byte, 1024*1024))
		results <- err
	}()
	select {
	case err := <-results:
		t.Fatalf("I/O finished before close: %v", err)
	case <-time.After(25 * time.Millisecond):
	}
	for range 2 {
		go func() { results <- p.Close() }()
	}
	var interrupted int
	for range 4 {
		select {
		case err := <-results:
			switch {
			case errors.Is(err, os.ErrClosed):
				interrupted++
			case err != nil:
				t.Fatal(err)
			}
		case <-time.After(time.Second):
			t.Fatal("close did not wake I/O")
		}
	}
	if interrupted != 2 {
		t.Fatalf("expected two interrupted operations, got %d", interrupted)
	}
	if err := p.Drain(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("drain after close: %v", err)
	}
	if err := p.ResetInputBuffer(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("flush after close: %v", err)
	}
}

func TestHangup(t *testing.T) {
	master, path := pseudoTTY(t)
	p := openSlave(t, path)
	if err := p.SetReadTimeout(time.Second); err != nil {
		t.Fatal(err)
	}
	if err := master.Close(); err != nil {
		t.Fatal(err)
	}
	if n, err := p.Read(make([]byte, 32)); n != 0 || !errors.Is(err, unix.EIO) {
		t.Fatalf("hangup read n=%d err=%v", n, err)
	}
	if n, err := p.Write([]byte{1}); n != 0 || !errors.Is(err, unix.EIO) {
		t.Fatalf("hangup write n=%d err=%v", n, err)
	}
}

func TestBlockedWriteTimeout(t *testing.T) {
	if testing.Short() {
		t.Skip("checks the full write deadline")
	}
	_, path := pseudoTTY(t)
	p := openSlave(t, path)
	start := time.Now()
	n, err := p.Write(make([]byte, 1024*1024))
	d := time.Since(start)
	if n <= 0 || !errors.Is(err, os.ErrDeadlineExceeded) || d < writeTimeout || d > writeTimeout+time.Second {
		t.Fatalf("blocked write n=%d err=%v after %v", n, err, d)
	}
}
