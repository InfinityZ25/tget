// Package seedtest runs a BitTorrent seeder on the loopback interface for tests.
package seedtest

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
	"golang.org/x/time/rate"
)

const pieceLength = 32 << 10

// Torrent is something to download, with a seeder already running.
type Torrent struct {
	Magnet      string
	TorrentFile string            // path of the .torrent file; it names no peers
	Files       map[string][]byte // by path, including the torrent's name
}

// Random returns n bytes that differ for each seed.
func Random(seed uint64, n int) []byte {
	r := rand.New(rand.NewPCG(seed, 0))
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(r.Uint32())
	}
	return b
}

// Start seeds the files as a torrent with the given name, uploading at most
// bytesPerSecond if that isn't 0.
func Start(t *testing.T, name string, files map[string][]byte, bytesPerSecond int) Torrent {
	t.Helper()
	dir := t.TempDir()
	out := Torrent{Files: map[string][]byte{}}
	for p, data := range files {
		full := filepath.Join(dir, name, p)
		must(t, os.MkdirAll(filepath.Dir(full), 0o755))
		must(t, os.WriteFile(full, data, 0o644))
		out.Files[filepath.Join(name, p)] = data
	}
	info := metainfo.Info{PieceLength: pieceLength}
	must(t, info.BuildFromFilePath(filepath.Join(dir, name)))
	infoBytes, err := bencode.Marshal(info)
	must(t, err)
	mi := metainfo.MetaInfo{InfoBytes: infoBytes}
	var b bytes.Buffer
	must(t, mi.Write(&b))
	out.TorrentFile = filepath.Join(dir, "test.torrent")
	must(t, os.WriteFile(out.TorrentFile, b.Bytes(), 0o644))

	cfg := torrent.NewDefaultClientConfig()
	cfg.ListenHost = func(string) string { return "127.0.0.1" }
	cfg.ListenPort = 0
	cfg.DisableIPv6 = true
	cfg.NoDHT = true
	cfg.DisableTrackers = true
	cfg.NoDefaultPortForwarding = true
	cfg.Seed = true
	if bytesPerSecond > 0 {
		cfg.UploadRateLimiter = rate.NewLimiter(rate.Limit(bytesPerSecond), 64<<10)
	}
	cfg.DefaultStorage = storage.NewFileOpts(storage.NewFileClientOpts{
		ClientBaseDir: dir, PieceCompletion: storage.NewMapPieceCompletion(),
	})
	cl, err := torrent.NewClient(cfg)
	must(t, err)
	t.Cleanup(func() { cl.Close() })
	_, err = cl.AddTorrent(&mi)
	must(t, err)
	out.Magnet = fmt.Sprintf("magnet:?xt=urn:btih:%s&x.pe=127.0.0.1:%d", mi.HashInfoBytes().HexString(), cl.LocalPort())
	return out
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
