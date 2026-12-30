package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/InfinityZ25/tget/internal/engine"
)

// One daemon per user runs the downloads, so that they outlive the terminal or
// the chat that started them and everyone sees the same list. It starts on
// demand and exits when it has had nothing to do for a while.
//
// It speaks MCP over a Unix socket. A connection opens with one line of JSON
// each way, a hello and a welcome; everything after that is MCP.

var idleTimeout = 5 * time.Minute // shorter in tests

type hello struct {
	Mode  string `json:"mode"` // "mcp", "cli" or "stop"
	Cwd   string `json:"cwd"`
	Build string `json:"build"`
}

type welcome struct {
	Build string `json:"build"`
	PID   int    `json:"pid"`
}

// buildID tells whether the daemon runs the same executable as its client.
func buildID() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	fi, err := os.Stat(exe)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%x-%x", fi.ModTime().UnixNano(), fi.Size())
}

func socketPath(home string) string { return filepath.Join(home, "tget.sock") }
func logPath(home string) string    { return filepath.Join(home, "daemon.log") }
func lockPath(home string) string   { return filepath.Join(home, "lock") }

func runDaemon(ctx context.Context, home string) error {
	cfg, err := loadConfig(home)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(home, 0o700); err != nil {
		return err
	}
	unlock, err := becomeOnlyDaemon(home)
	if err != nil || unlock == nil {
		return err
	}
	defer unlock()

	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	slog.SetDefault(log)
	eng, err := engine.New(engine.Config{
		StateDir:       filepath.Join(home, "torrents"),
		ListenPort:     cfg.ListenPort,
		MaxDownload:    cfg.MaxDownloadKiB << 10,
		MaxUpload:      cfg.MaxUploadKiB << 10,
		PortForwarding: cfg.PortForwarding,
		DisableDHT:     cfg.DisableDHT,
		Logger:         log,
	})
	if err != nil {
		return err
	}
	defer eng.Close()

	sock := socketPath(home)
	_ = os.Remove(sock) // left behind by a crash; we hold the lock
	ln, err := net.Listen("unix", sock)
	if err != nil {
		return fmt.Errorf("listening on %s: %w", sock, err)
	}
	defer ln.Close()
	if err := os.Chmod(sock, 0o600); err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	context.AfterFunc(ctx, func() { ln.Close() })

	var conns sync.WaitGroup
	var open atomic.Int64
	go func() {
		idleSince := time.Now()
		for range time.Tick(idleTimeout / 30) {
			if open.Load() > 0 || eng.Active() {
				idleSince = time.Now()
			} else if time.Since(idleSince) > idleTimeout {
				stop()
				return
			}
		}
	}()

	build := buildID()
	for {
		conn, err := ln.Accept()
		if err != nil {
			stop()
			conns.Wait()
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		open.Add(1)
		conns.Go(func() {
			defer open.Add(-1)
			defer conn.Close()
			if err := serveConn(ctx, conn, eng, cfg, build, stop); err != nil {
				log.Warn("connection ended", "err", err)
			}
		})
	}
}

func serveConn(ctx context.Context, conn net.Conn, eng *engine.Engine, cfg config, build string, stop func()) error {
	// Closing the connection is what unblocks reads when the daemon stops.
	defer context.AfterFunc(ctx, func() { conn.Close() })()
	r := bufio.NewReader(conn)
	line, err := r.ReadBytes('\n')
	if err != nil {
		return nil // someone checking whether we're up
	}
	var h hello
	if err := json.Unmarshal(line, &h); err != nil {
		return fmt.Errorf("bad hello: %w", err)
	}
	if err := json.NewEncoder(conn).Encode(welcome{Build: build, PID: os.Getpid()}); err != nil {
		return err
	}
	if h.Mode == "stop" {
		stop()
		return nil
	}
	srv := newServer(eng, session{downloadDir: cfg.DownloadDir, cwd: h.Cwd, cli: h.Mode == "cli"})
	ss, err := srv.Connect(ctx, &mcp.IOTransport{Reader: readCloser{r, conn}, Writer: conn}, nil)
	if err != nil {
		return err
	}
	_ = ss.Wait() // any error here is the client going away
	return nil
}

type readCloser struct {
	io.Reader
	io.Closer
}

// becomeOnlyDaemon takes the lock that keeps a second daemon from starting. It
// returns nil if another one is up, and waits for one that is shutting down.
func becomeOnlyDaemon(home string) (unlock func(), err error) {
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		if unlock := tryLock(home); unlock != nil {
			return unlock, nil
		}
		if conn, err := dial(home); err == nil {
			conn.Close()
			return nil, nil
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("can't lock %s, and no other daemon is answering", lockPath(home))
		}
	}
}

// tryLock returns nil if a daemon is holding the lock.
func tryLock(home string) (unlock func()) {
	f, err := os.OpenFile(lockPath(home), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil
	}
	if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		f.Close()
		return nil
	}
	return func() { f.Close() }
}

func dial(home string) (net.Conn, error) { return net.Dial("unix", socketPath(home)) }

// link is a client's connection to the daemon, past the hello.
type link struct {
	*net.UnixConn
	r     *bufio.Reader
	stale bool // the daemon runs a different build than we do
	pid   int
}

func (l *link) Read(p []byte) (int, error) { return l.r.Read(p) }

// connect reaches the daemon, starting it if needed.
func connect(home, mode string) (*link, error) {
	if _, err := loadConfig(home); err != nil {
		return nil, err // the daemon would only say so in its log
	}
	conn, err := dial(home)
	if err != nil {
		if conn, err = startDaemon(home); err != nil {
			return nil, err
		}
	}
	cwd, err := os.Getwd()
	if err != nil {
		cwd = "/"
	}
	l := &link{UnixConn: conn.(*net.UnixConn), r: bufio.NewReader(conn)}
	build := buildID()
	var w welcome
	if err = json.NewEncoder(conn).Encode(hello{Mode: mode, Cwd: cwd, Build: build}); err == nil {
		var line []byte
		if line, err = l.r.ReadBytes('\n'); err == nil {
			err = json.Unmarshal(line, &w)
		}
	}
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("talking to the tget daemon: %w", err)
	}
	l.stale, l.pid = w.Build != build, w.PID
	return l, nil
}

func startDaemon(home string) (net.Conn, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(home, 0o700); err != nil {
		return nil, err
	}
	flags := os.O_CREATE | os.O_WRONLY | os.O_APPEND
	if fi, err := os.Stat(logPath(home)); err == nil && fi.Size() > 5<<20 {
		flags |= os.O_TRUNC
	}
	logFile, err := os.OpenFile(logPath(home), flags, 0o600)
	if err != nil {
		return nil, err
	}
	defer logFile.Close()

	cmd := exec.Command(exe, "daemon")
	cmd.Dir = "/"
	cmd.Env = append(os.Environ(), "TGET_HOME="+home)
	cmd.Stdout, cmd.Stderr = logFile, logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // survive whoever started us
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("starting the tget daemon: %w", err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	timeout := time.After(25 * time.Second)
	for {
		if conn, err := dial(home); err == nil {
			return conn, nil
		}
		select {
		case err := <-exited:
			if err != nil {
				return nil, fmt.Errorf("the tget daemon didn't start: %w; see %s", err, logPath(home))
			}
			exited = nil // another daemon beat it to the lock
		case <-timeout:
			return nil, fmt.Errorf("the tget daemon isn't answering; see %s", logPath(home))
		case <-time.After(30 * time.Millisecond):
		}
	}
}
