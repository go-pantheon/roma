package admission

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	controlDir     = "/run/pantheon/control"
	socketName     = "ops.sock"
	controlTimeout = 2 * time.Second
)

var errControl = errors.New("control request refused")

func owned(path string, mode os.FileMode) (os.FileInfo, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(stat.Uid) != os.Geteuid() || info.Mode() != mode {
		return nil, errControl
	}
	return info, nil
}

func checkParent(dir string) error {
	info, err := os.Lstat(filepath.Dir(dir))
	if err != nil || !info.IsDir() {
		return errControl
	}
	return nil
}

func lockDirectory(dir string) (*os.File, error) {
	if err := checkParent(dir); err != nil {
		return nil, err
	}
	mkdirErr := os.Mkdir(dir, 0700)
	if mkdirErr != nil && !errors.Is(mkdirErr, os.ErrExist) {
		return nil, mkdirErr
	}
	fd, err := syscall.Open(dir, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), dir)
	// An emptyDir with fsGroup can propagate setgid. Normalize only a newly
	// created directory through its no-follow descriptor.
	if mkdirErr == nil {
		if err := syscall.Fchmod(fd, 0700); err != nil {
			return nil, errors.Join(err, f.Close())
		}
	}
	before, err := owned(dir, os.ModeDir|0700)
	if err != nil {
		return nil, errors.Join(err, f.Close())
	}
	info, err := f.Stat()
	if err != nil || !os.SameFile(before, info) || syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return nil, errors.Join(errControl, f.Close())
	}
	return f, nil
}

// An existing socket is stale only on explicit connection refusal while we
// hold the directory lock. Timeouts and other ambiguous failures leave it intact.
func clearStale(path string) error {
	old, err := owned(path, os.ModeSocket|0600)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	conn, err := (&net.Dialer{Timeout: controlTimeout}).DialContext(context.Background(), "unix", path)
	if err == nil {
		return errors.Join(errControl, conn.Close())
	}
	if !errors.Is(err, syscall.ECONNREFUSED) {
		return errControl
	}
	current, err := owned(path, os.ModeSocket|0600)
	if err != nil || !os.SameFile(old, current) {
		return errControl
	}
	return os.Remove(path)
}

func listen(dir string) (*net.UnixListener, error) {
	path := filepath.Join(dir, socketName)
	if err := clearStale(path); err != nil {
		return nil, err
	}
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	if err = os.Chmod(path, 0600); err == nil {
		_, err = owned(path, os.ModeSocket|0600)
	}
	if err != nil {
		return nil, errors.Join(err, l.Close())
	}
	return l, nil
}

func (g *Gate) serve(dir string) (func(), error) {
	lock, err := lockDirectory(dir)
	if err != nil {
		return nil, err
	}
	listener, err := listen(dir)
	if err != nil {
		return nil, errors.Join(err, lock.Close())
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := listener.AcceptUnix()
			if err != nil {
				if !errors.Is(err, net.ErrClosed) {
					g.fail(errControl)
				}
				return
			}
			g.respond(c)
			_ = c.Close()
		}
	}()
	return func() {
		if err := listener.Close(); err != nil {
			g.fail(errControl)
		}
		<-done
		if err := lock.Close(); err != nil {
			g.fail(errControl)
		}
	}, nil
}

func (g *Gate) respond(c *net.UnixConn) {
	if c.SetDeadline(time.Now().Add(controlTimeout)) != nil {
		return
	}
	// The client half-closes the request. Reject trailing actions before mutating.
	data, err := io.ReadAll(io.LimitReader(c, 128))
	if err != nil || len(data) == 128 {
		return
	}
	stamp, action, ok := strings.Cut(string(data), " ")
	millis, err := strconv.ParseInt(stamp, 10, 64)
	remaining := time.Until(time.UnixMilli(millis))
	if !ok || err != nil || remaining <= 0 || remaining > controlTimeout {
		return
	}
	var result Status
	switch action {
	case "status\n":
		result = g.Status()
	case "drain " + g.node.BootID() + "\n":
		result = g.BeginDrain()
	default:
		return
	}
	if err := json.NewEncoder(c).Encode(result); err != nil {
		return
	}
}

// Command handles only the two local operations. No configuration, discovery
// or caller-supplied path participates in a control request.
func Command(args []string, out io.Writer) (bool, error) {
	for _, arg := range args {
		if strings.HasPrefix(strings.TrimLeft(arg, "-"), "drain") && strings.HasPrefix(arg, "-") {
			return true, command(controlDir, args, out)
		}
	}
	return false, nil
}

func command(dir string, args []string, out io.Writer) error {
	var request, id string
	switch {
	case len(args) == 1 && args[0] == "-drain-status":
		request = "status\n"
	case len(args) == 2 && args[0] == "-drain" && args[1] != "" && len(args[1]) <= 96 && !strings.ContainsAny(args[1], " \t\r\n"):
		id = args[1]
		request = "drain " + id + "\n"
	default:
		return errControl
	}
	if err := checkParent(dir); err != nil {
		return errControl
	}
	if _, err := owned(dir, os.ModeDir|0700); err != nil {
		return errControl
	}
	path := filepath.Join(dir, socketName)
	if _, err := owned(path, os.ModeSocket|0600); err != nil {
		return errControl
	}
	until := time.Now().Add(controlTimeout)
	c, err := (&net.Dialer{Deadline: until}).DialContext(context.Background(), "unix", path)
	if err != nil {
		return errControl
	}
	defer func() { _ = c.Close() }()
	if c.SetDeadline(until) != nil {
		return errControl
	}
	if _, err := io.WriteString(c, strconv.FormatInt(until.UnixMilli(), 10)+" "+request); err != nil {
		return errControl
	}
	if err := c.(*net.UnixConn).CloseWrite(); err != nil {
		return errControl
	}
	data, err := io.ReadAll(io.LimitReader(c, 512))
	var result Status
	if err != nil || len(data) == 512 || json.Unmarshal(data, &result) != nil || result.ID == "" || id != "" && id != result.ID || result.Connections < 0 || result.Inflight < 0 {
		return errControl
	}
	switch result.State {
	case "starting", "ready", "unavailable", "draining", "drained", "failed":
		return json.NewEncoder(out).Encode(result)
	default:
		return errControl
	}
}
