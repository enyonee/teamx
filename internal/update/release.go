package update

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path"
	"strings"
	"time"
)

// Repo is the GitHub repository whose releases teamx installs (as install.sh does).
const Repo = "enyonee/teamx"

// maxArchive bounds a downloaded archive; a release archive is about 10 MB.
const maxArchive = 200 << 20

// ReleasesURL is TEAMX_RELEASES_URL (mirrors, tests), else the repository's GitHub releases page.
// <base>/latest redirects to the latest release's tag; <base>/download/<tag>/<file> is an asset.
func ReleasesURL() string {
	if u := os.Getenv("TEAMX_RELEASES_URL"); u != "" {
		return strings.TrimRight(u, "/")
	}
	return "https://github.com/" + Repo + "/releases"
}

// Source reads releases.
type Source struct {
	Base string
	HTTP *http.Client
	// Idle gives up a request that receives no byte for this long (0: IdleTimeout). A slow but
	// moving download is never cut off by it; only the caller's context bounds the whole.
	Idle time.Duration
}

// IdleTimeout is how long a release request may go without receiving a byte.
const IdleTimeout = 30 * time.Second

// ErrIdle marks a request given up because no byte arrived for Source.Idle.
var ErrIdle = errors.New("no data received")

// idleReader resets the idle timer with every read that brings bytes.
type idleReader struct {
	r io.Reader
	t *time.Timer
	d time.Duration
}

func (ir idleReader) Read(p []byte) (int, error) {
	n, err := ir.r.Read(p)
	if n > 0 {
		ir.t.Reset(ir.d)
	}
	return n, err
}

// NewSource returns the configured release source.
func NewSource() Source {
	return Source{Base: ReleasesURL(), HTTP: &http.Client{CheckRedirect: CheckRedirect}}
}

// CheckRedirect follows a redirect only to https, or to plain http on a loopback host (a local
// mirror or test server): a release redirected to plain http elsewhere could be swapped on the
// way. It keeps the default limit of 10 redirects.
func CheckRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	switch req.URL.Scheme {
	case "https":
		return nil
	case "http":
		if loopback(req.URL.Hostname()) {
			return nil
		}
	}
	return fmt.Errorf("redirect to %s refused: only https (or http on this machine) is followed", req.URL.Redacted())
}

func loopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Latest is the tag of the latest release: the last path element of where <base>/latest
// redirects (the method of install.sh; it needs no GitHub API token and has no API rate limit).
func (s Source) Latest(ctx context.Context) (string, error) {
	idle := s.Idle
	if idle <= 0 {
		idle = IdleTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, idle) // a redirect and a page: small
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", s.Base+"/latest", nil)
	if err != nil {
		return "", err
	}
	resp, err := s.HTTP.Do(req)
	if err != nil {
		return "", fmt.Errorf("latest release: %w", err)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return "", fmt.Errorf("latest release: %s answered HTTP %d", s.Base+"/latest", resp.StatusCode)
	}
	tag := path.Base(resp.Request.URL.Path)
	if !Release(tag) {
		return "", fmt.Errorf("latest release: no release tag at %s (got %q)", resp.Request.URL, tag)
	}
	return tag, nil
}

// ArchiveName is the release archive of a system, as the release workflow names it.
func ArchiveName(ver, goos, goarch string) string {
	if goos == "windows" {
		return fmt.Sprintf("teamx_%s_%s_%s.zip", ver, goos, goarch)
	}
	return fmt.Sprintf("teamx_%s_%s_%s.tar.gz", ver, goos, goarch)
}

// BinaryName is the name of the binary inside an archive.
func BinaryName(goos string) string {
	if goos == "windows" {
		return "teamx.exe"
	}
	return "teamx"
}

func (s Source) get(ctx context.Context, url string, limit int64) ([]byte, error) {
	idle := s.Idle
	if idle <= 0 {
		idle = IdleTimeout
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	timer := time.AfterFunc(idle, func() { cancel(fmt.Errorf("%w for %s", ErrIdle, idle)) })
	defer timer.Stop()
	fail := func(err error) error {
		if c := context.Cause(ctx); errors.Is(c, ErrIdle) {
			err = c
		}
		return fmt.Errorf("download %s: %w", url, err)
	}
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.HTTP.Do(req)
	if err != nil {
		return nil, fail(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("download %s: HTTP %d", url, resp.StatusCode)
	}
	timer.Reset(idle)
	b, err := io.ReadAll(io.LimitReader(idleReader{resp.Body, timer, idle}, limit+1))
	if err != nil {
		return nil, fail(err)
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("download %s: larger than %d bytes", url, limit)
	}
	return b, nil
}

// Download fetches the release archive of goos/goarch, checks its sha256 against the release's
// checksums.txt and returns the teamx binary inside it. Any mismatch is an error: nothing of an
// unverified archive is returned.
func (s Source) Download(ctx context.Context, ver, goos, goarch string) ([]byte, error) {
	name := ArchiveName(ver, goos, goarch)
	base := s.Base + "/download/" + ver + "/"
	archive, err := s.get(ctx, base+name, maxArchive)
	if err != nil {
		return nil, err
	}
	sums, err := s.get(ctx, base+"checksums.txt", 1<<20)
	if err != nil {
		return nil, err
	}
	if err := Verify(archive, sums, name); err != nil {
		return nil, err
	}
	return Extract(archive, name, BinaryName(goos))
}

// Verify checks the sha256 of archive against the line of checksums.txt that names it.
func Verify(archive, checksums []byte, name string) error {
	want := ""
	sc := bufio.NewScanner(bytes.NewReader(checksums))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) >= 2 && strings.TrimPrefix(f[1], "*") == name {
			want = strings.ToLower(f[0])
		}
	}
	if want == "" {
		return fmt.Errorf("%s is not listed in checksums.txt", name)
	}
	sum := sha256.Sum256(archive)
	if got := hex.EncodeToString(sum[:]); got != want {
		return fmt.Errorf("sha256 mismatch for %s (expected %s, got %s)", name, want, got)
	}
	return nil
}

// Extract returns the file bin at the top of a .tar.gz or .zip archive.
func Extract(archive []byte, name, bin string) ([]byte, error) {
	if strings.HasSuffix(name, ".zip") {
		zr, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		for _, f := range zr.File {
			if f.Name == bin && f.FileInfo().Mode().IsRegular() {
				rc, err := f.Open()
				if err != nil {
					return nil, err
				}
				defer rc.Close()
				return readBounded(rc, name)
			}
		}
		return nil, fmt.Errorf("%s holds no %s", name, bin)
	}
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("%s holds no %s", name, bin)
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		if strings.TrimPrefix(h.Name, "./") == bin && h.Typeflag == tar.TypeReg {
			return readBounded(tr, name)
		}
	}
}

func readBounded(r io.Reader, name string) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, maxArchive+1))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if len(b) > maxArchive || len(b) == 0 {
		return nil, fmt.Errorf("%s: binary of unexpected size %d", name, len(b))
	}
	return b, nil
}
