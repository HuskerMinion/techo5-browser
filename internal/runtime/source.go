package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

// Alpine is the release the runtime follows.
const (
	AlpineBranch = "v3.24"
	AlpineBase   = "https://dl-cdn.alpinelinux.org/alpine/" + AlpineBranch
	Arch         = "aarch64"
)

// Source provides the bootstrap rootfs tarball, already verified.
type Source interface {
	// Rootfs puts the minirootfs tar.gz in dir and returns its path and file name.
	Rootfs(ctx context.Context, dir string) (path, name string, err error)
}

// The bootstrap: Alpine's aarch64 minirootfs, pinned by name, size and SHA-256. Its apk, musl and
// signing keys are what every package is installed and checked with, so it is trusted only as this
// exact file (checked against Alpine's release signature, Natanael Copa's key 0482D840 22F52DF1
// C4E7CD43 293ACD09 07D9495A, when it was pinned), never as whatever the mirror serves.
const (
	RootfsName   = "alpine-minirootfs-3.24.4-" + Arch + ".tar.gz"
	RootfsSize   = 4029843
	RootfsSHA256 = "4b14c18f7e90a063b61462ea1462a5732c154bf6adad594974fe6487cd98a8de"
)

// HTTPSource downloads from Alpine's CDN.
type HTTPSource struct {
	Base   string // AlpineBase if empty
	Client *http.Client
}

// httpsOnly refuses a redirect away from https.
func httpsOnly(req *http.Request, via []*http.Request) error {
	if req.URL.Scheme != "https" {
		return fmt.Errorf("refused a redirect to %s", req.URL.Redacted())
	}
	if len(via) >= 10 {
		return errors.New("too many redirects")
	}
	return nil
}

func (s HTTPSource) get(ctx context.Context, url string) (io.ReadCloser, error) {
	c := s.Client
	if c == nil {
		c = &http.Client{Timeout: 30 * time.Minute, CheckRedirect: httpsOnly}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("%s: %s", url, resp.Status)
	}
	return resp.Body, nil
}

func (s HTTPSource) Rootfs(ctx context.Context, dir string) (string, string, error) {
	base := s.Base
	if base == "" {
		base = AlpineBase
	}
	body, err := s.get(ctx, base+"/releases/"+Arch+"/"+RootfsName)
	if err != nil {
		return "", "", err
	}
	defer body.Close()
	dst := filepath.Join(dir, RootfsName)
	if err := saveChecked(dst, body, RootfsSize, RootfsSHA256); err != nil {
		os.Remove(dst)
		return "", "", fmt.Errorf("%s: %w", RootfsName, err)
	}
	return dst, RootfsName, nil
}

// saveChecked writes r to dst, which has to be exactly size bytes with that SHA-256.
func saveChecked(dst string, r io.Reader, size int64, sum string) error {
	f, err := os.Create(dst)
	if err != nil {
		return err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(r, size+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	switch {
	case err != nil:
		return err
	case n != size:
		return fmt.Errorf("%d bytes, want %d", n, size)
	case hex.EncodeToString(h.Sum(nil)) != sum:
		return fmt.Errorf("checksum mismatch (got %s, want %s)", hex.EncodeToString(h.Sum(nil)), sum)
	}
	return nil
}
