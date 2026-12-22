package sandbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// The control socket is SOCK_SEQPACKET, so every JSON message is one
// packet, and file descriptors ride along with the first one.
//
//	client → server  request (+ fds)
//	server → client  reply {pid} or {error}
//	client → server  {signal}...            (exec only)
//	server → client  reply {exit} / {signal} (exec only)
//
// Ops:
//
//	ping   is the namespace up?
//	exec   run argv with the passed stdin/stdout/stderr (3 fds) as the user,
//	       in its own session; with tty, fd 0 becomes its controlling terminal
//	relay  accept on the passed listening sockets (opened on the host) and
//	       connect each to the same port on the namespace's loopback, until
//	       the client hangs up (used for NetBird's SSO callback)

type request struct {
	Op   string   `json:"op"`
	Argv []string `json:"argv,omitempty"`
	Env  []string `json:"env,omitempty"`
	Dir  string   `json:"dir,omitempty"`
	TTY  bool     `json:"tty,omitempty"`
}

type reply struct {
	Error  string `json:"error,omitempty"`
	PID    int    `json:"pid,omitempty"`
	Exit   *int   `json:"exit,omitempty"`
	Signal int    `json:"signal,omitempty"`
}

type clientMsg struct {
	Signal int `json:"signal"`
}

const maxPacket = 1 << 20

func send(c *net.UnixConn, v any, fds ...int) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	var oob []byte
	if len(fds) > 0 {
		oob = unix.UnixRights(fds...)
	}
	_, _, err = c.WriteMsgUnix(b, oob, nil)
	return err
}

// recv reads one packet into v and returns any file descriptors with it.
func recv(c *net.UnixConn, v any) ([]*os.File, error) {
	buf := make([]byte, maxPacket)
	oob := make([]byte, unix.CmsgSpace(16*4))
	n, oobn, flags, _, err := c.ReadMsgUnix(buf, oob)
	if err != nil {
		return nil, err
	}
	var files []*os.File
	if oobn > 0 {
		msgs, err := unix.ParseSocketControlMessage(oob[:oobn])
		if err != nil {
			return nil, err
		}
		for _, m := range msgs {
			fds, err := unix.ParseUnixRights(&m)
			if err != nil {
				continue
			}
			for _, fd := range fds {
				unix.CloseOnExec(fd)
				files = append(files, os.NewFile(uintptr(fd), "passed"))
			}
		}
	}
	if flags&(unix.MSG_TRUNC|unix.MSG_CTRUNC) != 0 {
		closeAll(files)
		return nil, errors.New("control message truncated")
	}
	if n == 0 {
		closeAll(files)
		return nil, io.EOF
	}
	if err := json.Unmarshal(buf[:n], v); err != nil {
		closeAll(files)
		return nil, err
	}
	return files, nil
}

func closeAll(fs []*os.File) {
	for _, f := range fs {
		f.Close()
	}
}

// server answers the control socket inside the namespace.
type server struct {
	profile  string
	self     string
	uid, gid int // the user's ids on the host
	log      *log.Logger

	mu    sync.Mutex
	procs map[int]bool // process groups started by exec
}

func (s *server) serve(ln *net.UnixListener) {
	for {
		c, err := ln.AcceptUnix()
		if err != nil {
			return
		}
		go s.handle(c)
	}
}

func (s *server) handle(c *net.UnixConn) {
	defer c.Close()
	var req request
	files, err := recv(c, &req)
	if err != nil {
		return
	}
	switch req.Op {
	case "ping":
		closeAll(files)
		_ = send(c, reply{})
	case "exec":
		s.exec(c, req, files)
	case "relay":
		s.relay(c, files)
	default:
		closeAll(files)
		_ = send(c, reply{Error: fmt.Sprintf("unknown op %q", req.Op)})
	}
}

func (s *server) exec(c *net.UnixConn, req request, files []*os.File) {
	defer closeAll(files)
	if len(files) != 3 || len(req.Argv) == 0 {
		_ = send(c, reply{Error: "exec needs a command and 3 file descriptors"})
		return
	}
	cmd := exec.Command(s.self, append([]string{"internal", "spawn", "--"}, req.Argv...)...)
	cmd.Env = append(WithoutEnv(req.Env, "BIRDMUX_PROFILE"), "BIRDMUX_PROFILE="+s.profile)
	cmd.Dir = req.Dir
	if fi, err := os.Stat(req.Dir); err != nil || !fi.IsDir() {
		cmd.Dir, _ = os.UserHomeDir()
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = files[0], files[1], files[2]
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setsid: true, Setctty: req.TTY, Ctty: 0,
		// A nested user namespace maps you back from root (here) to your own
		// uid: files show their real owners, and the command has no power
		// over this namespace's network or mounts, which belong to the
		// parent namespace.
		Cloneflags:                 syscall.CLONE_NEWUSER,
		UidMappings:                []syscall.SysProcIDMap{{ContainerID: s.uid, HostID: 0, Size: 1}},
		GidMappings:                []syscall.SysProcIDMap{{ContainerID: s.gid, HostID: 0, Size: 1}},
		GidMappingsEnableSetgroups: false,
	}
	if err := cmd.Start(); err != nil {
		_ = send(c, reply{Error: err.Error()})
		return
	}
	closeAll(files)
	pid := cmd.Process.Pid
	s.track(pid, true)
	defer s.track(pid, false)
	_ = send(c, reply{PID: pid})

	// Signals from the client go to the command's whole process group. If
	// the client goes away, the command gets SIGHUP, like a closed terminal.
	exited := make(chan struct{})
	kill := func(sig syscall.Signal) {
		select {
		case <-exited: // the process group may be gone and its id reused
		default:
			_ = syscall.Kill(-pid, sig)
		}
	}
	go func() {
		for {
			var m clientMsg
			fs, err := recv(c, &m)
			closeAll(fs)
			if err != nil {
				kill(syscall.SIGHUP)
				return
			}
			if m.Signal > 0 && m.Signal < 65 {
				kill(syscall.Signal(m.Signal))
			}
		}
	}()

	err := cmd.Wait()
	close(exited)
	var r reply
	var ee *exec.ExitError
	switch {
	case err == nil:
		zero := 0
		r.Exit = &zero
	case errors.As(err, &ee):
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			r.Signal = int(ws.Signal())
		} else {
			code := ee.ExitCode()
			r.Exit = &code
		}
	default:
		r.Error = err.Error()
	}
	_ = send(c, r)
}

func (s *server) relay(c *net.UnixConn, files []*os.File) {
	var lns []net.Listener
	for _, f := range files {
		ln, err := net.FileListener(f)
		f.Close()
		if err != nil {
			continue
		}
		lns = append(lns, ln)
		_, port, _ := net.SplitHostPort(ln.Addr().String())
		go relayTo(ln, net.JoinHostPort("127.0.0.1", port))
	}
	_ = send(c, reply{})
	var m clientMsg
	for {
		fs, err := recv(c, &m) // until the client hangs up
		closeAll(fs)
		if err != nil {
			break
		}
	}
	for _, ln := range lns {
		ln.Close()
	}
}

func relayTo(ln net.Listener, to string) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			u, err := net.DialTimeout("tcp", to, 5*time.Second)
			if err != nil {
				return
			}
			defer u.Close()
			go func() {
				_, _ = io.Copy(u, c)
				_ = u.(*net.TCPConn).CloseWrite()
			}()
			_, _ = io.Copy(c, u)
		}()
	}
}

func (s *server) track(pid int, on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.procs == nil {
		s.procs = map[int]bool{}
	}
	if on {
		s.procs[pid] = true
	} else {
		delete(s.procs, pid)
	}
}

// killAll hangs up every command started through exec, as the namespace
// is going away.
func (s *server) killAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for pid := range s.procs {
		_ = syscall.Kill(-pid, syscall.SIGHUP)
	}
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// WithoutEnv returns env without key.
func WithoutEnv(env []string, key string) []string {
	out := env[:0:0]
	for _, kv := range env {
		if !strings.HasPrefix(kv, key+"=") {
			out = append(out, kv)
		}
	}
	return out
}
