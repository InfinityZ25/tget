package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"time"
)

// State is what a torrent is doing.
type State string

const (
	FetchingMetadata State = "fetching_metadata" // looking for peers that have the file list
	Checking         State = "checking"          // hashing data already on disk
	Downloading      State = "downloading"
	Seeding          State = "seeding"
	Completed        State = "completed"
	Paused           State = "paused"
	Failed           State = "error"
	Removed          State = "removed"
)

// Settled reports whether the state won't change without someone acting on it.
func (s State) Settled() bool {
	return s != FetchingMetadata && s != Checking && s != Downloading
}

// File is one file of a torrent.
type File struct {
	Index    int      `json:"index"`
	Path     string   `json:"path"`
	Size     int64    `json:"size_bytes"`
	Selected *bool    `json:"selected,omitempty"`
	Progress *float64 `json:"progress_percent,omitempty"`
}

// Status describes a torrent. Sizes and progress cover the selected files only.
type Status struct {
	ID           string  `json:"id"`
	Name         string  `json:"name"`
	State        State   `json:"state"`
	Summary      string  `json:"summary"`
	Error        string  `json:"error,omitempty"`
	Path         string  `json:"path" jsonschema:"where the files are saved"`
	Progress     float64 `json:"progress_percent"`
	Completed    int64   `json:"completed_bytes"`
	Size         int64   `json:"size_bytes" jsonschema:"0 until the metadata has been fetched"`
	DownloadRate int64   `json:"download_bytes_per_second"`
	UploadRate   int64   `json:"upload_bytes_per_second"`
	Uploaded     int64   `json:"uploaded_bytes"`
	ETA          int64   `json:"eta_seconds,omitempty"`
	Peers        int     `json:"connected_peers"`
	Seeders      int     `json:"connected_seeders"`
	TotalFiles   int     `json:"total_files"`
	Files        []File  `json:"files,omitempty"`
}

// List returns all torrents, oldest first.
func (e *Engine) List() []Status {
	e.mu.Lock()
	defer e.mu.Unlock()
	items := make([]*item, 0, len(e.items))
	for _, it := range e.items {
		items = append(items, it)
	}
	slices.SortFunc(items, func(a, b *item) int {
		return cmp.Or(a.AddedAt.Compare(b.AddedAt), cmp.Compare(a.ID, b.ID))
	})
	out := make([]Status, len(items))
	for i, it := range items {
		out[i] = e.status(it, false)
	}
	return out
}

// Get returns one torrent, including its files.
func (e *Engine) Get(id string) (Status, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	it, err := e.find(id)
	if err != nil {
		return Status{}, err
	}
	return e.status(it, true), nil
}

func (e *Engine) status(it *item, withFiles bool) Status {
	s := Status{
		ID: it.ID, Name: cmp.Or(it.Name, it.ID), State: it.state(), Error: it.Error, Path: it.Dir,
		Size: it.size(), Completed: it.completed(), Uploaded: it.uploaded(), TotalFiles: len(it.files),
	}
	if len(it.files) == 1 {
		s.Path = filepath.Join(it.Dir, it.files[0].path)
	} else if len(it.files) > 1 {
		s.Path = filepath.Join(it.Dir, it.Name)
	}
	if it.Done {
		s.Completed = s.Size
	}
	s.Progress = min(percent(s.Completed, s.Size), 99.9) // not verified yet
	if it.Done {
		s.Progress = 100
	}
	if it.t != nil {
		stats := it.t.Stats()
		s.Peers, s.Seeders = stats.ActivePeers, stats.ConnectedSeeders
		s.DownloadRate, s.UploadRate = int64(it.down.rate), int64(it.up.rate)
		if s.State == Downloading && s.DownloadRate > 0 {
			s.ETA = (s.Size-s.Completed)/s.DownloadRate + 1
		}
	}
	s.Summary = s.summarize()
	if withFiles {
		for i, f := range it.files {
			if f.padding {
				continue
			}
			selected := slices.Contains(it.Selected, i)
			var done float64
			switch {
			case selected && it.Done:
				done = 100
			case selected && it.open:
				done = percent(it.t.Files()[i].BytesCompleted(), f.size)
			}
			out := File{Index: i, Path: f.path, Size: f.size, Selected: &selected}
			if selected && (it.Done || it.open) {
				out.Progress = &done
			}
			s.Files = append(s.Files, out)
		}
	}
	return s
}

func (it *item) state() State {
	switch {
	case it.Error != "":
		return Failed
	case it.Paused:
		return Paused
	case it.Done && it.Seed:
		return Seeding
	case it.Done:
		return Completed
	case it.files == nil || it.Selected == nil:
		return FetchingMetadata
	case it.checking:
		return Checking
	}
	return Downloading
}

func (s Status) summarize() string {
	progress := fmt.Sprintf("%.1f%% of %s", s.Progress, FormatBytes(s.Size))
	switch s.State {
	case Failed:
		return "failed: " + s.Error
	case FetchingMetadata:
		return fmt.Sprintf("looking for the file list, %d peers connected", s.Peers)
	case Completed:
		return "completed, " + FormatBytes(s.Size)
	case Seeding:
		return fmt.Sprintf("completed, %s; seeding at %s/s to %d peers", FormatBytes(s.Size), FormatBytes(s.UploadRate), s.Peers)
	case Downloading:
		out := fmt.Sprintf("%s at %s/s from %d peers", progress, FormatBytes(s.DownloadRate), s.Peers)
		if s.ETA > 0 {
			out += ", " + (time.Duration(s.ETA) * time.Second).String() + " left"
		}
		return out
	}
	return string(s.State) + ", " + progress
}

// percent rounds down to one decimal.
func percent(n, total int64) float64 {
	if total == 0 {
		return 0
	}
	return math.Floor(float64(n)/float64(total)*1000) / 10
}

// Contents is what a torrent would download.
type Contents struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Size       int64  `json:"size_bytes"`
	TotalFiles int    `json:"total_files"`
	Files      []File `json:"files"`
}

// Inspect returns a torrent's file list without downloading or adding it.
func (e *Engine) Inspect(ctx context.Context, src, cwd string, timeout time.Duration) (Contents, error) {
	s, err := parseSource(ctx, src, cwd)
	if err != nil {
		return Contents{}, err
	}
	if s.Metainfo == nil {
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		if s.Metainfo, err = e.fetchMetainfo(ctx, s); err != nil {
			return Contents{}, err
		}
	}
	spec, err := s.spec()
	if err != nil {
		return Contents{}, err
	}
	info, err := s.info()
	if err != nil {
		return Contents{}, err
	}
	out := Contents{ID: specHash(spec).HexString(), Name: info.BestName()}
	for i, f := range listFiles(info, out.ID) {
		if !f.padding {
			out.Files = append(out.Files, File{Index: i, Path: f.path, Size: f.size})
			out.Size += f.size
			out.TotalFiles++
		}
	}
	return out, nil
}

// fetchMetainfo gets the file list of a magnet link from its peers.
func (e *Engine) fetchMetainfo(ctx context.Context, s source) ([]byte, error) {
	spec, err := s.spec()
	if err != nil {
		return nil, err
	}
	id := specHash(spec).HexString()
	for {
		e.mu.Lock()
		if b := e.fetched[id]; b != nil {
			e.mu.Unlock()
			return b, nil
		}
		if it := e.items[id]; it != nil && it.Source.Metainfo != nil {
			b := it.Source.Metainfo
			e.mu.Unlock()
			return b, nil
		}
		// Joins the torrent if it's already in the client.
		spec.DeferStorageOpen = true
		t, _, err := e.cl.AddTorrentSpec(spec)
		e.mu.Unlock()
		if err != nil {
			return nil, err
		}
		select {
		case <-t.GotInfo():
			err = nil
		case <-t.Closed():
			continue // Add took it over, or another Inspect gave up on it
		case <-ctx.Done():
			err = errors.New("no peer sent the file list in time; the torrent may have no active peers, or may just need longer")
		}
		e.mu.Lock()
		if err == nil {
			e.fetched[id] = encodeMetainfo(t)
		}
		if it := e.items[id]; it == nil || it.t != t {
			t.Drop()
		}
		b := e.fetched[id]
		e.mu.Unlock()
		return b, err
	}
}
