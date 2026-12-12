package serial

import (
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

const writeTimeout = 3 * time.Second

// Port allows simultaneous reads and writes. Close interrupts both and waits
// until their last syscall has finished before releasing the descriptor.
type Port struct {
	fd       int
	wake     [2]int
	life     sync.RWMutex
	writer   sync.Mutex
	timeout  atomic.Int64
	open     atomic.Bool
	once     sync.Once
	closeErr error
}

func (p *Port) Close() error {
	p.once.Do(func() {
		if !p.open.Swap(false) {
			return
		}
		// Persistent POLLHUP wakes every waiter, even one just entering poll.
		err := unix.Close(p.wake[1])
		p.life.Lock()
		defer p.life.Unlock()
		p.closeErr = errors.Join(err, unix.Close(p.wake[0]), unix.Close(p.fd))
	})
	return p.closeErr
}

// SetReadTimeout applies to subsequent Read calls. Zero polls immediately.
func (p *Port) SetReadTimeout(d time.Duration) error {
	if !p.open.Load() {
		return os.ErrClosed
	}
	if d < 0 && d != NoTimeout {
		return unix.EINVAL
	}
	p.timeout.Store(int64(d))
	return nil
}

// wait is called with a life read lock. A zero events mask is a cancellable
// sleep used by Drain. Recalculate deadlines after signals and spurious wakes.
func (p *Port) wait(events int16, deadline time.Time) error {
	fds := [2]unix.PollFd{{Fd: int32(p.fd), Events: events}, {Fd: int32(p.wake[0]), Events: unix.POLLIN}}
	for {
		if !p.open.Load() {
			return os.ErrClosed
		}
		ms := -1
		if !deadline.IsZero() {
			left := min(max(time.Until(deadline), 0), 24*time.Hour)
			ms = int((left + time.Millisecond - 1) / time.Millisecond)
		}
		n, err := unix.Poll(fds[:], ms)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return err
		}
		if fds[1].Revents != 0 || !p.open.Load() {
			return os.ErrClosed
		}
		if fds[0].Revents&(unix.POLLERR|unix.POLLHUP|unix.POLLNVAL) != 0 {
			return unix.EIO
		}
		if n > 0 && fds[0].Revents&events != 0 {
			return nil
		}
		if !deadline.IsZero() && !time.Now().Before(deadline) {
			return os.ErrDeadlineExceeded
		}
	}
}

func (p *Port) Read(b []byte) (int, error) {
	p.life.RLock()
	defer p.life.RUnlock()
	if !p.open.Load() {
		return 0, os.ErrClosed
	}
	if len(b) == 0 {
		return 0, nil
	}
	var deadline time.Time
	if d := time.Duration(p.timeout.Load()); d != NoTimeout {
		deadline = time.Now().Add(d)
	}
	for {
		if err := p.wait(unix.POLLIN, deadline); err != nil {
			if err == os.ErrDeadlineExceeded {
				return 0, nil
			}
			return 0, err
		}
		n, err := unix.Read(p.fd, b)
		if err == unix.EAGAIN || err == unix.EINTR {
			if !deadline.IsZero() && !time.Now().Before(deadline) {
				return 0, nil
			}
			continue
		}
		if n == 0 && err == nil {
			return 0, unix.EIO // a disconnected tty may stay readable forever
		}
		return max(n, 0), err
	}
}

func (p *Port) Write(b []byte) (int, error) {
	p.writer.Lock()
	defer p.writer.Unlock()
	p.life.RLock()
	defer p.life.RUnlock()
	if !p.open.Load() {
		return 0, os.ErrClosed
	}
	deadline := time.Now().Add(writeTimeout)
	written := 0
	for written < len(b) {
		if !time.Now().Before(deadline) {
			return written, os.ErrDeadlineExceeded
		}
		if err := p.wait(unix.POLLOUT, deadline); err != nil {
			return written, err
		}
		n, err := unix.Write(p.fd, b[written:])
		written += max(n, 0)
		if err == unix.EAGAIN || err == unix.EINTR {
			continue
		}
		if err != nil {
			return written, err
		}
		if n == 0 {
			return written, unix.EIO
		}
	}
	return written, nil
}

// Drain waits for the tty output queue to empty. A blocking tcdrain could
// prevent shutdown indefinitely if a USB adapter stops accepting bytes.
func (p *Port) Drain() error {
	p.writer.Lock()
	defer p.writer.Unlock()
	p.life.RLock()
	defer p.life.RUnlock()
	deadline := time.Now().Add(writeTimeout)
	for p.open.Load() {
		queued, err := unix.IoctlGetInt(p.fd, unix.TIOCOUTQ)
		if err != nil || queued == 0 {
			return err
		}
		if !time.Now().Before(deadline) {
			return os.ErrDeadlineExceeded
		}
		if err = p.wait(0, time.Now().Add(5*time.Millisecond)); err != os.ErrDeadlineExceeded {
			return err
		}
	}
	return os.ErrClosed
}

func (p *Port) ResetInputBuffer() error {
	p.life.RLock()
	defer p.life.RUnlock()
	if !p.open.Load() {
		return os.ErrClosed
	}
	return unix.IoctlSetInt(p.fd, unix.TCFLSH, unix.TCIFLUSH)
}
