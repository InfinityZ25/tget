package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
)

const maxTorrentFile = 32 << 20

var bareHash = regexp.MustCompile(`^(?i:[0-9a-f]{40}|[a-z2-7]{32})$`)

// source is what a torrent can be started from. At least one field is set.
type source struct {
	Magnet   string `json:"magnet,omitempty"`
	Metainfo []byte `json:"metainfo,omitempty"` // contents of the .torrent file
}

// parseSource accepts a magnet link, a bare info hash, a URL of a .torrent file,
// or a path to one. Relative paths are resolved against cwd.
func parseSource(ctx context.Context, s, cwd string) (source, error) {
	s = strings.TrimSpace(s)
	switch {
	case s == "":
		return source{}, errors.New("no torrent given")
	case bareHash.MatchString(s):
		s = "magnet:?xt=urn:btih:" + s
		fallthrough
	case strings.HasPrefix(strings.ToLower(s), "magnet:"):
		if _, err := torrent.TorrentSpecFromMagnetUri(s); err != nil {
			return source{}, fmt.Errorf("bad magnet link: %w", err)
		}
		return source{Magnet: s}, nil
	case strings.HasPrefix(s, "http://"), strings.HasPrefix(s, "https://"):
		b, err := fetch(ctx, s)
		if err != nil {
			return source{}, fmt.Errorf("downloading .torrent file: %w", err)
		}
		return fromMetainfo(b)
	default:
		p, err := ExpandHome(s)
		if err != nil {
			return source{}, err
		}
		if !filepath.IsAbs(p) {
			p = filepath.Join(cwd, p)
		}
		f, err := os.Open(p)
		if err != nil {
			return source{}, fmt.Errorf("not a magnet link, info hash or URL, and can't be opened as a .torrent file: %w", err)
		}
		defer f.Close()
		b, err := readLimited(f)
		if err != nil {
			return source{}, err
		}
		return fromMetainfo(b)
	}
}

func fromMetainfo(b []byte) (source, error) {
	src := source{Metainfo: b}
	_, err := src.spec()
	if err == nil {
		_, err = src.info()
	}
	if err != nil {
		return source{}, fmt.Errorf("not a valid .torrent file: %w", err)
	}
	return src, nil
}

func fetch(ctx context.Context, url string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("server answered %s", res.Status)
	}
	return readLimited(res.Body)
}

func readLimited(r io.Reader) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, maxTorrentFile+1))
	if err == nil && len(b) > maxTorrentFile {
		err = errors.New("too large to be a .torrent file")
	}
	return b, err
}

// spec combines both forms: the metainfo has the file list, and the magnet link
// may have peers and trackers the metainfo doesn't.
func (s source) spec() (*torrent.TorrentSpec, error) {
	var fromMagnet *torrent.TorrentSpec
	if s.Magnet != "" {
		var err error
		if fromMagnet, err = torrent.TorrentSpecFromMagnetUri(s.Magnet); err != nil {
			return nil, err
		}
		if s.Metainfo == nil {
			return fromMagnet, nil
		}
	}
	mi, err := metainfo.Load(bytes.NewReader(s.Metainfo))
	if err != nil {
		return nil, err
	}
	spec, err := torrent.TorrentSpecFromMetaInfoErr(mi)
	if err != nil {
		return nil, err
	}
	if spec.InfoHash.IsZero() && !spec.InfoHashV2.Ok {
		return nil, errors.New("no file information")
	}
	if fromMagnet != nil {
		spec.PeerAddrs = fromMagnet.PeerAddrs
		spec.Trackers = append(spec.Trackers, fromMagnet.Trackers...)
	}
	return spec, nil
}

func (s source) info() (*metainfo.Info, error) {
	mi, err := metainfo.Load(bytes.NewReader(s.Metainfo))
	if err != nil {
		return nil, err
	}
	info, err := mi.UnmarshalInfo()
	if err != nil {
		return nil, err
	}
	// Everything that follows does arithmetic with these.
	if info.PieceLength <= 0 {
		return nil, errors.New("bad piece length")
	}
	var total int64
	for _, f := range info.UpvertedFiles() {
		if total += f.Length; f.Length < 0 || total < 0 {
			return nil, errors.New("bad file length")
		}
	}
	// In a hybrid torrent only the v1 list has the padding that v1 pieces cover.
	var v1 int64
	for f := range info.UpvertedV1Files() {
		v1 += f.Length
	}
	if info.HasV1() && int64(len(info.Pieces)/20) != (v1+info.PieceLength-1)/info.PieceLength {
		return nil, errors.New("the number of pieces doesn't match the size")
	}
	return &info, nil
}

func specHash(spec *torrent.TorrentSpec) metainfo.Hash {
	if spec.InfoHash.IsZero() {
		return *spec.InfoHashV2.Value.ToShort()
	}
	return spec.InfoHash
}

// ExpandHome resolves a leading ~/.
func ExpandHome(p string) (string, error) {
	if p != "~" && !strings.HasPrefix(p, "~/") {
		return p, nil
	}
	home, err := os.UserHomeDir()
	return filepath.Join(home, strings.TrimPrefix(p, "~")), err
}
