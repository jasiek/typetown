package tz

import (
	"archive/zip"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// Source reads raw TZif files for IANA timezone names at index build time.
type Source struct {
	dir string
	zr  *zip.ReadCloser
	zf  map[string]*zip.File
}

// OpenSource opens a timezone database from path, which may be a zoneinfo
// directory (such as /usr/share/zoneinfo) or a zip archive (such as Go's
// $GOROOT/lib/time/zoneinfo.zip).
//
// When path is empty, OpenSource checks $ZONEINFO, standard system zoneinfo
// directories, a zoneinfo.zip shipped alongside the executable (such as in the
// Windows release archive), and finally $GOROOT/lib/time/zoneinfo.zip.
func OpenSource(path string) (*Source, error) {
	if path != "" {
		return openExplicitSource(path)
	}
	if env := os.Getenv("ZONEINFO"); env != "" {
		return openExplicitSource(env)
	}
	candidates := []string{
		"/usr/share/zoneinfo",
		"/usr/share/lib/zoneinfo",
		"/usr/lib/locale/TZ",
		"/etc/zoneinfo",
	}
	if exe, err := os.Executable(); err == nil && exe != "" {
		candidates = append(candidates, filepath.Join(filepath.Dir(exe), "zoneinfo.zip"))
	}
	if goroot := runtime.GOROOT(); goroot != "" {
		candidates = append(candidates, filepath.Join(goroot, "lib", "time", "zoneinfo.zip"))
	}
	for _, c := range candidates {
		if src, err := openExplicitSource(c); err == nil {
			return src, nil
		}
	}
	return nil, fmt.Errorf("no IANA tzdata found (checked $ZONEINFO, system zoneinfo dirs, zoneinfo.zip beside executable, and $GOROOT/lib/time/zoneinfo.zip)")
}

func openExplicitSource(path string) (*Source, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return &Source{dir: path}, nil
	}
	zr, err := zip.OpenReader(path)
	if err != nil {
		return nil, fmt.Errorf("open tzdata zip %s: %w", path, err)
	}
	zf := make(map[string]*zip.File, len(zr.File))
	for _, f := range zr.File {
		zf[f.Name] = f
	}
	return &Source{zr: zr, zf: zf}, nil
}

// Close releases any underlying archive handle.
func (s *Source) Close() error {
	if s != nil && s.zr != nil {
		err := s.zr.Close()
		s.zr = nil
		s.zf = nil
		return err
	}
	return nil
}

// Load returns the raw TZif bytes for an IANA timezone name (e.g. "Europe/London").
func (s *Source) Load(name string) ([]byte, error) {
	if !validZoneName(name) {
		return nil, fmt.Errorf("invalid timezone name %q", name)
	}
	var data []byte
	var err error
	if s.zr != nil {
		f, ok := s.zf[name]
		if !ok {
			return nil, fmt.Errorf("timezone %q not found in tzdata archive", name)
		}
		rc, err := f.Open()
		if err != nil {
			return nil, fmt.Errorf("open timezone %q: %w", name, err)
		}
		data, err = io.ReadAll(rc)
		rc.Close()
		if err != nil {
			return nil, fmt.Errorf("read timezone %q: %w", name, err)
		}
	} else {
		p := filepath.Join(s.dir, filepath.FromSlash(name))
		data, err = os.ReadFile(p)
		if err != nil {
			return nil, fmt.Errorf("read timezone %q: %w", name, err)
		}
	}
	if len(data) < tzifHeaderLen || string(data[:4]) != tzifMagic {
		return nil, fmt.Errorf("timezone %q is not a valid TZif file", name)
	}
	return data, nil
}

// validZoneName rejects empty names, path traversal, and non-relative paths.
func validZoneName(name string) bool {
	if name == "" || name[0] == '/' || strings.ContainsRune(name, 0) || strings.Contains(name, "\\") {
		return false
	}
	for _, part := range strings.Split(name, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}
