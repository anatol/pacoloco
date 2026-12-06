package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestParallelDownload(t *testing.T) {
	// Setup an upstream repo
	handler := func(w http.ResponseWriter, r *http.Request) {
		out := fmt.Sprintf("This is a sample content for %s", r.URL.Path)

		w.Header().Add("Last-Modified", time.Now().Format(http.TimeFormat))
		w.Header().Add("Content-Length", strconv.Itoa(len(out)))

		time.Sleep(time.Second) // simulate a slow network
		w.Write([]byte(out))
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/myrepo/", handler)

	srv := &http.Server{Addr: ":0", Handler: mux}
	ln, err := net.Listen("tcp", srv.Addr)
	require.NoError(t, err)
	go srv.Serve(ln)
	defer srv.Shutdown(context.Background())

	// setup a pacoloco proxy
	testPacolocoDir, err := os.MkdirTemp(os.TempDir(), "*-pacoloco-repo")
	require.NoError(t, err)
	defer os.RemoveAll(testPacolocoDir)

	repo := &Repo{
		URL: fmt.Sprintf("http://localhost:%d/myrepo", ln.Addr().(*net.TCPAddr).Port),
	}

	config = &Config{
		CacheDir:        testPacolocoDir,
		Port:            -1,
		PurgeFilesAfter: -1,
		DownloadTimeout: 999,
		Repos:           map[string]*Repo{"up": repo},
	}

	files := []string{
		"foobar-3.3.6-7-x86_64.pkg.tar.zst",
		"bar-222.pkg.tar.zst",
		"linux-5.19.pkg.tar.zst",
		"hello-5.19.pkg.tar.zst",
		"gcc-3.pkg.tar.zst",
	}

	const num = 300
	counter := sync.WaitGroup{}
	counter.Add(num)

	for range num {
		go func() {
			defer counter.Done()

			f := files[rand.Int()%len(files)]
			content := "This is a sample content for /myrepo/" + f

			req := httptest.NewRequest(http.MethodGet, "/repo/up/"+f, nil)

			// half of requests will have a byte-range set
			if rand.Int()%2 == 0 {
				start := rand.Int() % (len(content) - 5)
				end := start + rand.Int()%(len(content)-start-1) + 1

				content = content[start : end+1]
				req.Header.Add("Range", fmt.Sprintf("bytes=%d-%d", start, end))
			}

			w := httptest.NewRecorder()
			require.NoError(t, handleRequest(w, req))
			res := w.Result()
			defer res.Body.Close()
			data, err := io.ReadAll(res.Body)
			require.NoError(t, err)
			require.Equal(t, content, string(data))
		}()
	}

	// goroutine for randomly dropping cache files

	counter.Wait()
}

func TestDownloadTimeout(t *testing.T) {
	handler := func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(3 * time.Second) // delay longer than timeout
		w.Write([]byte("delayed response"))
	}
	mirror := httptest.NewServer(http.HandlerFunc(handler))
	defer mirror.Close()

	testDir := t.TempDir()

	config = &Config{
		CacheDir:        testDir,
		Port:            -1,
		DownloadTimeout: 1, // 1 second timeout
		Repos: map[string]*Repo{
			"timeout-repo": {URL: mirror.URL},
		},
	}

	req := httptest.NewRequest(http.MethodGet, "/repo/timeout-repo/test-1-1-any.pkg.tar.zst", nil)
	w := httptest.NewRecorder()
	err := handleRequest(w, req)
	require.Error(t, err)
}

func TestDownloadBadStatusCode(t *testing.T) {
	handler := func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}
	mirror := httptest.NewServer(http.HandlerFunc(handler))
	defer mirror.Close()

	testDir := t.TempDir()

	config = &Config{
		CacheDir:        testDir,
		Port:            -1,
		DownloadTimeout: 10,
		Repos: map[string]*Repo{
			"bad-repo": {URL: mirror.URL},
		},
	}

	req := httptest.NewRequest(http.MethodGet, "/repo/bad-repo/test-1-1-any.pkg.tar.zst", nil)
	w := httptest.NewRecorder()
	err := handleRequest(w, req)
	require.Error(t, err)
}

func TestDownloadNotModified(t *testing.T) {
	handler := func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotModified)
	}
	mirror := httptest.NewServer(http.HandlerFunc(handler))
	defer mirror.Close()

	testDir := t.TempDir()

	config = &Config{
		CacheDir:        testDir,
		Port:            -1,
		DownloadTimeout: 10,
		Repos: map[string]*Repo{
			"notmod-repo": {URL: mirror.URL},
		},
	}

	// Create a cached file so the downloader sends If-Modified-Since
	cachePath := testDir + "/pkgs/notmod-repo"
	require.NoError(t, os.MkdirAll(cachePath, os.ModePerm))
	require.NoError(t, os.WriteFile(cachePath+"/test.db", []byte("cached"), os.ModePerm))

	req := httptest.NewRequest(http.MethodGet, "/repo/notmod-repo/test.db", nil)
	w := httptest.NewRecorder()
	err := handleRequest(w, req)
	require.NoError(t, err)
	// Should serve from cache (304 means use cached version)
	require.Equal(t, http.StatusOK, w.Code)
}

// TestCachedDatabaseServedWhileUpstreamStalls is a regression test for a slow
// local sync: revalidating a cached .db used to block until the upstream
// request timed out, even though pacman gives up after ten seconds without
// receiving data. A cached copy should be returned after the short grace
// period while the same Downloader continues its background refresh.
func TestCachedDatabaseServedWhileUpstreamStalls(t *testing.T) {
	oldContent := "cached database"
	newContent := "refreshed database"
	requestStarted := make(chan struct{})
	releaseUpstream := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseUpstream) }) }
	t.Cleanup(release)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(requestStarted)
		<-releaseUpstream // stall before headers, as a slow or unreachable mirror can
		w.Header().Set("Content-Length", strconv.Itoa(len(newContent)))
		w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
		_, _ = w.Write([]byte(newContent))
	}))
	defer upstream.Close()

	oldTimeout := cacheRevalidationTimeout
	cacheRevalidationTimeout = 50 * time.Millisecond
	defer func() { cacheRevalidationTimeout = oldTimeout }()

	cacheDir := t.TempDir()
	cacheFile := filepath.Join(cacheDir, "pkgs", "stale-repo", "core.db")
	require.NoError(t, os.MkdirAll(filepath.Dir(cacheFile), 0o755))
	require.NoError(t, os.WriteFile(cacheFile, []byte(oldContent), 0o644))
	config = &Config{
		CacheDir: cacheDir,
		Repos:    map[string]*Repo{"stale-repo": {URL: upstream.URL}},
	}

	type response struct {
		w   *httptest.ResponseRecorder
		err error
	}
	done := make(chan response, 1)
	go func() {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/repo/stale-repo/core.db", nil)
		done <- response{w: w, err: handleRequest(w, req)}
	}()

	select {
	case <-requestStarted:
	case <-time.After(time.Second):
		t.Fatal("upstream request did not start")
	}

	select {
	case got := <-done:
		require.NoError(t, got.err)
		require.Equal(t, oldContent, got.w.Body.String(), "the stalled revalidation should serve the cached database")
	case <-time.After(time.Second):
		t.Fatal("cached database was not served within the revalidation grace period")
	}

	// Returning stale data must not cancel the shared refresh; when upstream
	// becomes available, its response still replaces the cached database.
	release()
	require.Eventually(t, func() bool {
		data, err := os.ReadFile(cacheFile)
		return err == nil && string(data) == newContent
	}, time.Second, 10*time.Millisecond, "background refresh should update the cache")
}

// TestConcurrentForceCheckRequests is a regression test for a race in the
// Downloader lifecycle: releasing the last reference used to decide on
// cleanup outside downloadersMutex, so a client attaching to the Downloader
// at that moment could read from an already-closed buffer file, and a stale
// cleanup could delete the map entry and buffer file of a freshly created
// Downloader for the same key.
//
// Files that force an upstream check (.db) create a short-lived Downloader
// on every request even when cached, so hammering one such path from many
// goroutines exercises the attach/release window continuously.
func TestConcurrentForceCheckRequests(t *testing.T) {
	content := "pacoloco test db content"
	handler := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
		w.Header().Set("Content-Length", strconv.Itoa(len(content)))
		_, _ = w.Write([]byte(content))
	}
	mirror := httptest.NewServer(http.HandlerFunc(handler))
	defer mirror.Close()

	config = &Config{
		CacheDir:        t.TempDir(),
		Port:            -1,
		DownloadTimeout: 10,
		Repos:           map[string]*Repo{"race-repo": {URL: mirror.URL}},
	}

	const (
		clients           = 32
		requestsPerClient = 64
	)

	errCh := make(chan error, clients)
	var wg sync.WaitGroup
	for range clients {
		wg.Go(func() {
			for range requestsPerClient {
				req := httptest.NewRequest(http.MethodGet, "/repo/race-repo/test.db", nil)
				w := httptest.NewRecorder()
				if err := handleRequest(w, req); err != nil {
					errCh <- fmt.Errorf("handleRequest: %w", err)
					return
				}
				if body := w.Body.String(); body != content {
					errCh <- fmt.Errorf("got body %q, want %q", body, content)
					return
				}
			}
		})
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		require.NoError(t, err)
	}
}

// TestConcurrentDownloadsShareUpstreamRequest verifies the single-flight
// behavior: concurrent clients of one uncached file must share a single
// upstream download and each receive the complete content.
func TestConcurrentDownloadsShareUpstreamRequest(t *testing.T) {
	content := strings.Repeat("pacoloco", 128*1024) // 1 MiB

	var upstreamHits atomic.Int32
	handler := func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
		w.Header().Set("Content-Length", strconv.Itoa(len(content)))
		// Trickle the body so every client attaches while the download
		// is still in flight.
		half := len(content) / 2
		_, _ = w.Write([]byte(content[:half]))
		w.(http.Flusher).Flush()
		time.Sleep(300 * time.Millisecond)
		_, _ = w.Write([]byte(content[half:]))
	}
	mirror := httptest.NewServer(http.HandlerFunc(handler))
	defer mirror.Close()

	config = &Config{
		CacheDir:        t.TempDir(),
		Port:            -1,
		DownloadTimeout: 10,
		Repos:           map[string]*Repo{"flight-repo": {URL: mirror.URL}},
	}

	const clients = 16

	errCh := make(chan error, clients)
	var wg sync.WaitGroup
	for range clients {
		wg.Go(func() {
			req := httptest.NewRequest(http.MethodGet, "/repo/flight-repo/pkg-1-1-any.pkg.tar.zst", nil)
			w := httptest.NewRecorder()
			if err := handleRequest(w, req); err != nil {
				errCh <- fmt.Errorf("handleRequest: %w", err)
				return
			}
			if body := w.Body.String(); body != content {
				errCh <- fmt.Errorf("got %d bytes, want %d", len(body), len(content))
			}
		})
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		require.NoError(t, err)
	}
	require.Equal(t, int32(1), upstreamHits.Load(),
		"concurrent clients must share one upstream download")
}

// TestStalledDownloadAborts is a regression test for a permanent hang: with
// download_timeout unset there was no bound on a silently stalled upstream,
// so the download goroutine blocked forever, the Downloader stayed in the
// downloaders map and every future client of the same file hung in
// cond.Wait. The stall watchdog must abort such transfers: before the
// upstream headers arrive the client gets an error, after them the abort
// surfaces as a truncated body -- but in both cases the request finishes
// and the Downloader is cleaned up.
func TestStalledDownloadAborts(t *testing.T) {
	content := "stalled content that never fully arrives"

	newStallServer := func(t *testing.T, sendPrefix int) *httptest.Server {
		release := make(chan struct{})
		handler := func(w http.ResponseWriter, r *http.Request) {
			if sendPrefix > 0 {
				w.Header().Set("Content-Length", strconv.Itoa(len(content)))
				_, _ = w.Write([]byte(content[:sendPrefix]))
				w.(http.Flusher).Flush()
			}
			<-release // stall forever
		}
		mirror := httptest.NewServer(http.HandlerFunc(handler))
		t.Cleanup(mirror.Close)
		t.Cleanup(func() { close(release) }) // LIFO: runs before mirror.Close
		return mirror
	}

	oldStall := downloadStallTimeout
	downloadStallTimeout = 200 * time.Millisecond
	defer func() { downloadStallTimeout = oldStall }()

	run := func(t *testing.T, mirror *httptest.Server, fileName string) (*httptest.ResponseRecorder, error) {
		config = &Config{
			CacheDir:        t.TempDir(),
			Port:            -1,
			DownloadTimeout: 0, // the dangerous default: no total timeout
			Repos:           map[string]*Repo{"stall-repo": {URL: mirror.URL}},
		}

		w := httptest.NewRecorder()
		done := make(chan error, 1)
		go func() {
			req := httptest.NewRequest(http.MethodGet, "/repo/stall-repo/"+fileName, nil)
			done <- handleRequest(w, req)
		}()

		select {
		case err := <-done:
			return w, err
		case <-time.After(10 * time.Second):
			t.Fatal("request against a stalled upstream hung instead of aborting")
			return nil, nil
		}
	}

	requireDownloadersCleaned := func(t *testing.T) {
		require.Eventually(t, func() bool {
			downloadersMutex.Lock()
			defer downloadersMutex.Unlock()
			return len(downloaders) == 0
		}, time.Second, 10*time.Millisecond, "aborted Downloader must be removed from the map")
	}

	t.Run("stall before headers", func(t *testing.T) {
		_, err := run(t, newStallServer(t, 0), "stalled-1-1-any.pkg.tar.zst")
		require.Error(t, err, "a download stalled before headers must fail")
		requireDownloadersCleaned(t)
	})

	t.Run("stall mid-body", func(t *testing.T) {
		w, err := run(t, newStallServer(t, 8), "midbody-1-1-any.pkg.tar.zst")
		// The response headers were already relayed, so the abort cannot
		// become an HTTP error anymore; it must surface as truncation.
		require.NoError(t, err)
		require.Less(t, w.Body.Len(), len(content), "stalled body must be truncated, not complete")
		requireDownloadersCleaned(t)
	})
}

// TestStallWatchdogResetsBetweenPhases pins the per-phase semantics of the
// stall watchdog: connecting/receiving headers and receiving the first body
// chunk are separate phases, each with its own downloadStallTimeout budget.
// Without the reset after the headers arrive, a server that spends most of
// the budget before the headers and then delivers the body promptly was
// aborted even though no single phase stalled.
func TestStallWatchdogResetsBetweenPhases(t *testing.T) {
	content := "slow but steady wins the race"
	handler := func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(350 * time.Millisecond) // headers arrive late but in time
		w.Header().Set("Content-Length", strconv.Itoa(len(content)))
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		time.Sleep(350 * time.Millisecond) // body arrives late but in time
		_, _ = w.Write([]byte(content))
	}
	mirror := httptest.NewServer(http.HandlerFunc(handler))
	defer mirror.Close()

	oldStall := downloadStallTimeout
	downloadStallTimeout = 500 * time.Millisecond
	defer func() { downloadStallTimeout = oldStall }()

	config = &Config{
		CacheDir:        t.TempDir(),
		Port:            -1,
		DownloadTimeout: 0,
		Repos:           map[string]*Repo{"steady-repo": {URL: mirror.URL}},
	}

	req := httptest.NewRequest(http.MethodGet, "/repo/steady-repo/steady-1-1-any.pkg.tar.zst", nil)
	w := httptest.NewRecorder()
	require.NoError(t, handleRequest(w, req))
	require.Equal(t, content, w.Body.String(),
		"a download making per-phase progress must complete in full")
}

// TestPrefetchAndClientDoNotShareDownloader is a regression test for a
// Downloader key collision: the key did not include the destination path, so
// a prefetch downloading a db into its temporary directory and a client
// downloading the same db into the package cache shared one Downloader --
// and only the creator's destination received the file.
func TestPrefetchAndClientDoNotShareDownloader(t *testing.T) {
	content := "db content for key collision test"
	handler := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(content)))
		w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
		time.Sleep(300 * time.Millisecond) // keep the download in flight
		_, _ = w.Write([]byte(content))
	}
	mirror := httptest.NewServer(http.HandlerFunc(handler))
	defer mirror.Close()

	cacheDir := t.TempDir()
	tmpDBDir := t.TempDir()

	config = &Config{
		CacheDir:        cacheDir,
		Port:            -1,
		DownloadTimeout: 10,
		Repos:           map[string]*Repo{"collide-repo": {URL: mirror.URL}},
	}

	clientDone := make(chan error, 1)
	go func() {
		req := httptest.NewRequest(http.MethodGet, "/repo/collide-repo/core.db", nil)
		w := httptest.NewRecorder()
		clientDone <- handleRequest(w, req)
	}()

	// let the client create its Downloader first, then prefetch the same
	// upstream path into a different destination while it is in flight
	time.Sleep(50 * time.Millisecond)
	require.NoError(t, prefetchRequest("/repo/collide-repo/core.db", tmpDBDir))
	require.NoError(t, <-clientDone)

	clientFile, err := os.ReadFile(filepath.Join(cacheDir, "pkgs", "collide-repo", "core.db"))
	require.NoError(t, err, "client destination must receive the file")
	require.Equal(t, content, string(clientFile))

	prefetchFile, err := os.ReadFile(filepath.Join(tmpDBDir, "core.db"))
	require.NoError(t, err, "prefetch destination must receive the file")
	require.Equal(t, content, string(prefetchFile))
}

func TestParseRequestURLInvalid(t *testing.T) {
	config = &Config{}
	_, err := parseRequestURL("/invalid/path")
	require.Error(t, err)
	require.Contains(t, err.Error(), "does not match expected format")

	_, err = parseRequestURL("")
	require.Error(t, err)

	_, err = parseRequestURL("/repofoo/bar/test.db")
	require.Error(t, err)
}

// TestDownloadSizesUse64Bits pins the >2 GiB size arithmetic that used to
// break on 32-bit platforms (linux/arm): sizes and offsets were plain int,
// so a large package overflowed the reader offset and its Content-Length
// did not survive parsing. The assertions are trivially true on 64-bit
// builds; the 32-bit CI test legs are where they bite -- with the old int
// fields this test does not even compile there (constant overflow).
func TestDownloadSizesUse64Bits(t *testing.T) {
	const huge = int64(3) << 30 // 3 GiB, above MaxInt32

	d := &DownloadReader{downloader: &Downloader{contentLength: huge}}

	pos, err := d.Seek(0, io.SeekEnd)
	require.NoError(t, err)
	require.Equal(t, huge, pos)

	pos, err = d.Seek(huge+1, io.SeekStart)
	require.NoError(t, err)
	require.Equal(t, huge+1, pos)
}

func TestRequestedFile(t *testing.T) {
	config = &Config{}

	data := []struct {
		input, urlPath, key string
	}{
		{"/repo/noPath/foobar-3.3.6-7-x86_64.pkg.tar.zst", "/foobar-3.3.6-7-x86_64.pkg.tar.zst", "noPath/foobar-3.3.6-7-x86_64.pkg.tar.zst->pkgs/noPath/foobar-3.3.6-7-x86_64.pkg.tar.zst"},
		{"/repo/extended/path/bar-222.pkg.tar.zst", "/path/bar-222.pkg.tar.zst", "extended/path/bar-222.pkg.tar.zst->pkgs/extended/bar-222.pkg.tar.zst"},
		{"/repo/upstream/extra/os/x86_64/linux-5.19.pkg.tar.zst", "/extra/os/x86_64/linux-5.19.pkg.tar.zst", "upstream/extra/os/x86_64/linux-5.19.pkg.tar.zst->pkgs/upstream/linux-5.19.pkg.tar.zst"},
	}

	for _, d := range data {
		f, err := parseRequestURL(d.input)
		require.NoError(t, err)
		require.Equal(t, d.urlPath, f.urlPath())
		require.Equal(t, d.key, f.key())
	}
}

// TestSignedDatabaseSignatureIsRefreshed is a regression test for repositories
// that do sign their databases (CachyOS, Chaotic-AUR, ALHP, ...). Skipping the
// .db.sig download outright pinned the cached signature forever while the .db
// next to it kept being refreshed, so pacman eventually verified a new database
// against an old signature and failed the sync with
// "signature from ... is invalid".
func TestSignedDatabaseSignatureIsRefreshed(t *testing.T) {
	const staleSignature = "stale signature"
	const freshSignature = "fresh signature"

	var requested atomic.Int32
	handler := func(w http.ResponseWriter, r *http.Request) {
		requested.Add(1)
		w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
		w.Header().Set("Content-Length", strconv.Itoa(len(freshSignature)))
		_, _ = w.Write([]byte(freshSignature))
	}
	mirror := httptest.NewServer(http.HandlerFunc(handler))
	defer mirror.Close()

	testDir := t.TempDir()
	config = &Config{
		CacheDir:        testDir,
		Port:            -1,
		DownloadTimeout: 10,
		Repos: map[string]*Repo{
			"signed-repo": {URL: mirror.URL},
		},
	}

	// An outdated signature is already cached, as it would be after the
	// upstream published a new database.
	cachePath := filepath.Join(testDir, "pkgs", "signed-repo")
	require.NoError(t, os.MkdirAll(cachePath, os.ModePerm))
	cachedSig := filepath.Join(cachePath, "test.db.sig")
	require.NoError(t, os.WriteFile(cachedSig, []byte(staleSignature), os.ModePerm))
	old := time.Now().Add(-24 * time.Hour)
	require.NoError(t, os.Chtimes(cachedSig, old, old))

	req := httptest.NewRequest(http.MethodGet, "/repo/signed-repo/test.db.sig", nil)
	w := httptest.NewRecorder()
	require.NoError(t, handleRequest(w, req))

	require.Equal(t, int32(1), requested.Load(), "the signature must be re-checked upstream")
	require.Equal(t, freshSignature, w.Body.String(), "the client must not receive the stale signature")

	onDisk, err := os.ReadFile(cachedSig)
	require.NoError(t, err)
	require.Equal(t, freshSignature, string(onDisk), "the cached signature must be updated")
}

// TestMissingDatabaseSignatureIsQuiet covers the Arch Linux case that motivated
// skipping signature downloads: its databases are unsigned, so mirrors answer
// 404 for .db.sig. That is an expected answer and must not be reported as a
// download failure.
func TestMissingDatabaseSignatureIsQuiet(t *testing.T) {
	handler := func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}
	mirror := httptest.NewServer(http.HandlerFunc(handler))
	defer mirror.Close()

	testDir := t.TempDir()
	config = &Config{
		CacheDir:        testDir,
		Port:            -1,
		DownloadTimeout: 10,
		Repos: map[string]*Repo{
			"unsigned-repo": {URL: mirror.URL},
		},
	}

	var logs strings.Builder
	previous := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(previous)

	req := httptest.NewRequest(http.MethodGet, "/repo/unsigned-repo/core.db.sig", nil)
	w := httptest.NewRecorder()
	require.NoError(t, handleRequest(w, req))

	require.Equal(t, http.StatusNotFound, w.Code, "an absent signature stays absent for the client")
	require.NotContains(t, logs.String(), "unable to download file",
		"a missing database signature must not be logged as a download failure")
}

// TestOtherDatabaseNotFoundStillFails pins that only .db.sig gets the quiet
// treatment: a missing database itself is a real error worth reporting.
func TestOtherDatabaseNotFoundStillFails(t *testing.T) {
	handler := func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}
	mirror := httptest.NewServer(http.HandlerFunc(handler))
	defer mirror.Close()

	testDir := t.TempDir()
	config = &Config{
		CacheDir:        testDir,
		Port:            -1,
		DownloadTimeout: 10,
		Repos: map[string]*Repo{
			"missing-db-repo": {URL: mirror.URL},
		},
	}

	req := httptest.NewRequest(http.MethodGet, "/repo/missing-db-repo/core.db", nil)
	w := httptest.NewRecorder()
	require.Error(t, handleRequest(w, req))
}

// TestDownloadWithoutContentLength is a regression test for #174: a file without Content-Length
// upstream must be streamed instead of served as an empty 200, and an upstream failure must show.
func TestDownloadWithoutContentLength(t *testing.T) {
	first := strings.Repeat("a", 64*1024) // larger than net/http's response buffers
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Last-Modified", "Sat, 31 Oct 2026 12:00:00 GMT")
		w.Write([]byte(first))
		w.(http.Flusher).Flush() // headers go out without Content-Length
		if strings.HasSuffix(r.URL.Path, "/broken.pkg.tar.zst") {
			panic(http.ErrAbortHandler) // drop the connection mid-body
		}
		<-release
		w.Write([]byte("rest"))
	}))
	defer mirror.Close()
	defer unblock() // runs first, so a failing test does not hang in mirror.Close
	next := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("complete file"))
		w.(http.Flusher).Flush() // no Content-Length, so only the fix keeps it from being appended to broken.pkg
	}))
	defer next.Close()

	config = &Config{CacheDir: t.TempDir(), DownloadTimeout: 10, Repos: map[string]*Repo{"up": {URLs: []string{mirror.URL, next.URL}}}}
	pacoloco := httptest.NewServer(http.HandlerFunc(pacolocoHandler))
	defer pacoloco.Close()

	resp, err := http.Get(pacoloco.URL + "/repo/up/test-1-1-any.pkg.tar.zst")
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, "Sat, 31 Oct 2026 12:00:00 GMT", resp.Header.Get("Last-Modified"))
	head := make([]byte, len(first)/2) // arrives while the upstream download is still running
	_, err = io.ReadFull(resp.Body, head)
	require.NoError(t, err)
	unblock()
	rest, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, first+"rest", string(head)+string(rest))

	resp, err = http.Get(pacoloco.URL + "/repo/up/broken.pkg.tar.zst")
	require.NoError(t, err)
	defer resp.Body.Close()
	_, err = io.ReadAll(resp.Body)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
}
