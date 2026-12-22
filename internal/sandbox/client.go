package sandbox

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// ErrNotRunning means nothing answers on the profile's control socket.
var ErrNotRunning = errors.New("not running")

func dial(control string) (*net.UnixConn, error) {
	c, err := net.DialUnix("unixpacket", nil, &net.UnixAddr{Name: control, Net: "unixpacket"})
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) {
			return nil, ErrNotRunning
		}
		return nil, err
	}
	return c, nil
}

// Ping reports whether the namespace behind a control socket is up.
func Ping(control string) error {
	c, err := dial(control)
	if err != nil {
		return err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	if err := send(c, request{Op: "ping"}); err != nil {
		return err
	}
	var r reply
	fs, err := recv(c, &r)
	closeAll(fs)
	return err
}

// Exec runs argv inside the namespace and returns its exit code (128+N
// for death by signal N). When stdin and stdout are a terminal the command
// gets a fresh pseudo-terminal of its own, relayed to ours, so job control,
// Ctrl-C and window resizing work.
func Exec(control string, argv, env []string, dir string) (int, error) {
	c, err := dial(control)
	if err != nil {
		return 0, err
	}
	defer c.Close()

	tty := isTerminal(0) && isTerminal(1)
	req := request{Op: "exec", Argv: argv, Env: env, Dir: dir, TTY: tty}
	var master *os.File
	if tty {
		m, slave, err := openPTY()
		if err != nil {
			return 0, err
		}
		master = m
		defer master.Close()
		if ws, err := unix.IoctlGetWinsize(0, unix.TIOCGWINSZ); err == nil {
			_ = unix.IoctlSetWinsize(int(master.Fd()), unix.TIOCSWINSZ, ws)
		}
		fd := int(slave.Fd())
		err = send(c, req, fd, fd, fd)
		slave.Close()
		if err != nil {
			return 0, err
		}
	} else if err := send(c, req, 0, 1, 2); err != nil {
		return 0, err
	}

	var r reply
	fs, err := recv(c, &r)
	closeAll(fs)
	if err != nil {
		return 0, err
	}
	if r.Error != "" {
		return 0, errors.New(r.Error)
	}

	sigs := make(chan os.Signal, 8)
	forward := []os.Signal{syscall.SIGTERM, syscall.SIGHUP}
	if !tty {
		// With a terminal these arrive as keystrokes through the pty.
		forward = append(forward, syscall.SIGINT, syscall.SIGQUIT)
	}
	signal.Notify(sigs, forward...)
	defer signal.Stop(sigs)

	output := make(chan struct{})
	if tty {
		restore, err := makeRaw(0)
		if err == nil {
			defer restore()
		}
		winch := make(chan os.Signal, 1)
		signal.Notify(winch, syscall.SIGWINCH)
		defer signal.Stop(winch)
		go func() {
			for range winch {
				if ws, err := unix.IoctlGetWinsize(0, unix.TIOCGWINSZ); err == nil {
					_ = unix.IoctlSetWinsize(int(master.Fd()), unix.TIOCSWINSZ, ws)
				}
			}
		}()
		go func() { _, _ = io.Copy(master, os.Stdin) }()
		go func() {
			_, _ = io.Copy(os.Stdout, master) // ends with EIO once the command's side closes
			close(output)
		}()
	} else {
		close(output)
	}

	go func() {
		for s := range sigs {
			_ = send(c, clientMsg{Signal: int(s.(syscall.Signal))})
		}
	}()

	r = reply{}
	fs, err = recv(c, &r)
	closeAll(fs)
	if err != nil {
		return 0, fmt.Errorf("lost the namespace while the command ran: %w", err)
	}
	select {
	case <-output:
	case <-time.After(500 * time.Millisecond): // a background job still holds the terminal
	}
	switch {
	case r.Error != "":
		return 0, errors.New(r.Error)
	case r.Signal != 0:
		return 128 + r.Signal, nil
	case r.Exit != nil:
		return *r.Exit, nil
	}
	return 0, errors.New("no exit status from the namespace")
}

// Relay asks the namespace to relay connections from these host-side
// listening sockets to the same ports on its loopback, until the returned
// function is called.
func Relay(control string, listeners []*os.File) (func(), error) {
	c, err := dial(control)
	if err != nil {
		return nil, err
	}
	fds := make([]int, len(listeners))
	for i, f := range listeners {
		fds[i] = int(f.Fd())
	}
	if err := send(c, request{Op: "relay"}, fds...); err != nil {
		c.Close()
		return nil, err
	}
	var r reply
	fs, err := recv(c, &r)
	closeAll(fs)
	if err != nil {
		c.Close()
		return nil, err
	}
	if r.Error != "" {
		c.Close()
		return nil, errors.New(r.Error)
	}
	return func() { c.Close() }, nil
}

func isTerminal(fd int) bool {
	_, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	return err == nil
}

func openPTY() (master, slave *os.File, err error) {
	m, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("open pty: %w", err)
	}
	if err := unix.IoctlSetPointerInt(m, unix.TIOCSPTLCK, 0); err != nil {
		unix.Close(m)
		return nil, nil, fmt.Errorf("unlock pty: %w", err)
	}
	// TIOCGPTPEER opens the peer by fd, immune to /dev/pts races.
	r, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(m), unix.TIOCGPTPEER, uintptr(unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC))
	if errno != 0 {
		unix.Close(m)
		return nil, nil, fmt.Errorf("open pty peer: %w", errno)
	}
	s := int(r)
	return os.NewFile(uintptr(m), "/dev/ptmx"), os.NewFile(uintptr(s), "pty"), nil
}

// makeRaw puts a terminal in raw mode (cfmakeraw) and returns a function
// that restores it.
func makeRaw(fd int) (func(), error) {
	old, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	if err != nil {
		return nil, err
	}
	t := *old
	t.Iflag &^= unix.IGNBRK | unix.BRKINT | unix.PARMRK | unix.ISTRIP | unix.INLCR | unix.IGNCR | unix.ICRNL | unix.IXON
	t.Oflag &^= unix.OPOST
	t.Lflag &^= unix.ECHO | unix.ECHONL | unix.ICANON | unix.ISIG | unix.IEXTEN
	t.Cflag &^= unix.CSIZE | unix.PARENB
	t.Cflag |= unix.CS8
	t.Cc[unix.VMIN] = 1
	t.Cc[unix.VTIME] = 0
	if err := unix.IoctlSetTermios(fd, unix.TCSETS, &t); err != nil {
		return nil, err
	}
	return func() { _ = unix.IoctlSetTermios(fd, unix.TCSETS, old) }, nil
}
