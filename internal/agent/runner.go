package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/kunchenguid/runner-up/internal/lock"
)

// Every place runs this version of GitHub's runner. Its scale sets turn
// updates off, so a newer runner is a change here.
const runnerVersion = "2.338.1"

// runnerSHA256 are the published SHA-256 sums of the runner's Linux and macOS
// release archives, from its release page.
var runnerSHA256 = map[string]string{
	"linux-x64":   "08e9ccb3604d2462c24b5e33604dc30810296ca15cc65f23cffd4317eb144c37",
	"linux-arm64": "475e0c149fd3b611610127b9664ba5bacf5c6928795cc448ab520bb5f324bede",
	"osx-x64":     "f06e329ffe90a2a4bda8b460a20b9e26dcb7525a093bf9b4f89125c72bc1f39e",
	"osx-arm64":   "52c3fb801b931fbd454979bae5ec3443ea3da2c4a1b4c44fa546fb630d61a0a9",
}

// runnerArchive, when set at build time (-ldflags -X
// github.com/kunchenguid/runner-up/internal/agent.runnerArchive=FILE), is the
// runner archive every place uses instead of the pinned release. Only the
// tests set it, to a stand-in runner.
var runnerArchive string

// runnerWindowsSHA256 are the same for its Windows release archives, by
// architecture.
var runnerWindowsSHA256 = map[string]string{
	"x64":   "478f533ac2c349040fbaea7e158f7f7d0235085cf35bc81f661af0c715207ff9",
	"arm64": "424fa096d48a7e082f13025fc5c01048520e39164e720a27130490f2dd86701d",
}

// runnerArch is the runner's name for this machine's architecture.
func runnerArch() string {
	if runtime.GOARCH == "amd64" {
		return "x64"
	}
	return runtime.GOARCH
}

// runnerPlatform names this machine's runner release, such as osx-arm64. A
// tart clone runs the same system and architecture as its Mac.
func runnerPlatform() string {
	system := map[string]string{"darwin": "osx"}[runtime.GOOS]
	if system == "" {
		system = runtime.GOOS
	}
	return system + "-" + runnerArch()
}

// runnerReady says "ok" when a runner release exists for this machine, or
// why not.
func runnerReady() string {
	if _, ok := runnerSHA256[runnerPlatform()]; !ok && runnerArchive == "" {
		return "no runner release for " + runtime.GOOS + "/" + runtime.GOARCH
	}
	return "ok"
}

// runnerTarball returns the runner's release archive for this machine, kept
// in cacheDir after the first download and checked against its published sum
// on every use.
func runnerTarball(ctx context.Context, cacheDir string) (string, error) {
	if runnerArchive != "" {
		return runnerArchive, nil
	}
	platform := runnerPlatform()
	sum, ok := runnerSHA256[platform]
	if !ok {
		return "", fmt.Errorf("no runner release for %s/%s", runtime.GOOS, runtime.GOARCH)
	}
	return runnerDownload(ctx, cacheDir, fmt.Sprintf("actions-runner-%s-%s.tar.gz", platform, runnerVersion), sum)
}

// runnerZip is the same for the runner's Windows release archive.
func runnerZip(ctx context.Context, cacheDir string) (string, error) {
	arch := runnerArch()
	sum, ok := runnerWindowsSHA256[arch]
	if !ok {
		return "", fmt.Errorf("no Windows runner release for %s", runtime.GOARCH)
	}
	return runnerDownload(ctx, cacheDir, runnerZipName(arch), sum)
}

// runnerZipName is the runner's Windows release archive for arch.
func runnerZipName(arch string) string {
	return fmt.Sprintf("actions-runner-win-%s-%s.zip", arch, runnerVersion)
}

// runnerURL is where GitHub publishes the runner's release archive name.
func runnerURL(name string) string {
	return fmt.Sprintf("https://github.com/actions/runner/releases/download/v%s/%s", runnerVersion, name)
}

// runnerTarballName is the runner's Linux release archive for arch.
func runnerTarballName(arch string) string {
	return fmt.Sprintf("actions-runner-linux-%s-%s.tar.gz", arch, runnerVersion)
}

// runnerDownloadURL, runnerDownloadStallTimeout and runnerDownloadTimeout are
// package variables so tests can point host downloads at a local stand-in and
// exercise short timeouts without altering the canonical URL embedded in guests.
var (
	runnerDownloadURL          = runnerURL
	runnerDownloadStallTimeout = 30 * time.Second
	runnerDownloadTimeout      = 4 * time.Minute
)

// runnerLinuxTarball returns a directory holding only the verified Linux
// runner release archive for arch, safe to mount read-only into a container
// guest. Lock and temp files stay in the parent cache directory.
func runnerLinuxTarball(ctx context.Context, stateDir, arch string) (string, error) {
	sum, ok := runnerSHA256["linux-"+arch]
	if !ok {
		return "", fmt.Errorf("no Linux runner release for %s", arch)
	}
	cacheRoot := filepath.Join(stateDir, "cache")
	shareDir := filepath.Join(cacheRoot, "linux-"+arch)
	if abs, err := filepath.Abs(shareDir); err == nil {
		shareDir = abs
	}
	if _, err := runnerDownloadTo(ctx, cacheRoot, shareDir, runnerTarballName(arch), sum); err != nil {
		return "", err
	}
	return shareDir, nil
}

// runnerDownload returns the runner release archive name, kept in cacheDir
// and checked against its published sum on every use.
func runnerDownload(ctx context.Context, cacheDir, name, sum string) (string, error) {
	return runnerDownloadTo(ctx, cacheDir, cacheDir, name, sum)
}

func runnerDownloadTo(ctx context.Context, workDir, destDir, name, sum string) (string, error) {
	path := filepath.Join(destDir, name)
	if got, err := fileSHA256(path); err == nil && got == sum {
		return path, nil
	}
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		return "", err
	}
	if destDir != workDir {
		// Readable by any UID inside a read-only container bind mount; workDir stays 0700.
		if err := os.MkdirAll(destDir, 0o755); err != nil {
			return "", err
		}
	}
	unlock, err := lockCache(ctx, filepath.Join(workDir, name+".lock"))
	if err != nil {
		return "", err
	}
	defer unlock()
	if got, err := fileSHA256(path); err == nil && got == sum {
		return path, nil
	}
	dlCtx, cancel := context.WithTimeout(ctx, runnerDownloadTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(dlCtx, http.MethodGet, runnerDownloadURL(name), nil)
	if err != nil {
		return "", err
	}
	resp, err := runnerHTTPClient().Do(req)
	if err != nil {
		return "", fmt.Errorf("download %s: %w", name, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download %s: HTTP %d", name, resp.StatusCode)
	}
	tmp, err := os.CreateTemp(workDir, ".runner-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), resp.Body)
	if err != nil {
		tmp.Close()
		return "", fmt.Errorf("download %s: %w", name, err)
	}
	if resp.ContentLength >= 0 && n != resp.ContentLength {
		tmp.Close()
		return "", fmt.Errorf("download %s: ended early (%d of %d bytes)", name, n, resp.ContentLength)
	}
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != sum {
		return "", fmt.Errorf("download %s: its SHA-256 is %s, not the published %s", name, got, sum)
	}
	return path, os.Rename(tmp.Name(), path)
}

func lockCache(ctx context.Context, path string) (func(), error) {
	for {
		f, err := lock.Busy(path)
		if err != nil {
			return nil, err
		}
		if f != nil {
			return func() { f.Close() }, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

type deadlineConn struct {
	net.Conn
	readTimeout time.Duration
}

func (c *deadlineConn) Read(p []byte) (int, error) {
	if c.readTimeout > 0 {
		_ = c.Conn.SetReadDeadline(time.Now().Add(c.readTimeout))
	}
	return c.Conn.Read(p)
}

func runnerHTTPClient() *http.Client {
	stall := runnerDownloadStallTimeout
	dialer := &net.Dialer{Timeout: min(15*time.Second, stall), KeepAlive: 15 * time.Second}
	return &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				conn, err := dialer.DialContext(ctx, network, addr)
				if err != nil {
					return nil, err
				}
				return &deadlineConn{Conn: conn, readTimeout: stall}, nil
			},
			TLSHandshakeTimeout:   min(15*time.Second, stall),
			ResponseHeaderTimeout: stall,
			DisableKeepAlives:     true,
			DisableCompression:    true,
		},
	}
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
