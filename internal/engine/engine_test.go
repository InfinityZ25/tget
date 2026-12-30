package engine

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"

	"github.com/InfinityZ25/tget/internal/seedtest"
)

func start(t *testing.T, state string) *Engine {
	t.Helper()
	e, err := New(Config{StateDir: state, DisableDHT: true, Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func newEngine(t *testing.T) *Engine {
	e := start(t, t.TempDir())
	t.Cleanup(e.Close)
	return e
}

func add(t *testing.T, e *Engine, o AddOptions) Status {
	t.Helper()
	o.InfoWait = 20 * time.Second
	st, err := e.Add(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func waitFor(t *testing.T, e *Engine, id string, ok func(Status) bool) Status {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		st, err := e.Get(id)
		if err != nil {
			t.Fatal(err)
		}
		if ok(st) {
			return st
		}
		if st.State == Failed || time.Now().After(deadline) {
			t.Fatalf("gave up waiting: %+v", st)
		}
	}
}

func done(s Status) bool { return s.State == Completed }

func write(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// wantTree checks that dir holds exactly these files.
func wantTree(t *testing.T, dir string, want map[string][]byte) {
	t.Helper()
	got := map[string][]byte{}
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel(dir, p)
			got[rel], _ = os.ReadFile(p)
		}
		return nil
	})
	for p, data := range want {
		if b, ok := got[p]; !ok {
			t.Errorf("%s is missing", p)
		} else if !bytes.Equal(b, data) {
			t.Errorf("%s has the wrong contents", p)
		}
	}
	for p := range got {
		if _, ok := want[p]; !ok {
			t.Errorf("unexpected file %s", p)
		}
	}
}

// Sizes that aren't multiples of the piece length, so that files share pieces.
func threeFiles() map[string][]byte {
	return map[string][]byte{
		"a.bin":     seedtest.Random(1, 100_001),
		"sub/b.bin": seedtest.Random(2, 200_003),
		"sub/c.txt": seedtest.Random(3, 50_005),
		"sub/tiny":  seedtest.Random(5, 10), // in one piece with c.txt
		"zero":      {},
	}
}

func TestDownloadMagnet(t *testing.T) {
	t.Parallel()
	tor := seedtest.Start(t, "demo", threeFiles(), 0)
	e, dir := newEngine(t), t.TempDir()
	st := add(t, e, AddOptions{Source: tor.Magnet, Dir: dir})
	st = waitFor(t, e, st.ID[:6], done)
	if st.Progress != 100 || st.Completed != st.Size || st.Path != filepath.Join(dir, "demo") {
		t.Errorf("unexpected status %+v", st)
	}
	wantTree(t, dir, tor.Files)
	if e.Active() {
		t.Error("still on the network after completing without seeding")
	}
}

func TestInspectDoesNotDownload(t *testing.T) {
	t.Parallel()
	tor := seedtest.Start(t, "demo", threeFiles(), 0)
	e := newEngine(t)
	for _, src := range []string{tor.Magnet, tor.TorrentFile} {
		c, err := e.Inspect(context.Background(), src, "/", 20*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		if c.Name != "demo" || c.TotalFiles != 5 || c.Size != 350_019 {
			t.Errorf("unexpected contents %+v", c)
		}
	}
	if e.Active() || len(e.List()) != 0 {
		t.Error("inspecting left something behind")
	}
}

func TestInspectWithoutPeersTimesOut(t *testing.T) {
	t.Parallel()
	_, err := newEngine(t).Inspect(context.Background(), strings.Repeat("ab", 20), "/", 200*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "in time") {
		t.Errorf("got %v", err)
	}
}

func TestSelectThenAddMoreFiles(t *testing.T) {
	t.Parallel()
	tor := seedtest.Start(t, "demo", threeFiles(), 0)
	e, dir := newEngine(t), t.TempDir()
	o := AddOptions{Source: tor.Magnet, Dir: dir, Files: []string{"b.bin"}}
	st := waitFor(t, e, add(t, e, o).ID, done)
	if st.Size != 200_003 {
		t.Errorf("size %d covers more than the selection", st.Size)
	}
	// Nothing of the neighbours that b.bin shares pieces with.
	b, c := filepath.Join("demo", "sub", "b.bin"), filepath.Join("demo", "sub", "c.txt")
	wantTree(t, dir, map[string][]byte{b: tor.Files[b]})

	o.Files, o.Dir = []string{"*.txt"}, "" // stays where it is
	waitFor(t, e, add(t, e, o).ID, done)
	wantTree(t, dir, map[string][]byte{b: tor.Files[b], c: tor.Files[c]})

	o.Files = []string{"*"}
	waitFor(t, e, add(t, e, o).ID, done)
	wantTree(t, dir, tor.Files)
}

func TestRefusesToOverwrite(t *testing.T) {
	t.Parallel()
	tor := seedtest.Start(t, "demo", threeFiles(), 0)
	e := newEngine(t)
	// "zero" is empty in the torrent, so nothing would be written to it, but
	// it would be deleted along with the torrent.
	for _, name := range []string{"a.bin", "zero"} {
		dir := t.TempDir()
		mine := map[string][]byte{
			filepath.Join("demo", name):        []byte("my own file"),
			filepath.Join("demo", "other.txt"): []byte("unrelated"),
		}
		for p, data := range mine {
			write(t, filepath.Join(dir, p), data)
		}
		_, err := e.Add(context.Background(), AddOptions{Source: tor.Magnet, Dir: dir, InfoWait: 20 * time.Second})
		if err == nil || !strings.Contains(err.Error(), "already in") {
			t.Fatalf("got %v", err)
		}
		wantTree(t, dir, mine)
	}
	if left, _ := filepath.Glob(filepath.Join(e.cfg.StateDir, "*.json")); len(e.List()) != 0 || len(left) != 0 {
		t.Error("the refused torrent was kept")
	}
}

func TestReuseVerifiesAndRepairs(t *testing.T) {
	t.Parallel()
	tor := seedtest.Start(t, "demo", threeFiles(), 0)
	e, dir := newEngine(t), t.TempDir()
	for p, data := range tor.Files {
		data = bytes.Clone(data)
		if strings.HasSuffix(p, "b.bin") {
			data[150_000] ^= 1 // right size, wrong contents
		}
		write(t, filepath.Join(dir, p), data)
	}
	// Files that exist are kept even if they aren't part of the selection.
	st := add(t, e, AddOptions{Source: tor.Magnet, Dir: dir, Reuse: true, Files: []string{"a.bin"}})
	waitFor(t, e, st.ID, done)
	wantTree(t, dir, tor.Files)
}

func TestPauseRestartResume(t *testing.T) {
	t.Parallel()
	tor := seedtest.Start(t, "big.bin", map[string][]byte{"": seedtest.Random(4, 3<<20)}, 1<<20)
	state, dir := t.TempDir(), t.TempDir()
	e := start(t, state)
	id := add(t, e, AddOptions{Source: tor.Magnet, Dir: dir}).ID
	waitFor(t, e, id, func(s Status) bool { return s.Completed > 500_000 })
	st, err := e.Pause(id)
	if err != nil || st.State != Paused || e.Active() {
		t.Fatalf("not paused: %+v, %v", st, err)
	}
	e.Close()

	e = start(t, state)
	t.Cleanup(e.Close)
	if got, _ := e.Get(id); got.State != Paused || got.Completed != st.Completed {
		t.Fatalf("restarted as %+v, was %+v", got, st)
	}
	if _, err := e.Resume(id); err != nil {
		t.Fatal(err)
	}
	// It has to pick up from what is on disk, not from zero.
	waitFor(t, e, id, func(s Status) bool { return s.State == Downloading && s.Completed >= st.Completed*3/4 })
	waitFor(t, e, id, done)
	wantTree(t, dir, tor.Files)
}

func TestSeedAfterCompletion(t *testing.T) {
	t.Parallel()
	tor := seedtest.Start(t, "demo", threeFiles(), 0)
	e, dir := newEngine(t), t.TempDir()
	o := AddOptions{Source: tor.Magnet, Dir: dir, Files: []string{"b.bin"}}
	id := waitFor(t, e, add(t, e, o).ID, done).ID
	o.Seed = true
	if st := add(t, e, o); st.State != Seeding || !e.Active() {
		t.Fatalf("not seeding: %+v", st)
	}
	b := filepath.Join("demo", "sub", "b.bin")
	if got, err := os.ReadFile(filepath.Join(dir, b)); err != nil || !bytes.Equal(got, tor.Files[b]) {
		t.Errorf("seeding disturbed the finished file: %v", err)
	}
	if st, err := e.Pause(id); err != nil || st.State != Paused || e.Active() {
		t.Errorf("still seeding: %+v, %v", st, err)
	}
}

func TestResumeAfterFilesWereDeleted(t *testing.T) {
	t.Parallel()
	tor := seedtest.Start(t, "demo", threeFiles(), 0)
	e, dir := newEngine(t), t.TempDir()
	id := waitFor(t, e, add(t, e, AddOptions{Source: tor.Magnet, Dir: dir}).ID, done).ID
	if err := os.Remove(filepath.Join(dir, "demo", "sub", "b.bin")); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Resume(id); err != nil {
		t.Fatal(err)
	}
	waitFor(t, e, id, done)
	wantTree(t, dir, tor.Files)
}

func TestRemove(t *testing.T) {
	t.Parallel()
	tor := seedtest.Start(t, "demo", threeFiles(), 0)
	e, dir := newEngine(t), t.TempDir()
	o := AddOptions{Source: tor.Magnet, Dir: dir}
	id := waitFor(t, e, add(t, e, o).ID, done).ID
	if _, err := e.Remove(id, false); err != nil {
		t.Fatal(err)
	}
	wantTree(t, dir, tor.Files)

	o.Reuse = true
	waitFor(t, e, add(t, e, o).ID, done)
	mine := filepath.Join("demo", "sub", "mine.txt")
	write(t, filepath.Join(dir, mine), []byte("not from the torrent"))
	if st, err := e.Remove(id, true); err != nil || st.State != Removed {
		t.Fatalf("%+v, %v", st, err)
	}
	wantTree(t, dir, map[string][]byte{mine: []byte("not from the torrent")})
	if len(e.List()) != 0 {
		t.Error("still listed")
	}
}

func TestRemoveDoesNotFollowSymlinks(t *testing.T) {
	t.Parallel()
	dir, outside := t.TempDir(), t.TempDir()
	write(t, filepath.Join(outside, "precious"), []byte("x"))
	if err := os.Symlink(outside, filepath.Join(dir, "demo")); err != nil {
		t.Fatal(err)
	}
	if err := removeFiles(dir, []string{"demo/precious", "../" + filepath.Base(outside) + "/precious"}); err == nil {
		t.Error("no error")
	}
	wantTree(t, outside, map[string][]byte{"precious": []byte("x")})
}

func TestSelectFiles(t *testing.T) {
	t.Parallel()
	files := []file{
		{path: "Show/S01/e1.mkv"}, {path: "Show/S01/e1.srt"}, {path: "Show/.pad/1", padding: true},
		{path: "Show/S02/e1.mkv"}, {path: "Show/readme.TXT"},
	}
	for _, c := range []struct {
		patterns string
		want     []int // nil if it's an error
	}{
		{"", []int{0, 1, 3, 4}},
		{"4,0", []int{0, 4}},
		{"0-3", []int{0, 1, 3}},
		{"*.mkv", []int{0, 3}},
		{"*.txt", []int{4}},
		{"show/s01/", []int{0, 1}},
		{"Show/S0?/*.mkv", []int{0, 3}},
		{"5", nil}, {"3-1", nil}, {"2", nil}, {"*.iso", nil}, {"[", nil},
	} {
		var patterns []string
		if c.patterns != "" {
			patterns = strings.Split(c.patterns, ",")
		}
		got, err := selectFiles(files, patterns)
		if !slices.Equal(got, c.want) || (err != nil) != (c.want == nil) {
			t.Errorf("%q: got %v, %v; want %v", c.patterns, got, err, c.want)
		}
	}
}

func TestBadSources(t *testing.T) {
	t.Parallel()
	sources := []string{"", "magnet:?dn=nothing", "/no/such/file.torrent", "http://127.0.0.1:1/x.torrent"}
	for i, data := range []string{
		"", "not bencode", "de", "d4:infod4:name1:xee",
		"d4:infod6:lengthi5e4:name1:x12:piece lengthi0e6:pieces20:aaaaaaaaaaaaaaaaaaaaee",
		"d4:infod6:lengthi-5e4:name1:x12:piece lengthi16384e6:pieces20:aaaaaaaaaaaaaaaaaaaaee",
		"d4:infod6:lengthi99999e4:name1:x12:piece lengthi16384e6:pieces20:aaaaaaaaaaaaaaaaaaaaee",
	} {
		p := filepath.Join(t.TempDir(), fmt.Sprint(i, ".torrent"))
		write(t, p, []byte(data))
		sources = append(sources, p)
	}
	for _, src := range sources {
		if s, err := parseSource(context.Background(), src, "/"); err == nil {
			t.Errorf("%q was accepted as %+v", src, s)
		}
	}
}

func TestHybridTorrentFile(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "demo")
	for p, data := range threeFiles() {
		write(t, filepath.Join(root, p), data)
	}
	info := metainfo.Info{PieceLength: 32 << 10}
	if err := info.BuildFromFilePath(root); err != nil {
		t.Fatal(err)
	}
	layers, err := info.GenerateHybrid(func(fi metainfo.FileInfo) (io.ReadCloser, error) {
		return os.Open(filepath.Join(append([]string{root}, fi.BestPath()...)...))
	})
	if err != nil {
		t.Fatal(err)
	}
	mi := metainfo.MetaInfo{PieceLayers: layers}
	if mi.InfoBytes, err = bencode.Marshal(&info); err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	if err := mi.Write(&b); err != nil {
		t.Fatal(err)
	}
	if !info.HasV1() || !info.HasV2() {
		t.Fatal("not a hybrid torrent")
	}
	path, dir := filepath.Join(t.TempDir(), "h.torrent"), t.TempDir()
	write(t, path, b.Bytes())
	e := newEngine(t)
	c, err := e.Inspect(context.Background(), path, "/", 0)
	if err != nil || c.TotalFiles != 5 || c.Size != 350_019 {
		t.Fatalf("%+v, %v", c, err)
	}
	// There is no seeder, so this only completes by verifying what is there.
	for p, data := range threeFiles() {
		write(t, filepath.Join(dir, "demo", p), data)
	}
	waitFor(t, e, add(t, e, AddOptions{Source: path, Dir: dir, Reuse: true}).ID, done)
}

func TestDiskSpace(t *testing.T) {
	t.Parallel()
	err := checkSpace(t.TempDir(), []file{{path: "huge", size: 1 << 60}}, []int{0})
	if err == nil || !strings.Contains(err.Error(), "not enough disk space") {
		t.Errorf("got %v", err)
	}
}
