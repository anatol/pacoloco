package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

const (
	// webhookTimeout bounds a single notification attempt. Notifications are
	// fire-and-forget: a slow or unreachable receiver must never hold up the
	// prefetching routine for longer than this.
	webhookTimeout = 10 * time.Second
	// maxWebhookErrors caps how many error strings a payload carries, so a
	// broken mirror cannot produce an unbounded message body.
	maxWebhookErrors = 20
)

// WebhookPackage describes a single package file updated by a prefetch run.
type WebhookPackage struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
	Arch    string `json:"arch"`
	Repo    string `json:"repo"`
	Size    int64  `json:"size"`
}

// PrefetchWebhookPayload is the JSON body POSTed to the configured webhook
// after a prefetch run. Field names are deliberately flat and stable: they
// are meant to be consumed by generic webhook routers (matching on "event"
// and "status", iterating "packages") without any pacoloco-specific parsing.
type PrefetchWebhookPayload struct {
	Event           string           `json:"event"`
	Timestamp       time.Time        `json:"timestamp"`
	Status          string           `json:"status"`
	Updated         int              `json:"updated"`
	Failed          int              `json:"failed"`
	DownloadedBytes int64            `json:"downloaded_bytes"`
	DurationSeconds float64          `json:"duration_seconds"`
	Packages        []WebhookPackage `json:"packages,omitempty"`
	Errors          []string         `json:"errors,omitempty"`
}

// PrefetchRunResult accumulates the outcome of a single prefetch run and is
// the input for the webhook payload.
type PrefetchRunResult struct {
	Status   string
	Packages []WebhookPackage
	Failed   int
	Errors   []string
	Bytes    int64
	Duration time.Duration
}

// newWebhookPackage builds the webhook entry for a successfully downloaded
// package file. The version is recovered from the file name and the size is
// read from the cache; both are best-effort and never fail the run.
func newWebhookPackage(repoName string, fileName string, pkgName string, arch string) WebhookPackage {
	entry := WebhookPackage{Name: pkgName, Arch: arch, Repo: repoName}
	if matches := filenameRegex.FindStringSubmatch(fileName); len(matches) >= 7 {
		entry.Version = matches[2]
	}
	if info, err := os.Stat(filepath.Join(config.CacheDir, "pkgs", repoName, fileName)); err == nil {
		entry.Size = info.Size()
	}
	return entry
}

// sendPrefetchWebhook posts a summary of a completed prefetch run to the
// webhook configured in the config file, if any. Runs that updated nothing
// and hit no errors are not reported, to keep the receiver quiet on days
// without updates. Delivery errors are logged, never fatal.
func sendPrefetchWebhook(result *PrefetchRunResult) {
	if config == nil || config.Webhook == nil || result == nil {
		return
	}
	if result.Status != "error" && len(result.Packages) == 0 && result.Failed == 0 {
		return // nothing happened, stay quiet
	}
	payload := PrefetchWebhookPayload{
		Event:           "prefetch",
		Timestamp:       time.Now(),
		Status:          result.Status,
		Updated:         len(result.Packages),
		Failed:          result.Failed,
		DownloadedBytes: result.Bytes,
		DurationSeconds: result.Duration.Seconds(),
		Packages:        result.Packages,
		Errors:          result.Errors,
	}
	if len(payload.Errors) > maxWebhookErrors {
		payload.Errors = payload.Errors[:maxWebhookErrors]
	}
	if err := postWebhook(payload); err != nil {
		log.Printf("error: webhook notification failed: %v", err)
		return
	}
	log.Printf("Successfully sent the prefetch webhook notification")
}

// postWebhook marshals payload to JSON and POSTs it to the configured URL.
// When a secret is configured, an X-Signature-256 header carrying an
// HMAC-SHA256 of the body (GitHub-style "sha256=<hex>") is added, so the
// receiver can verify the sender.
func postWebhook(payload any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodPost, config.Webhook.URL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if config.UserAgent != "" {
		req.Header.Set("User-Agent", config.UserAgent)
	}
	if config.Webhook.Secret != "" {
		mac := hmac.New(sha256.New, []byte(config.Webhook.Secret))
		mac.Write(body)
		req.Header.Set("X-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	}
	client := &http.Client{Timeout: webhookTimeout}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("webhook %s answered with status %d", config.Webhook.URL, resp.StatusCode)
	}
	return nil
}
