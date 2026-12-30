// Package engine downloads torrents in the background and remembers them across
// restarts.
package engine

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/storage"
	"golang.org/x/time/rate"
)

// Config is the engine's settings. Zero limits mean unlimited.
type Config struct {
	StateDir       string // where the list of torrents is kept
	ListenPort     int
	MaxDownload    int // bytes per second
	MaxUpload      int // bytes per second
	PortForwarding bool
	DisableDHT     bool
	Logger         *slog.Logger
}

// Engine owns every torrent. All methods are safe for concurrent use.
type Engine struct {
	cfg        Config
	cl         *torrent.Client
	completion storage.PieceCompletion

	mu      sync.Mutex
	items   map[string]*item
	fetched map[string][]byte // metainfo of inspected magnet links, by id

	stop    chan struct{}
	stopped sync.WaitGroup
}

// record is the part of a torrent that survives a restart.
type record struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	Source   source    `json:"source"`
	Dir      string    `json:"dir"`
	Patterns []string  `json:"patterns,omitempty"` // selection to apply once the file list is known
	Selected []int     `json:"selected,omitempty"` // nil until then
	Reuse    bool      `json:"reuse,omitempty"`
	Claimed  bool      `json:"claimed,omitempty"` // files at our paths are ours, not something that was there before
	Seed     bool      `json:"seed,omitempty"`
	Paused   bool      `json:"paused,omitempty"`
	Done     bool      `json:"done,omitempty"`
	Error    string    `json:"error,omitempty"`
	AddedAt  time.Time `json:"added_at"`
	DoneAt   time.Time `json:"done_at,omitzero"`
	// As of when the torrent was last active.
	Completed int64 `json:"completed,omitempty"`
	Uploaded  int64 `json:"uploaded,omitempty"`
}

type item struct {
	record
	files []file // nil until the file list is known

	// Only while active. A torrent that is paused, failed, or done and not
	// seeding is not in the client at all, so it has no network activity.
	t        *torrent.Torrent
	open     bool // storage is open and files are being requested
	checking bool // data already on disk is being hashed
	down, up meter
}

// New starts an engine and resumes the torrents in its state directory.
func New(cfg Config) (*Engine, error) {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		return nil, err
	}
	e := &Engine{
		cfg: cfg,
		// Kept in memory only: what is on disk is checked by hash after a restart.
		completion: storage.NewMapPieceCompletion(),
		items:      map[string]*item{},
		fetched:    map[string][]byte{},
		stop:       make(chan struct{}),
	}
	var err error
	if e.cl, err = torrent.NewClient(e.clientConfig(cfg.ListenPort)); err != nil && cfg.ListenPort != 0 {
		cfg.Logger.Warn("can't use the configured port, picking another", "port", cfg.ListenPort, "err", err)
		e.cl, err = torrent.NewClient(e.clientConfig(0))
	}
	if err != nil {
		return nil, fmt.Errorf("starting torrent client: %w", err)
	}
	if err := e.load(); err != nil {
		e.cl.Close()
		return nil, err
	}
	e.stopped.Go(e.run)
	return e, nil
}

func (e *Engine) clientConfig(port int) *torrent.ClientConfig {
	c := torrent.NewDefaultClientConfig()
	c.Slogger = e.cfg.Logger
	c.ListenPort = port
	c.NoDHT = e.cfg.DisableDHT
	c.NoDefaultPortForwarding = !e.cfg.PortForwarding
	// Uploading is decided per torrent, by taking it out of the client.
	c.Seed = true
	// Every torrent brings its own storage. This only keeps the client from
	// creating a database in the working directory.
	c.DefaultStorage = e.storage(e.cfg.StateDir)
	if e.cfg.MaxDownload > 0 {
		c.DownloadRateLimiter = rate.NewLimiter(rate.Limit(e.cfg.MaxDownload), 0)
	}
	if e.cfg.MaxUpload > 0 {
		c.UploadRateLimiter = rate.NewLimiter(rate.Limit(e.cfg.MaxUpload), 0)
	}
	return c
}

func (e *Engine) storage(dir string) storage.ClientImplCloser {
	return storage.NewFileOpts(storage.NewFileClientOpts{
		ClientBaseDir:   dir,
		PieceCompletion: e.completion,
		KeepFileModes:   true, // otherwise finished files are made read-only
		DisableMmap:     true, // another program truncating a mapped file would crash us
		Logger:          e.cfg.Logger,
	})
}

// Close stops all torrents, keeping their state for the next New.
func (e *Engine) Close() {
	close(e.stop)
	e.stopped.Wait()
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, it := range e.items {
		e.detach(it)
		e.save(it)
	}
	e.cl.Close()
}

// Active reports whether any torrent is using the network.
func (e *Engine) Active() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, it := range e.items {
		if it.t != nil {
			return true
		}
	}
	return false
}

// AddOptions says how to download a torrent.
type AddOptions struct {
	Source   string
	Cwd      string   // for a relative path in Source
	Dir      string   // absolute; empty for DefaultDir, or for where it already is
	Files    []string // see selectFiles
	Seed     bool     // keep uploading after the download is complete
	Reuse    bool     // continue from files already in Dir instead of refusing
	InfoWait time.Duration

	DefaultDir string
}

// Add starts a download. If the file list isn't known yet it waits up to
// InfoWait for it, so that problems with the selection or the disk are returned
// here; after that they show up in the torrent's status.
//
// Adding a torrent again resumes it, adds Files to the selection, and turns on
// seeding if asked to.
func (e *Engine) Add(ctx context.Context, o AddOptions) (Status, error) {
	src, err := parseSource(ctx, o.Source, o.Cwd)
	if err != nil {
		return Status{}, err
	}
	spec, err := src.spec()
	if err != nil {
		return Status{}, err
	}
	id := specHash(spec).HexString()

	e.mu.Lock()
	defer e.mu.Unlock()
	it, known := e.items[id]
	if known {
		if err := e.update(it, o); err != nil {
			return Status{}, err
		}
	} else {
		if src.Metainfo == nil {
			src.Metainfo = e.fetched[id]
		}
		it = &item{record: record{
			ID: id, Name: spec.DisplayName, Source: src, Dir: cmp.Or(o.Dir, o.DefaultDir), Patterns: o.Files,
			Seed: o.Seed, Reuse: o.Reuse, AddedAt: time.Now(),
		}}
		e.items[id] = it
	}
	if it.t == nil && !(it.Done && !it.Seed) {
		e.attach(it)
	}
	if t := it.t; t != nil && !it.open {
		e.mu.Unlock()
		timeout := time.NewTimer(o.InfoWait)
		select {
		case <-t.GotInfo():
		case <-t.Closed():
		case <-timeout.C:
		case <-ctx.Done():
		}
		timeout.Stop()
		e.mu.Lock()
		e.openIfReady(it)
	}
	if e.items[id] != it {
		return Status{}, errors.New("the torrent was removed while it was being added")
	}
	if it.Error != "" {
		if !known {
			delete(e.items, id)
			_ = os.Remove(e.recordPath(id))
		}
		return Status{}, errors.New(it.Error)
	}
	e.save(it)
	return e.status(it, false), nil
}

func (e *Engine) update(it *item, o AddOptions) error {
	if o.Dir != "" && o.Dir != it.Dir {
		return fmt.Errorf("already added, saving to %s; remove it first to download it somewhere else", it.Dir)
	}
	if len(o.Files) > 0 && it.files == nil {
		it.Patterns = append(it.Patterns, o.Files...)
	} else if len(o.Files) > 0 {
		more, err := selectFiles(it.files, o.Files)
		if err != nil {
			return err
		}
		all := slices.Concat(it.Selected, more)
		slices.Sort(all)
		if all = slices.Compact(all); len(all) > len(it.Selected) {
			e.detach(it)
			it.Selected, it.Done = all, false
		}
	}
	it.Seed = it.Seed || o.Seed
	it.Reuse = it.Reuse || o.Reuse
	it.Paused, it.Error = false, ""
	return nil
}

// Pause disconnects a torrent, keeping what has been downloaded.
func (e *Engine) Pause(id string) (Status, error) {
	return e.with(id, func(it *item) error {
		if it.Done && !it.Seed {
			return nil
		}
		e.detach(it)
		it.Paused = true
		return nil
	})
}

// Resume continues a paused or failed torrent. A finished one whose files are
// gone is downloaded again.
func (e *Engine) Resume(id string) (Status, error) {
	return e.with(id, func(it *item) error {
		it.Paused, it.Error = false, ""
		if it.Done && it.missing() != "" {
			it.Done = false
		}
		if it.t == nil && !(it.Done && !it.Seed) {
			e.attach(it)
			e.openIfReady(it)
		}
		return nil
	})
}

// Remove forgets a torrent, and deletes what it downloaded if deleteFiles is set.
func (e *Engine) Remove(id string, deleteFiles bool) (Status, error) {
	st, err := e.with(id, func(it *item) error {
		e.detach(it)
		if deleteFiles && it.Claimed {
			var paths []string
			for _, f := range it.files {
				if !f.padding {
					paths = append(paths, f.path, f.path+partSuffix)
				}
			}
			if err := removeFiles(it.Dir, paths); err != nil {
				it.Error = err.Error()
				return fmt.Errorf("deleting files: %w", err)
			}
		} else if it.Done {
			e.removeUnselected(it, partSuffix)
		}
		delete(e.items, it.ID)
		return os.Remove(e.recordPath(it.ID))
	})
	if err == nil {
		st.State, st.Summary = Removed, "removed, files kept"
		if deleteFiles {
			st.Summary = "removed, files deleted"
		}
	}
	return st, err
}

// with runs fn on a torrent under the lock and saves the result.
func (e *Engine) with(id string, fn func(*item) error) (Status, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	it, err := e.find(id)
	if err != nil {
		return Status{}, err
	}
	err = fn(it)
	if e.items[it.ID] == it {
		e.save(it)
	}
	return e.status(it, false), err
}

// find looks a torrent up by a unique prefix of its id.
func (e *Engine) find(id string) (*item, error) {
	id = strings.ToLower(strings.TrimSpace(id))
	if it := e.items[id]; it != nil {
		return it, nil
	}
	var found *item
	for key, it := range e.items {
		if len(id) >= 4 && strings.HasPrefix(key, id) {
			if found != nil {
				return nil, fmt.Errorf("more than one torrent id starts with %q", id)
			}
			found = it
		}
	}
	if found == nil {
		return nil, fmt.Errorf("no torrent with id %q", id)
	}
	return found, nil
}

// attach puts a torrent in the client. Its files aren't touched until
// openIfReady.
func (e *Engine) attach(it *item) {
	spec, err := it.Source.spec()
	if err != nil {
		it.Error = err.Error()
		return
	}
	if t, ok := e.cl.Torrent(specHash(spec)); ok {
		t.Drop() // being inspected
	}
	spec.DeferStorageOpen = true
	spec.Storage = e.storage(it.Dir)
	t, _, err := e.cl.AddTorrentSpec(spec)
	if err != nil {
		it.Error = err.Error()
		return
	}
	it.t, it.open, it.checking = t, false, true
	it.down, it.up = meter{}, meter{}
	t.SetOnWriteChunkError(func(err error) {
		e.mu.Lock()
		defer e.mu.Unlock()
		if it.t == t {
			e.fail(it, fmt.Errorf("writing to disk: %w", err))
		}
	})
}

func (e *Engine) detach(it *item) {
	if it.t == nil {
		return
	}
	if it.open {
		it.Completed = it.completed()
		it.Uploaded = it.uploaded()
	}
	it.t.Drop()
	it.t, it.open = nil, false
}

func (e *Engine) fail(it *item, err error) {
	e.cfg.Logger.Error("torrent failed", "id", it.ID, "err", err)
	e.detach(it)
	it.Error = err.Error()
	e.save(it)
}

// openIfReady starts the actual download once the file list is known.
func (e *Engine) openIfReady(it *item) {
	if it.t == nil || it.open || it.t.Info() == nil {
		return
	}
	if err := e.openStorage(it); err != nil {
		e.fail(it, err)
		return
	}
	it.open = true
	e.save(it)
}

func (e *Engine) openStorage(it *item) error {
	if it.Source.Metainfo == nil {
		it.Source.Metainfo = encodeMetainfo(it.t)
	}
	if err := it.learnFiles(); err != nil {
		return err
	}
	if it.Selected == nil {
		sel, err := selectFiles(it.files, it.Patterns)
		if err != nil {
			return err
		}
		it.Selected, it.Patterns = sel, nil
	}
	if f := it.missing(); it.Done && f != "" {
		return fmt.Errorf("%s is no longer in %s; resume to download it again", f, it.Dir)
	}
	if it.Done {
		// Only seeding what is there: nothing to make room for or to request.
		return it.t.OpenStorage(context.Background(), nil)
	}
	if err := os.MkdirAll(it.Dir, 0o755); err != nil {
		return err
	}
	if !it.Claimed && it.Reuse {
		// Whatever is already there gets verified, so it has to be completed too.
		for i, f := range it.files {
			if !f.padding && !slices.Contains(it.Selected, i) && exists(filepath.Join(it.Dir, f.path)) {
				it.Selected = append(it.Selected, i)
			}
		}
		slices.Sort(it.Selected)
	}
	if err := checkSpace(it.Dir, it.files, it.Selected); err != nil {
		return err
	}
	if !it.Claimed {
		if err := e.claim(it); err != nil {
			return err
		}
	}
	if err := reopenNeighbours(it.Dir, it.files); err != nil {
		return err
	}
	if err := it.t.OpenStorage(context.Background(), nil); err != nil {
		return err
	}
	files := it.t.Files()
	for _, i := range it.Selected {
		files[i].Download()
	}
	return nil
}

// claim makes sure we don't overwrite files that were there before us. The
// storage layer would: it takes any file at the right path to be its own.
func (e *Engine) claim(it *item) error {
	ours := map[string]bool{}
	for _, f := range it.files {
		ours[strings.ToLower(filepath.Join(it.Dir, f.path))] = true
	}
	for _, other := range e.items {
		for _, f := range other.files {
			if other != it && other.Claimed && !f.padding && ours[strings.ToLower(filepath.Join(other.Dir, f.path))] {
				return fmt.Errorf("%q would be overwritten: torrent %s (%s) saves to the same path", f.path, other.ID[:8], other.Name)
			}
		}
	}
	if found := existing(it.Dir, it.files); len(found) > 0 && !it.Reuse {
		more := ""
		if len(found) > 1 {
			more = fmt.Sprintf(" and %d more", len(found)-1)
		}
		return fmt.Errorf("%q%s already in %s; choose another directory, or ask to reuse existing files if they are from this torrent", found[0], more, it.Dir)
	}
	for _, f := range it.files {
		if err := markUnverified(it.Dir, f); err != nil {
			return err
		}
	}
	it.Claimed = true
	return nil
}

// run applies everything that happens on its own: file lists arriving, downloads
// finishing, and speed measurement.
func (e *Engine) run() {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-e.stop:
			return
		case now := <-tick.C:
			e.mu.Lock()
			for _, it := range e.items {
				e.openIfReady(it)
				if it.open {
					e.advance(it, now)
				}
			}
			e.mu.Unlock()
		}
	}
}

func (e *Engine) advance(it *item, now time.Time) {
	stats := it.t.Stats()
	it.down.update(now, stats.BytesReadUsefulData.Int64())
	it.up.update(now, stats.BytesWrittenData.Int64())
	if it.checking && stats.PiecesQueuedForHash+stats.PiecesHashing == 0 {
		it.checking = false
	}
	if it.Done || !it.finished() {
		return
	}
	it.Done, it.DoneAt = true, now
	it.Completed = it.size()
	if !it.Seed {
		e.detach(it)
		e.removeUnselected(it, "", partSuffix)
	}
	e.save(it)
}

// removeUnselected deletes what was downloaded of files that weren't selected.
// Pieces span file boundaries, so there are fragments of the files next to the
// selected ones, and all of a file that is small enough. Nothing else can be at
// these paths when the download finishes: claim made sure of that.
func (e *Engine) removeUnselected(it *item, suffixes ...string) {
	var paths []string
	for i, f := range it.files {
		if !f.padding && !slices.Contains(it.Selected, i) {
			for _, suffix := range suffixes {
				paths = append(paths, f.path+suffix)
			}
		}
	}
	if err := removeFiles(it.Dir, paths); err != nil {
		e.cfg.Logger.Warn("removing partial files", "id", it.ID, "err", err)
	}
}

func (it *item) learnFiles() error {
	if it.files != nil {
		return nil
	}
	info, err := it.Source.info()
	if err != nil {
		return err
	}
	it.Name = info.BestName()
	it.files = listFiles(info, it.ID)
	return nil
}

func (it *item) size() (n int64) {
	for _, i := range it.Selected {
		n += it.files[i].size
	}
	return
}

func (it *item) completed() (n int64) {
	if !it.open {
		return it.Completed
	}
	files := it.t.Files()
	for _, i := range it.Selected {
		n += files[i].BytesCompleted()
	}
	return
}

func (it *item) uploaded() int64 {
	if !it.open {
		return it.Uploaded
	}
	stats := it.t.Stats()
	return it.Uploaded + stats.BytesWrittenData.Int64()
}

// finished reports whether every selected file is verified and in place.
func (it *item) finished() bool {
	if it.completed() < it.size() {
		return false
	}
	files := it.t.Files()
	for _, i := range it.Selected {
		for _, p := range files[i].State() {
			if !p.Ok || !p.Complete {
				return false
			}
		}
	}
	return it.missing() == ""
}

// missing returns a selected file that isn't on disk under its final name.
func (it *item) missing() string {
	for _, i := range it.Selected {
		if !exists(filepath.Join(it.Dir, it.files[i].path)) {
			return it.files[i].path
		}
	}
	return ""
}

func encodeMetainfo(t *torrent.Torrent) []byte {
	mi := t.Metainfo()
	var b bytes.Buffer
	if err := mi.Write(&b); err != nil {
		return nil
	}
	return b.Bytes()
}

func (e *Engine) recordPath(id string) string {
	return filepath.Join(e.cfg.StateDir, id+".json")
}

func (e *Engine) save(it *item) {
	b, err := json.Marshal(it.record)
	if err == nil {
		tmp := e.recordPath(it.ID) + ".tmp"
		if err = os.WriteFile(tmp, b, 0o600); err == nil {
			err = os.Rename(tmp, e.recordPath(it.ID))
		}
	}
	if err != nil {
		e.cfg.Logger.Error("saving torrent state", "id", it.ID, "err", err)
	}
}

func (e *Engine) load() error {
	paths, err := filepath.Glob(filepath.Join(e.cfg.StateDir, "*.json"))
	if err != nil {
		return err
	}
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		it := &item{}
		if err := json.Unmarshal(b, &it.record); err != nil || e.recordPath(it.ID) != p {
			e.cfg.Logger.Error("ignoring unreadable torrent state", "path", p, "err", err)
			continue
		}
		if it.Source.Metainfo != nil {
			if err := it.learnFiles(); err != nil {
				e.cfg.Logger.Error("ignoring unreadable torrent state", "path", p, "err", err)
				continue
			}
		}
		e.items[it.ID] = it
		if !it.Paused && it.Error == "" && !(it.Done && !it.Seed) {
			e.attach(it)
		}
	}
	return nil
}

// meter turns a growing byte count into a smoothed rate.
type meter struct {
	last  time.Time
	bytes int64
	rate  float64
}

func (m *meter) update(now time.Time, total int64) {
	if dt := now.Sub(m.last).Seconds(); !m.last.IsZero() && dt > 0 {
		m.rate += 0.3 * (float64(total-m.bytes)/dt - m.rate)
	}
	m.last, m.bytes = now, total
}
