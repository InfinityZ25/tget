package engine

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/anacrolix/torrent/metainfo"
)

// partSuffix is what the storage layer appends to a file until all of it has
// been downloaded and verified. A file without it is treated as complete.
const partSuffix = ".part"

// file is one entry of a torrent. Its position in the slice is the index the
// user selects it by.
type file struct {
	path       string // relative to the download directory, OS separators
	size       int64
	padding    bool // BEP 47 filler, never stored
	begin, end int  // piece range
}

// listFiles mirrors how the storage layer names files on disk.
func listFiles(info *metainfo.Info, id string) []file {
	var out []file
	for _, fi := range info.UpvertedFiles() {
		var parts []string
		if name := info.BestName(); name != metainfo.NoName {
			parts = append(parts, name)
		}
		p := filepath.Join(append(parts, fi.BestPath()...)...)
		if (p == "" || p == ".") && !info.IsDir() {
			p = id
		}
		out = append(out, file{
			path:    p,
			size:    fi.Length,
			padding: strings.ContainsRune(fi.Attr, 'p'),
			begin:   fi.BeginPieceIndex(info.PieceLength),
			end:     fi.EndPieceIndex(info.PieceLength),
		})
	}
	return out
}

// selectFiles resolves patterns to file indexes. A pattern is an index ("3"),
// an index range ("3-7"), or a case-insensitive glob matched against the file's
// path, its base name, and the directories containing it. No patterns selects
// everything.
func selectFiles(files []file, patterns []string) ([]int, error) {
	picked := map[int]bool{}
	for i, f := range files {
		if len(patterns) == 0 && !f.padding {
			picked[i] = true
		}
	}
	for _, pat := range patterns {
		pat = strings.TrimSpace(pat)
		if lo, hi, ok := parseRange(pat); ok {
			if lo > hi || hi >= len(files) {
				return nil, fmt.Errorf("file %q is out of range: this torrent has files 0-%d", pat, len(files)-1)
			}
			for i := lo; i <= hi; i++ {
				if !files[i].padding {
					picked[i] = true
				}
			}
			continue
		}
		found := false
		for i, f := range files {
			ok, err := matches(f.path, pat)
			if err != nil {
				return nil, fmt.Errorf("bad file pattern %q: %w", pat, err)
			}
			if ok && !f.padding {
				picked[i], found = true, true
			}
		}
		if !found {
			return nil, fmt.Errorf("no file in this torrent matches %q", pat)
		}
	}
	if len(picked) == 0 {
		return nil, errors.New("no files selected")
	}
	out := make([]int, 0, len(picked))
	for i := range picked {
		out = append(out, i)
	}
	slices.Sort(out)
	return out, nil
}

func parseRange(s string) (lo, hi int, ok bool) {
	a, b, isRange := strings.Cut(s, "-")
	if !isRange {
		b = a
	}
	lo, err1 := strconv.Atoi(a)
	hi, err2 := strconv.Atoi(b)
	return lo, hi, err1 == nil && err2 == nil && lo >= 0
}

func matches(name, pattern string) (bool, error) {
	name = strings.ToLower(filepath.ToSlash(name))
	pattern = strings.TrimSuffix(strings.ToLower(pattern), "/")
	if ok, err := path.Match(pattern, path.Base(name)); ok || err != nil {
		return ok, err
	}
	for p := name; p != "."; p = path.Dir(p) {
		if ok, err := path.Match(pattern, p); ok || err != nil {
			return ok, err
		}
	}
	return false, nil
}

func exists(p string) bool {
	_, err := os.Lstat(p)
	return !errors.Is(err, fs.ErrNotExist)
}

// existing returns the files that already have something on disk.
func existing(dir string, files []file) []string {
	var out []string
	for _, f := range files {
		if f.padding {
			continue
		}
		for _, p := range []string{f.path, f.path + partSuffix} {
			if exists(filepath.Join(dir, p)) {
				out = append(out, p)
			}
		}
	}
	return out
}

// markUnverified renames a file back to its .part name so the storage layer
// hashes it instead of trusting it, and renames it again once it checks out.
func markUnverified(dir string, f file) error {
	final := filepath.Join(dir, f.path)
	if f.padding || f.size == 0 || !exists(final) {
		return nil
	}
	if exists(final + partSuffix) {
		return fmt.Errorf("both %q and its %s file exist in %s; delete one of them first", f.path, partSuffix, dir)
	}
	return os.Rename(final, final+partSuffix)
}

// reopenNeighbours prepares for a re-download of files that are gone. Pieces
// span file boundaries, so fetching a missing file also rewrites the edge of the
// files next to it. The storage layer can't do that to a file it considers
// finished, so those go back to being unverified.
func reopenNeighbours(dir string, files []file) error {
	missing := map[int]bool{}
	for _, f := range files {
		final := filepath.Join(dir, f.path)
		if !f.padding && f.size > 0 && !exists(final) && !exists(final+partSuffix) {
			missing[f.begin], missing[f.end-1] = true, true
		}
	}
	for _, f := range files {
		if f.size > 0 && (missing[f.begin] || missing[f.end-1]) {
			if err := markUnverified(dir, f); err != nil {
				return err
			}
		}
	}
	return nil
}

// removeFiles deletes the given relative paths under dir, and then any
// directories that leaves empty. os.Root keeps it from following a symlink out.
func removeFiles(dir string, paths []string) error {
	root, err := os.OpenRoot(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	defer root.Close()
	var errs []error
	parents := map[string]bool{}
	for _, p := range paths {
		if err := root.Remove(p); err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				errs = append(errs, err)
			}
			continue
		}
		for d := filepath.Dir(p); d != "."; d = filepath.Dir(d) {
			parents[d] = true
		}
	}
	dirs := make([]string, 0, len(parents))
	for d := range parents {
		dirs = append(dirs, d)
	}
	// Deepest first. Removing a directory that isn't empty fails, as intended.
	slices.SortFunc(dirs, func(a, b string) int { return len(b) - len(a) })
	for _, d := range dirs {
		_ = root.Remove(d)
	}
	return errors.Join(errs...)
}

// checkSpace fails if the selected files don't fit on the disk.
func checkSpace(dir string, files []file, selected []int) error {
	var need int64
	for _, i := range selected {
		need += files[i].size
		for _, suffix := range []string{"", partSuffix} {
			var st syscall.Stat_t
			if syscall.Stat(filepath.Join(dir, files[i].path+suffix), &st) == nil {
				need -= int64(st.Blocks) * 512 // partial files are sparse
			}
		}
	}
	var fsys syscall.Statfs_t
	if err := syscall.Statfs(dir, &fsys); err != nil {
		return err
	}
	if free := int64(fsys.Bavail) * int64(fsys.Bsize); need > free {
		return fmt.Errorf("not enough disk space in %s: need %s, have %s", dir, FormatBytes(need), FormatBytes(free))
	}
	return nil
}

// FormatBytes renders a size for people.
func FormatBytes(n int64) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	v, unit := float64(n), 0
	for v >= 1024 && unit < 5 {
		v /= 1024
		unit++
	}
	return fmt.Sprintf("%.1f %ciB", v, "?KMGTP"[unit])
}
