package main

import (
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) {
	if os.Getenv("TEST_VERBOSE") != "1" {
		// disable log output
		log.SetOutput(io.Discard)
	}

	os.Exit(m.Run())
}

// TestHandlerStatusCodes verifies that only genuinely missing resources are
// reported as 404: upstream and internal failures used to be masked as 404
// too, which made every production incident look like a missing file. A file
// that every mirror reports as 404 is genuinely missing, so it stays a 404;
// a 404 next to a failing mirror is not conclusive and stays a 500.
func TestHandlerStatusCodes(t *testing.T) {
	status := func(code int) string {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(code)
		}))
		t.Cleanup(s.Close)
		return s.URL
	}
	failing := status(http.StatusInternalServerError)
	missing := status(http.StatusNotFound)
	unavailable := status(http.StatusServiceUnavailable)
	serving := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "4")
		_, _ = w.Write([]byte("data"))
	}))
	t.Cleanup(serving.Close)

	config = &Config{
		CacheDir:        t.TempDir(),
		Port:            -1,
		DownloadTimeout: 10,
		Repos: map[string]*Repo{
			"good-repo":     {URL: failing},
			"missing":       {URL: missing},
			"all-missing":   {URLs: []string{missing, missing}},
			"missing-then":  {URLs: []string{missing, unavailable}},
			"then-missing":  {URLs: []string{unavailable, missing}},
			"missing-found": {URLs: []string{missing, serving.URL}},
		},
	}

	cases := []struct {
		name string
		url  string
		want int
	}{
		{"malformed path", "/repo/", http.StatusNotFound},
		{"unknown repo", "/repo/nope/test-1-1-any.pkg.tar.zst", http.StatusNotFound},
		{"upstream failure", "/repo/good-repo/test-1-1-any.pkg.tar.zst", http.StatusInternalServerError},
		{"upstream 404", "/repo/missing/test-1-1-any.pkg.tar.zst", http.StatusNotFound},
		{"upstream 404 for signature", "/repo/missing/test-1-1-any.pkg.tar.zst.sig", http.StatusNotFound},
		{"upstream 404 for database", "/repo/missing/test.db", http.StatusNotFound},
		{"every mirror 404", "/repo/all-missing/test-1-1-any.pkg.tar.zst", http.StatusNotFound},
		{"404 then outage", "/repo/missing-then/test-1-1-any.pkg.tar.zst", http.StatusInternalServerError},
		{"outage then 404", "/repo/then-missing/test-1-1-any.pkg.tar.zst", http.StatusInternalServerError},
		{"404 then found", "/repo/missing-found/test-1-1-any.pkg.tar.zst", http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			pacolocoHandler(w, httptest.NewRequest(http.MethodGet, tc.url, nil))
			require.Equal(t, tc.want, w.Code)
		})
	}
}

func TestPathMatcher(t *testing.T) {
	pathCheck := func(url string, repoName string, path string, fileName string) {
		matches := pathRegex.FindStringSubmatch(url)
		require.NotNilf(t, matches, "url '%v' does not match regexp", url)
		expected := []string{url, repoName, path, fileName}

		require.Equal(t, expected, matches)
	}

	pathFails := func(url string) {
		matches := pathRegex.FindStringSubmatch(url)
		require.Nil(t, matches)
	}

	pathFails("")
	pathFails("/repofoo/webkit2gtk-2.26.4-1-x86_64.pkg.tar.zst")
	pathFails("repo/foo/webkit2gtk-2.26.4-1-x86_64.pkg.tar.zst")
	pathFails("/repo/webkit2gtk-2.26.4-1-x86_64.pkg.tar.zst")
	pathFails("/webkit2gtk/repo/foo/-2.26.4-1-x86_64.pkg.tar.zst")

	pathCheck("/repo/foo/webkit2gtk-2.26.4-1-x86_64.pkg.tar.zst", "foo", "", "webkit2gtk-2.26.4-1-x86_64.pkg.tar.zst")
	pathCheck("/repo/foo/bar/bazzz/eeee/webkit2x86_64.pkg.tar.zst", "foo", "/bar/bazzz/eeee", "webkit2x86_64.pkg.tar.zst")
}

func TestForceCheckAtServer(t *testing.T) {
	forceCheck := func(name string) {
		require.Truef(t, forceCheckAtServer(name), "File '%v' expected to force check at server", name)
	}
	doNotForceCheck := func(name string) {
		require.Falsef(t, forceCheckAtServer(name), "File '%v' expected to not force check at server", name)
	}

	forceCheck("core.db")
	forceCheck("core.db.sig")
	forceCheck("core.files")

	doNotForceCheck("core.1db")
	doNotForceCheck("core.db.test")
}
