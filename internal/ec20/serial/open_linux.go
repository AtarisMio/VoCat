package serial

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

var baudRates = map[int]uint32{
	1200: unix.B1200, 1800: unix.B1800, 2400: unix.B2400, 4800: unix.B4800,
	9600: unix.B9600, 19200: unix.B19200, 38400: unix.B38400, 57600: unix.B57600,
	115200: unix.B115200, 230400: unix.B230400, 460800: unix.B460800, 500000: unix.B500000,
	576000: unix.B576000, 921600: unix.B921600, 1000000: unix.B1000000, 1152000: unix.B1152000,
	1500000: unix.B1500000, 2000000: unix.B2000000, 2500000: unix.B2500000,
	3000000: unix.B3000000, 3500000: unix.B3500000, 4000000: unix.B4000000,
}

// Open accepts ttyUSB devices, including stable symlinks to them. A disconnected
// Port is never silently rebound to a possibly different modem at the same path.
func Open(path string, baud int) (*Port, error) {
	speed, ok := baudRates[baud]
	if !ok {
		return nil, fmt.Errorf("unsupported serial baud rate %d: %w", baud, unix.EINVAL)
	}
	if !filepath.IsAbs(path) {
		return nil, unix.EINVAL
	}
	target, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, err
	}
	if !usbPath(target) {
		return nil, fmt.Errorf("expected /dev/ttyUSB device: %w", unix.ENODEV)
	}
	p, err := openTTY(target, speed)
	if err != nil {
		return nil, &os.PathError{Op: "open serial", Path: path, Err: err}
	}
	return p, nil
}

func usbPath(path string) bool {
	index, ok := strings.CutPrefix(path, "/dev/ttyUSB")
	if !ok || index == "" {
		return false
	}
	_, err := strconv.ParseUint(index, 10, 32)
	return err == nil
}

// The advisory lock prevents concurrent opens by cooperating programs. Check
// visible non-cooperating holders before modifying any shared terminal state.
// TIOCEXCL alone cannot detect prior owners and TIOCNXCL can undo their locks.
func checkHolders(device uint64, ourFD int) error {
	self, skip := os.Getpid(), strconv.Itoa(ourFD)
	procs, err := os.ReadDir("/proc")
	if err != nil {
		return err
	}
	for _, proc := range procs {
		pid, err := strconv.Atoi(proc.Name())
		if err != nil {
			continue
		}
		dir := "/proc/" + proc.Name() + "/fd"
		fds, err := os.ReadDir(dir)
		if err != nil {
			if os.IsNotExist(err) || os.IsPermission(err) {
				continue // exited or invisible in this process's security context
			}
			return err
		}
		for _, fd := range fds {
			if pid == self && fd.Name() == skip {
				continue
			}
			var st unix.Stat_t
			if unix.Stat(dir+"/"+fd.Name(), &st) == nil && st.Mode&unix.S_IFMT == unix.S_IFCHR && uint64(st.Rdev) == device {
				return unix.EBUSY
			}
		}
	}
	return nil
}

func openTTY(path string, speed uint32) (*Port, error) {
	var before unix.Stat_t
	if err := unix.Lstat(path, &before); err != nil {
		return nil, err
	}
	if before.Mode&unix.S_IFMT != unix.S_IFCHR {
		return nil, unix.ENODEV
	}
	// Even opening an in-use USB serial device can change modem lines.
	// Check before open and again after obtaining the advisory lock.
	if err := checkHolders(uint64(before.Rdev), -1); err != nil {
		return nil, err
	}
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_NOCTTY|unix.O_NONBLOCK|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	success := false
	defer func() {
		if !success {
			unix.Close(fd)
		}
	}()
	if err = unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, unix.EBUSY
		}
		return nil, err
	}
	var st unix.Stat_t
	if err = unix.Fstat(fd, &st); err != nil {
		return nil, err
	}
	if st.Dev != before.Dev || st.Ino != before.Ino || st.Rdev != before.Rdev {
		return nil, unix.ENODEV
	}
	// A privileged service may succeed in opening an exclusive tty.
	// Respect any existing exclusive claim without toggling it.
	if exclusive, e := unix.IoctlGetInt(fd, unix.TIOCGEXCL); e == nil && exclusive != 0 {
		return nil, unix.EBUSY
	}
	if err = checkHolders(uint64(st.Rdev), fd); err != nil {
		return nil, err
	}
	previous, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	if err != nil {
		return nil, err
	}
	p := &Port{fd: fd}
	if err = unix.Pipe2(p.wake[:], unix.O_NONBLOCK|unix.O_CLOEXEC); err != nil {
		return nil, err
	}
	// Raw 8N1, local mode, no flow control or hangup on close. Keep DTR
	// asserted without pulsing the line or changing any other modem bits.
	term := unix.Termios{Cflag: speed | unix.CS8 | unix.CLOCAL | unix.CREAD}
	term.Cc[unix.VMIN] = 1
	if err = unix.IoctlSetTermios(fd, unix.TCSETS, &term); err == nil {
		err = unix.IoctlSetPointerInt(fd, unix.TIOCMBIS, unix.TIOCM_DTR)
		if err == unix.ENOTTY || err == unix.EOPNOTSUPP {
			err = nil // PTYs and simple USB serial drivers have no modem bits.
		} else if err != nil {
			err = errors.Join(err, unix.IoctlSetTermios(fd, unix.TCSETS, previous))
		}
	}
	if err != nil {
		unix.Close(p.wake[0])
		unix.Close(p.wake[1])
		return nil, err
	}
	p.timeout.Store(int64(NoTimeout))
	p.open.Store(true)
	success = true
	return p, nil
}
