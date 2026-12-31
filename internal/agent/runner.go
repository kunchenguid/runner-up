package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
)

// Every place runs this version of GitHub's runner. Its scale sets turn
// updates off, so a newer runner is a change here.
const runnerVersion = "2.338.2"

// runnerSHA256 are the published SHA-256 sums of the runner's Linux and macOS
// release archives, from its release page.
var runnerSHA256 = map[string]string{
	"linux-x64":   "baebf204307bac6193480852732f0aba2ae97b6c5597c244f4d5558390147c40",
	"linux-arm64": "670adb2f268fe21dcbb58b3db0e0aa9d5b3bddfe2c651481336e561ff86de945",
	"osx-x64":     "109fff505a34014a7e8d1acb850c33d404811102f572b8fb9788e2fff013cc49",
	"osx-arm64":   "25a065af409ffa317ab4d5a3b614dd15fc9c40f2172bc1b35a1b1258e919a388",
}

// runnerArchive, when set at build time (-ldflags -X
// github.com/kunchenguid/runner-up/internal/agent.runnerArchive=FILE), is the
// runner archive every place uses instead of the pinned release. Only the
// tests set it, to a stand-in runner.
var runnerArchive string

// runnerWindowsSHA256 are the same for its Windows release archives, by
// architecture.
var runnerWindowsSHA256 = map[string]string{
	"x64":   "a1f17aa987fc8158bc7521d284912267a0d01b7c2c4684b33c86783b5e8221cc",
	"arm64": "0790e3f586c2c5388ed8e293e7cef01bd0e8a2c5c68dd0a628f848b61da4b3a7",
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

// runnerDownload returns the runner release archive name, kept in cacheDir
// and checked against its published sum on every use.
func runnerDownload(ctx context.Context, cacheDir, name, sum string) (string, error) {
	path := filepath.Join(cacheDir, name)
	if got, err := fileSHA256(path); err == nil && got == sum {
		return path, nil
	}
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, runnerURL(name), nil)
	if err != nil {
		return "", err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("download %s: %w", name, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download %s: HTTP %d", name, resp.StatusCode)
	}
	tmp, err := os.CreateTemp(cacheDir, ".runner-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmp, h), resp.Body); err != nil {
		tmp.Close()
		return "", fmt.Errorf("download %s: %w", name, err)
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != sum {
		return "", fmt.Errorf("download %s: its SHA-256 is %s, not the published %s", name, got, sum)
	}
	return path, os.Rename(tmp.Name(), path)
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
