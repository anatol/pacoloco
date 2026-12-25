package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// test that `parseConfig()` can successfully load a webhook section
func TestLoadConfigWithWebhook(t *testing.T) {
	temp := t.TempDir()
	got, err := parseConfig([]byte(`
cache_dir: ` + temp + `
purge_files_after: 2592000 # 3600 * 24 * 30days
download_timeout: 200
port: 9139
prefetch:
  cron: 0 0 3 * * * *
webhook:
  url: http://localhost:8080/hooks/pacoloco
  secret: hunter2
repos:
  archlinux:
    url: http://mirrors.kernel.org/archlinux
`))
	require.NoError(t, err)
	require.NotNil(t, got.Webhook)
	require.Equal(t, "http://localhost:8080/hooks/pacoloco", got.Webhook.URL)
	require.Equal(t, "hunter2", got.Webhook.Secret)
}

// test that the webhook section is rejected when it cannot work
func TestLoadConfigWebhookInvalid(t *testing.T) {
	temp := t.TempDir()
	withoutWebhook := `
cache_dir: ` + temp + `
purge_files_after: 0
download_timeout: 200
port: 9139
repos:
  archlinux:
    url: http://mirrors.kernel.org/archlinux
`
	withPrefetch := withoutWebhook + `
prefetch:
  cron: 0 0 3 * * * *
`
	// a webhook without prefetch would never fire, so it is rejected
	_, err := parseConfig([]byte(withoutWebhook + "webhook:\n  url: http://localhost:9999\n"))
	require.Error(t, err)
	require.Contains(t, err.Error(), "prefetch")
	// the url is mandatory
	_, err = parseConfig([]byte(withPrefetch + "webhook:\n  secret: hunter2\n"))
	require.Error(t, err)
	require.Contains(t, err.Error(), "url")
	// only http(s) endpoints make sense
	_, err = parseConfig([]byte(withPrefetch + "webhook:\n  url: ftp://localhost:9999\n"))
	require.Error(t, err)
	require.Contains(t, err.Error(), "scheme")
	// an unparsable url is rejected too
	_, err = parseConfig([]byte(withPrefetch + "webhook:\n  url: \"http://[::1\"\n"))
	require.Error(t, err)
}

// postWebhook must send the JSON body, the content type and, when a secret
// is configured, a GitHub-style X-Signature-256 header
func TestPostWebhookSigned(t *testing.T) {
	var body []byte
	var header http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var err error
		body, err = io.ReadAll(r.Body)
		require.NoError(t, err)
		header = r.Header.Clone()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	old := config
	config = &Config{CacheDir: t.TempDir(), Webhook: &Webhook{URL: srv.URL, Secret: "s3cret"}}
	defer func() { config = old }()

	payload := PrefetchWebhookPayload{Event: "prefetch", Status: "success", Updated: 1}
	require.NoError(t, postWebhook(payload))

	require.JSONEq(t, `{"event":"prefetch","timestamp":"0001-01-01T00:00:00Z","status":"success","updated":1,"failed":0,"downloaded_bytes":0,"duration_seconds":0}`, string(body))
	require.Equal(t, "application/json", header.Get("Content-Type"))

	mac := hmac.New(sha256.New, []byte("s3cret"))
	mac.Write(body)
	require.Equal(t, "sha256="+hex.EncodeToString(mac.Sum(nil)), header.Get("X-Signature-256"))
}

// without a secret no signature header must be sent
func TestPostWebhookUnsigned(t *testing.T) {
	var header http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header = r.Header.Clone()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	old := config
	config = &Config{CacheDir: t.TempDir(), Webhook: &Webhook{URL: srv.URL}}
	defer func() { config = old }()

	require.NoError(t, postWebhook(PrefetchWebhookPayload{Event: "prefetch"}))
	require.Empty(t, header.Get("X-Signature-256"))
}

// a non-2xx answer from the receiver is an error, but never panics
func TestPostWebhookBadStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	old := config
	config = &Config{CacheDir: t.TempDir(), Webhook: &Webhook{URL: srv.URL}}
	defer func() { config = old }()

	err := postWebhook(PrefetchWebhookPayload{Event: "prefetch"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "500")
}

// newWebhookPackage must recover the version from the file name and the size
// from the cache; missing files must not fail the run
func TestNewWebhookPackage(t *testing.T) {
	tmpDir := t.TempDir()
	old := config
	config = &Config{CacheDir: tmpDir}
	defer func() { config = old }()

	fileName := "linux-6.18.arch-1-x86_64.pkg.tar.zst"
	pkgDir := filepath.Join(tmpDir, "pkgs", "archlinux")
	require.NoError(t, os.MkdirAll(pkgDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(pkgDir, fileName), []byte("0123456789"), 0o644))

	entry := newWebhookPackage("archlinux", fileName, "linux", "x86_64")
	require.Equal(t, WebhookPackage{Name: "linux", Version: "6.18.arch-1", Arch: "x86_64", Repo: "archlinux", Size: 10}, entry)

	// a package which is not in the cache anymore still gets reported, with size 0
	entry = newWebhookPackage("archlinux", "vim-9.2.0000-1-x86_64.pkg.tar.zst", "vim", "x86_64")
	require.Equal(t, WebhookPackage{Name: "vim", Version: "9.2.0000-1", Arch: "x86_64", Repo: "archlinux", Size: 0}, entry)
}

// runs which updated nothing and hit no errors must not notify anybody
func TestSendPrefetchWebhookQuiet(t *testing.T) {
	testSetupHelper(t)
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	config.Webhook = &Webhook{URL: srv.URL}

	sendPrefetchWebhook(&PrefetchRunResult{Status: "success"})
	sendPrefetchWebhook(nil)
	require.Zero(t, atomic.LoadInt32(&hits))
}

// the full payload of a run with updates and a failure must reach the receiver
func TestSendPrefetchWebhookPayload(t *testing.T) {
	testSetupHelper(t)
	var body []byte
	var header http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var err error
		body, err = io.ReadAll(r.Body)
		require.NoError(t, err)
		header = r.Header.Clone()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	config.Webhook = &Webhook{URL: srv.URL, Secret: "s3cret"}

	result := &PrefetchRunResult{
		Status: "error",
		Packages: []WebhookPackage{
			{Name: "linux", Version: "6.18.arch-1", Arch: "x86_64", Repo: "archlinux", Size: 100},
			{Name: "vim", Version: "9.2.0000-1", Arch: "x86_64", Repo: "archlinux", Size: 200},
		},
		Failed:   1,
		Errors:   []string{"Failed to prefetch package at http://mirror/pkg.tar.zst because boom"},
		Bytes:    300,
		Duration: 1250 * time.Millisecond,
	}
	sendPrefetchWebhook(result)

	require.NotEmpty(t, body)
	var payload PrefetchWebhookPayload
	require.NoError(t, json.Unmarshal(body, &payload))
	require.Equal(t, "prefetch", payload.Event)
	require.Equal(t, "error", payload.Status)
	require.Equal(t, 2, payload.Updated)
	require.Equal(t, 1, payload.Failed)
	require.Equal(t, int64(300), payload.DownloadedBytes)
	require.InDelta(t, 1.25, payload.DurationSeconds, 0.001)
	require.Len(t, payload.Packages, 2)
	require.Equal(t, "linux", payload.Packages[0].Name)
	require.Equal(t, "6.18.arch-1", payload.Packages[0].Version)
	require.Equal(t, "Failed to prefetch package at http://mirror/pkg.tar.zst because boom", payload.Errors[0])
	require.False(t, payload.Timestamp.IsZero())

	mac := hmac.New(sha256.New, []byte("s3cret"))
	mac.Write(body)
	require.Equal(t, "sha256="+hex.EncodeToString(mac.Sum(nil)), header.Get("X-Signature-256"))
}

// a run with too many errors must have its payload capped
func TestSendPrefetchWebhookErrorCap(t *testing.T) {
	testSetupHelper(t)
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var err error
		body, err = io.ReadAll(r.Body)
		require.NoError(t, err)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	config.Webhook = &Webhook{URL: srv.URL}

	var errors []string
	for i := 0; i < maxWebhookErrors+5; i++ {
		errors = append(errors, "boom")
	}
	sendPrefetchWebhook(&PrefetchRunResult{Status: "error", Failed: 1, Errors: errors})

	var payload PrefetchWebhookPayload
	require.NoError(t, json.Unmarshal(body, &payload))
	require.Len(t, payload.Errors, maxWebhookErrors)
}
