package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/InfinityZ25/tget/internal/engine"
	"github.com/InfinityZ25/tget/internal/seedtest"
)

var exe string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "tget")
	if err != nil {
		panic(err)
	}
	exe = filepath.Join(dir, "tget")
	if out, err := exec.Command("go", "build", "-o", exe, ".").CombinedOutput(); err != nil {
		panic(string(out))
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// install is a tget home of its own, with its own daemon.
type install struct {
	t               *testing.T
	home, downloads string
}

func newInstall(t *testing.T) install {
	home, err := os.MkdirTemp("/tmp", "tget") // t.TempDir is too long for a socket path
	if err != nil {
		t.Fatal(err)
	}
	in := install{t, home, t.TempDir()}
	cfg := fmt.Sprintf(`{"download_dir": %q, "listen_port": 0, "disable_dht": true}`, in.downloads)
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if out, err := in.cmd("stop").CombinedOutput(); err != nil {
			t.Errorf("stop: %v: %s", err, out)
		}
		if log, _ := os.ReadFile(logPath(home)); t.Failed() {
			t.Logf("daemon log:\n%s", log)
		}
		os.RemoveAll(home)
	})
	return in
}

func (in install) cmd(args ...string) *exec.Cmd {
	c := exec.Command(exe, args...)
	c.Env = append(os.Environ(), "TGET_HOME="+in.home)
	c.Dir = in.downloads
	return c
}

func (in install) run(args ...string) (stdout, stderr string, err error) {
	c := in.cmd(args...)
	var o, e bytes.Buffer
	c.Stdout, c.Stderr = &o, &e
	err = c.Run()
	return o.String(), e.String(), err
}

func (in install) mcp() *client {
	in.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	in.t.Cleanup(cancel)
	s, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).
		Connect(ctx, &mcp.CommandTransport{Command: in.cmd("mcp")}, nil)
	if err != nil {
		in.t.Fatal(err)
	}
	return &client{ClientSession: s, ctx: ctx}
}

func (in install) wantFiles(dir string, want map[string][]byte) {
	in.t.Helper()
	for p, data := range want {
		if got, err := os.ReadFile(filepath.Join(dir, p)); err != nil || !bytes.Equal(got, data) {
			in.t.Errorf("%s: wrong contents or %v", p, err)
		}
	}
}

func TestMCP(t *testing.T) {
	t.Parallel()
	in := newInstall(t)
	tor := seedtest.Start(t, "demo", map[string][]byte{"a": seedtest.Random(1, 90_000), "b": seedtest.Random(2, 90_000)}, 0)
	c := in.mcp()
	defer c.Close()

	tools, err := c.ListTools(c.ctx, nil)
	if err != nil || len(tools.Tools) != 8 {
		t.Fatalf("tools: %+v, %v", tools, err)
	}
	found, err := call[engine.Contents](c, "inspect_torrent", inspectIn{Source: tor.Magnet})
	if err != nil || found.TotalFiles != 2 {
		t.Fatalf("%+v, %v", found, err)
	}
	for _, dir := range []string{"/tmp", "..", "~/Desktop", in.downloads + "-other"} {
		if _, err := call[engine.Status](c, "add_torrent", addIn{Source: tor.Magnet, Dir: dir}); err == nil || !strings.Contains(err.Error(), "inside the download directory") {
			t.Errorf("dir %q: got %v", dir, err)
		}
	}
	st, err := call[engine.Status](c, "add_torrent", addIn{Source: tor.Magnet, Dir: "films"})
	if err != nil {
		t.Fatal(err)
	}
	if st, err = call[engine.Status](c, "wait_for_torrent", waitIn{ID: st.ID}); err != nil || st.State != engine.Completed {
		t.Fatalf("%+v, %v", st, err)
	}
	in.wantFiles(filepath.Join(in.downloads, "films"), tor.Files)
	if _, err := call[engine.Status](c, "get_torrent", idIn{ID: "ffff"}); err == nil {
		t.Error("no error for an unknown id")
	}
	if st, err = call[engine.Status](c, "remove_torrent", removeIn{ID: st.ID, DeleteFiles: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(in.downloads, "films", "demo")); !os.IsNotExist(err) {
		t.Errorf("files are still there: %v", err)
	}
}

func TestDownloadOutlivesMCPSession(t *testing.T) {
	t.Parallel()
	in := newInstall(t)
	tor := seedtest.Start(t, "slow", map[string][]byte{"f": seedtest.Random(3, 3<<20)}, 1<<20)
	c := in.mcp()
	st, err := call[engine.Status](c, "add_torrent", addIn{Source: tor.Magnet})
	if err != nil {
		t.Fatal(err)
	}
	c.Close()

	var got engine.Status
	for deadline := time.Now().Add(30 * time.Second); got.State != engine.Completed; time.Sleep(200 * time.Millisecond) {
		out, stderr, err := in.run("status", st.ID[:8], "--json")
		if err != nil || time.Now().After(deadline) {
			t.Fatalf("%v: %s%s", err, out, stderr)
		}
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatal(err)
		}
	}
	in.wantFiles(in.downloads, tor.Files)
}

func TestCLI(t *testing.T) {
	t.Parallel()
	in := newInstall(t)
	tor := seedtest.Start(t, "demo", map[string][]byte{"a.txt": seedtest.Random(1, 90_000), "b": seedtest.Random(2, 90_000)}, 0)

	if out, stderr, err := in.run("info", tor.Magnet); err != nil || !strings.Contains(out, "a.txt") {
		t.Fatalf("%v: %s%s", err, out, stderr)
	}
	out, stderr, err := in.run("get", tor.Magnet, "--dir", "here", "--files", "*.TXT")
	want, _ := filepath.EvalSymlinks(in.downloads)
	if err != nil || strings.TrimSpace(out) != filepath.Join(want, "here", "demo") {
		t.Fatalf("%v: %s%s", err, out, stderr)
	}
	a := filepath.Join("demo", "a.txt")
	in.wantFiles(filepath.Join(in.downloads, "here"), map[string][]byte{a: tor.Files[a]})
	if out, _, err := in.run("ls"); err != nil || !strings.Contains(out, "completed") {
		t.Errorf("%v: %s", err, out)
	}

	// A failed get explains itself and can be retried.
	other := seedtest.Start(t, "other", map[string][]byte{"x": seedtest.Random(5, 1000)}, 0)
	if _, stderr, err := in.run("get", other.Magnet, "-f", "nope"); err == nil || !strings.Contains(stderr, "matches") {
		t.Errorf("%v: %s", err, stderr)
	}
	if _, stderr, err := in.run("get", other.Magnet); err != nil {
		t.Errorf("%v: %s", err, stderr)
	}
}

func TestRecoversFromKilledDaemon(t *testing.T) {
	t.Parallel()
	in := newInstall(t)
	tor := seedtest.Start(t, "slow", map[string][]byte{"f": seedtest.Random(6, 3<<20)}, 1<<20)
	if out, stderr, err := in.run("add", tor.Magnet); err != nil {
		t.Fatalf("%v: %s%s", err, out, stderr)
	}
	time.Sleep(1500 * time.Millisecond)
	// It is the only process with this install's log open for writing.
	out, err := exec.Command("lsof", "-t", logPath(in.home)).Output()
	if err != nil {
		t.Skip("no lsof to find the daemon with")
	}
	if out, err := exec.Command("kill", "-9", strings.TrimSpace(string(out))).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	// Asking for it again starts a new daemon, which picks up the download.
	if out, stderr, err := in.run("get", tor.Magnet); err != nil {
		t.Fatalf("%v: %s%s", err, out, stderr)
	}
	in.wantFiles(in.downloads, tor.Files)
}

func TestStopWhileOthersStartIt(t *testing.T) {
	t.Parallel()
	in := newInstall(t)
	done, finished := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(finished)
		for {
			select {
			case <-done:
				return
			default:
				_ = in.cmd("ls").Run() // may be cut off by the stop
			}
		}
	}()
	for range 3 {
		time.Sleep(300 * time.Millisecond)
		if _, stderr, err := in.run("stop"); err != nil {
			t.Errorf("%v: %s", err, stderr)
		}
	}
	close(done)
	<-finished
}

func TestSlowTorrentURL(t *testing.T) {
	t.Parallel()
	in := newInstall(t)
	asked := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		asked <- struct{}{}
		<-r.Context().Done()
	}))
	defer srv.Close()
	exited := make(chan error, 1)
	go func() {
		_, _, err := in.run("info", srv.URL+"/x.torrent")
		exited <- err
	}()
	<-asked
	// A request that hangs must not keep the daemon from stopping.
	began := time.Now()
	if _, stderr, err := in.run("stop"); err != nil || time.Since(began) > 3*time.Second {
		t.Errorf("took %v: %v: %s", time.Since(began), err, stderr)
	}
	if err := <-exited; err == nil {
		t.Error("info succeeded")
	}
}

func TestIdleDaemonExits(t *testing.T) {
	t.Parallel()
	in := newInstall(t)
	idleTimeout = 300 * time.Millisecond // of this process; the other tests run tget itself
	exited := make(chan error, 1)
	go func() { exited <- runDaemon(context.Background(), in.home) }()
	select {
	case err := <-exited:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(10 * time.Second):
		t.Error("still running")
	}
}

func TestConcurrentStartsShareOneDaemon(t *testing.T) {
	t.Parallel()
	in := newInstall(t)
	errs := make(chan error)
	for range 8 {
		go func() {
			_, stderr, err := in.run("ls")
			if err != nil {
				err = fmt.Errorf("%w: %s", err, stderr)
			}
			errs <- err
		}()
	}
	for range 8 {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	// Let the spare daemons notice they aren't needed, or one could take over
	// after the cleanup has stopped the first.
	time.Sleep(500 * time.Millisecond)
}
