package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/InfinityZ25/tget/internal/engine"
)

// config is ~/.tget/config.json. Everything in it is optional.
type config struct {
	DownloadDir    string `json:"download_dir"`
	ListenPort     int    `json:"listen_port"`
	MaxDownloadKiB int    `json:"max_download_kib_per_second"`
	MaxUploadKiB   int    `json:"max_upload_kib_per_second"`
	PortForwarding bool   `json:"port_forwarding"`
	DisableDHT     bool   `json:"disable_dht"`
}

// homeDir is where tget keeps its configuration, state, log and socket.
func homeDir() (string, error) {
	dir, err := engine.ExpandHome("~/.tget")
	if env := os.Getenv("TGET_HOME"); env != "" {
		dir, err = filepath.Abs(env)
	}
	if err == nil && len(socketPath(dir)) > 103 {
		err = fmt.Errorf("the path %s is too long to put a socket in; set TGET_HOME to a shorter one", dir)
	}
	return dir, err
}

func loadConfig(home string) (config, error) {
	c := config{DownloadDir: "~/Downloads/tget", ListenPort: 42069}
	path := filepath.Join(home, "config.json")
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return c, err
	}
	if err == nil {
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&c); err != nil {
			return c, fmt.Errorf("%s: %w", path, err)
		}
	}
	if c.DownloadDir, err = engine.ExpandHome(c.DownloadDir); err != nil {
		return c, err
	}
	if !filepath.IsAbs(c.DownloadDir) {
		return c, fmt.Errorf("%s: download_dir must be an absolute path", path)
	}
	c.DownloadDir = filepath.Clean(c.DownloadDir)
	return c, nil
}
