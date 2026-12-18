//go:build !windows

package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kunchenguid/runner-up/internal/testrun"
)

func overrideRunnerDownload(t *testing.T, baseURL string, stall, overall time.Duration) {
	t.Helper()
	oldURL, oldStall, oldOverall := runnerDownloadURL, runnerDownloadStallTimeout, runnerDownloadTimeout
	runnerDownloadURL = func(name string) string { return baseURL + "/" + name }
	runnerDownloadStallTimeout, runnerDownloadTimeout = stall, overall
	t.Cleanup(func() {
		runnerDownloadURL, runnerDownloadStallTimeout, runnerDownloadTimeout = oldURL, oldStall, oldOverall
	})
}

func pinLinuxArchive(t *testing.T, arch, sum string) {
	t.Helper()
	key := "linux-" + arch
	old, had := runnerSHA256[key]
	runnerSHA256[key] = sum
	t.Cleanup(func() {
		if had {
			runnerSHA256[key] = old
		} else {
			delete(runnerSHA256, key)
		}
	})
}

func truncatedServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		fmt.Fprint(rw, "HTTP/1.1 200 OK\r\nContent-Length: 5000\r\n\r\npartial")
		rw.Flush()
	}))
	t.Cleanup(srv.Close)
	return srv
}

func trickleServer(t *testing.T, step time.Duration) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "1000000")
		fl, _ := w.(http.Flusher)
		for range 50 {
			if _, err := w.Write([]byte("abcdefghij")); err != nil {
				return
			}
			if fl != nil {
				fl.Flush()
			}
			select {
			case <-r.Context().Done():
				return
			case <-time.After(step):
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// Intent (README, "Linux guests on a Mac"): concurrent places share one
// host-side download under lock, mount a clean directory holding only the
// verified archive, reuse it offline on warm hits, and replace a corrupt file.
func TestRunnerLinuxTarballSingleFlightAndCleanShareDir(t *testing.T) {
	arch := runnerArch()
	payload := []byte("stand-in runner archive payload for single-flight test")
	sum := sha256.Sum256(payload)
	pinLinuxArchive(t, arch, hex.EncodeToString(sum[:]))

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		time.Sleep(150 * time.Millisecond)
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.Write(payload)
	}))
	defer srv.Close()
	overrideRunnerDownload(t, srv.URL, 5*time.Second, 10*time.Second)

	stateDir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	const callers = 6
	var wg sync.WaitGroup
	errs := make(chan error, callers)
	dirs := make(chan string, callers)
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if d, err := runnerLinuxTarball(ctx, stateDir, arch); err != nil {
				errs <- err
			} else {
				dirs <- d
			}
		}()
	}
	wg.Wait()
	close(errs)
	close(dirs)
	for err := range errs {
		t.Fatalf("concurrent runnerLinuxTarball failed: %v", err)
	}
	if got := hits.Load(); got != 1 {
		t.Errorf("got %d HTTP downloads for %d concurrent callers, want 1", got, callers)
	}
	shareDir := <-dirs
	entries, err := os.ReadDir(shareDir)
	if err != nil || len(entries) != 1 || entries[0].Name() != runnerTarballName(arch) {
		t.Errorf("mounted cache dir holds %v (err %v), want only %s", entries, err, runnerTarballName(arch))
	}

	if _, err := runnerLinuxTarball(ctx, stateDir, arch); err != nil || hits.Load() != 1 {
		t.Errorf("warm cache hit failed (err=%v, hits=%d)", err, hits.Load())
	}

	os.WriteFile(filepath.Join(shareDir, runnerTarballName(arch)), []byte("corrupt"), 0o644)
	if _, err := runnerLinuxTarball(ctx, stateDir, arch); err != nil || hits.Load() != 2 {
		t.Errorf("corrupt cache recovery failed (err=%v, hits=%d)", err, hits.Load())
	}
}

// Intent: host runner downloads abort quickly on truncated bodies, silent
// stalls, and slow trickles instead of hanging until a place times out.
func TestRunnerDownloadAbortsOnStallTrickleAndTruncation(t *testing.T) {
	arch := runnerArch()
	pinLinuxArchive(t, arch, strings.Repeat("a", 64))

	t.Run("truncation", func(t *testing.T) {
		overrideRunnerDownload(t, truncatedServer(t).URL, 2*time.Second, 5*time.Second)
		if _, err := runnerLinuxTarball(context.Background(), t.TempDir(), arch); err == nil || !strings.Contains(err.Error(), "unexpected EOF") {
			t.Errorf("truncated download returned %v, want unexpected EOF", err)
		}
	})

	t.Run("stall", func(t *testing.T) {
		unblock := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "10000")
			w.Write([]byte("start"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			select {
			case <-r.Context().Done():
			case <-unblock:
			}
		}))
		defer func() { close(unblock); srv.Close() }()
		overrideRunnerDownload(t, srv.URL, 200*time.Millisecond, 5*time.Second)
		start := time.Now()
		if _, err := runnerLinuxTarball(context.Background(), t.TempDir(), arch); err == nil {
			t.Fatal("stalled download succeeded")
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Errorf("stalled download took %s, want ~200ms", elapsed)
		}
	})

	t.Run("trickle", func(t *testing.T) {
		overrideRunnerDownload(t, trickleServer(t, 60*time.Millisecond).URL, 2*time.Second, 350*time.Millisecond)
		start := time.Now()
		if _, err := runnerLinuxTarball(context.Background(), t.TempDir(), arch); err == nil {
			t.Fatal("trickling download succeeded")
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Errorf("trickling download took %s, want ~350ms", elapsed)
		}
	})
}

// Intent (README, "Linux guests on a Mac"): a container guest unpacks a
// verified archive from /opt/runner-up-cache without calling HTTP, refuses a
// corrupt cached file, and bounds fallback HTTP downloads against truncation
// and trickling.
func TestGuestUsesMountedCacheAndHandlesTruncatedAndSlowHTTP(t *testing.T) {
	py := python(t)
	if _, err := exec.LookPath("tar"); err != nil {
		t.Skip("no tar")
	}
	work := t.TempDir()
	release := filepath.Join(work, "release.tar.gz")
	arch := runnerArch()
	pinLinuxArchive(t, arch, standInRunner(t, release))

	dir := standInContainer(t)
	place := containerPlace(t)
	shareDir := filepath.Join(place.StateDir, "cache", "linux-"+arch)
	os.MkdirAll(shareDir, 0o755)
	relBytes, _ := os.ReadFile(release)
	os.WriteFile(filepath.Join(shareDir, runnerTarballName(arch)), relBytes, 0o644)
	args, in, stop := startContainerGuest(t, dir, place)
	stop()
	bootstrap := args[len(args)-1]

	// Cache hit: zero HTTP download, cached tarball stays untouched.
	root := t.TempDir()
	cachedPath := filepath.Join(root, "opt/runner-up-cache", runnerTarballName(arch))
	os.MkdirAll(filepath.Dir(cachedPath), 0o755)
	os.WriteFile(cachedPath, relBytes, 0o644)
	cmd := testrun.Command(t, py, "-I", "-c", guestHarness, root, "/nonexistent", bootstrap)
	cmd.Stdin = strings.NewReader(in)
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "using cached runner") || !strings.Contains(string(out), "Running job: build\nrunner-up guest: the runner ended with 0\n") {
		t.Fatalf("cached guest failed (%v):\n%s", err, out)
	}
	recorded, _ := os.ReadFile(filepath.Join(root, "record"))
	for _, l := range strings.Split(strings.TrimSpace(string(recorded)), "\n") {
		var m map[string]any
		json.Unmarshal([]byte(l), &m)
		if _, downloaded := m["download"]; downloaded {
			t.Errorf("cached guest still called urlopen: %s", l)
		}
	}
	if _, err := os.Stat(cachedPath); err != nil {
		t.Errorf("cached guest removed the cached tarball: %v", err)
	}

	// Corrupt cache file is refused before logging cache hit or running a runner.
	badRoot := t.TempDir()
	badCached := filepath.Join(badRoot, "opt/runner-up-cache", runnerTarballName(arch))
	os.MkdirAll(filepath.Dir(badCached), 0o755)
	os.WriteFile(badCached, append([]byte("bad"), relBytes...), 0o644)
	cmd = testrun.Command(t, py, "-I", "-c", guestHarness, badRoot, release, bootstrap)
	cmd.Stdin = strings.NewReader(in)
	out, err = cmd.CombinedOutput()
	if ExitCode(err) != 1 || !strings.Contains(string(out), "does not match its pin") || strings.Contains(string(out), "using cached runner") {
		t.Errorf("corrupt cache ended with %d:\n%s", ExitCode(err), out)
	}
	if _, err := os.Stat(filepath.Join(badRoot, "home/runner/actions-runner/runner.env")); err == nil {
		t.Error("corrupt cache still ran a runner")
	}

	guestSrc, err := linuxGuest(arch, appleContainerProvider{}.launch(place))
	if err != nil {
		t.Fatal(err)
	}
	guestFile := filepath.Join(work, "guest.py")
	os.WriteFile(guestFile, []byte(guestSrc), 0o600)
	const driver = `import sys
g = {"__name__": "guest"}
exec(compile(open(sys.argv[1]).read(), sys.argv[1], "exec"), g)
g["RUNNER_URL"], g["HOME"], g["CACHE_DIR"] = sys.argv[2:5]
g["DOWNLOAD_STALL_SECONDS"], g["DOWNLOAD_TIMEOUT_SECONDS"] = float(sys.argv[5]), float(sys.argv[6])
try:
    g["prepare"]()
except Exception as e:
    print("failed:", e)
`
	h1 := filepath.Join(work, "h1")
	os.MkdirAll(h1, 0o700)
	out, err = testrun.Command(t, py, "-I", "-c", driver, guestFile, truncatedServer(t).URL+"/runner.tar.gz", h1, filepath.Join(work, "nocache"), "2", "5").CombinedOutput()
	if err != nil || !strings.Contains(string(out), "ended early (7 of 5000 bytes)") {
		t.Errorf("guest truncation gave (%v): %q", err, out)
	}

	h2 := filepath.Join(work, "h2")
	os.MkdirAll(h2, 0o700)
	start := time.Now()
	out, err = testrun.Command(t, py, "-I", "-c", driver, guestFile, trickleServer(t, 100*time.Millisecond).URL+"/runner.tar.gz", h2, filepath.Join(work, "nocache"), "2", "0.5").CombinedOutput()
	if err != nil || !strings.Contains(string(out), "timed out") || time.Since(start) > 3*time.Second {
		t.Errorf("guest trickle gave (%v, %s): %q", err, time.Since(start), out)
	}
}
