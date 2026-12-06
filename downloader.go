package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

var (
	downloaders      = make(map[string]*Downloader) // currently active downloaders; the key of the map is urlPath
	downloadersMutex sync.Mutex
)

// downloadStallTimeout aborts a download whose upstream stops making
// progress: connecting, returning the response headers and delivering each
// next chunk of the body must all happen within this window. It bounds how
// long clients can be stuck waiting on a wedged Downloader when
// config.DownloadTimeout is unset (a variable only to allow shortening it
// in tests).
var downloadStallTimeout = time.Minute

// Cached mutable files can be served stale while their background
// revalidation continues. Keep this below pacman's 10-second low-speed
// timeout so a stalled mirror does not make a local sync fail first.
var cacheRevalidationTimeout = 5 * time.Second

// errSignatureNotFound reports that an upstream has no signature for a
// database file. Arch Linux does not sign its repository databases
// (https://wiki.archlinux.org/title/DeveloperWiki:Repo_DB_Signing), so a
// missing .db.sig is an expected answer there rather than a failure, and it
// must not be logged as one. Repositories that do sign their databases
// (CachyOS, Chaotic-AUR, ALHP, ...) answer with the signature and are
// downloaded normally.
var errSignatureNotFound = errors.New("database signature not found upstream")

type Downloader struct {
	key            string // repoName + path + filename
	outputFileName string
	bufferFile     *os.File

	// downloaded metadata
	modificationTime time.Time
	contentLength    int64

	repoName string
	repo     *Repo
	urlPath  string // path + filename

	// usageCount is the number of active users of this Downloader: every
	// client streaming from it plus the download goroutine itself. It is
	// guarded by downloadersMutex: the transition to zero and the removal
	// from downloaders must be atomic with respect to attaching in
	// getDownloader, otherwise a client could attach to a Downloader whose
	// buffer file is already being cleaned up.
	usageCount int

	eventCond             *sync.Cond // sync point for receiving events, such as (error, metadataReceived, dataReceived, done)
	eventError            error
	eventMetadataReceived bool
	eventNotModified      bool
	eventDone             bool
	eventDataReceivedSize int64
}

func (d *Downloader) decrementUsage() {
	downloadersMutex.Lock()
	defer downloadersMutex.Unlock()

	d.usageCount--
	if d.usageCount > 0 {
		return
	}

	// Last user: nobody can attach anymore once the Downloader is removed
	// from the map, so releasing the buffer file here is safe.
	delete(downloaders, d.key)
	_ = d.bufferFile.Close()
	_ = os.Remove(d.bufferFile.Name())
}

func (d *Downloader) download() error {
	urls := d.repo.getUrls()
	if len(urls) == 0 {
		return fmt.Errorf("repo %v has no urls", d.repoName)
	}

	var proxyURL *url.URL
	if d.repo.HttpProxy != "" {
		proxyURL, _ = url.Parse(d.repo.HttpProxy)
	}

	allNotFound := true
	for _, u := range urls {
		err := d.downloadFromUpstream(u, proxyURL)
		if err != nil {
			if errors.Is(err, errSignatureNotFound) {
				// The upstream does not publish a signature for this
				// database. Other mirrors of the same repository will not
				// either, so stop here and stay quiet.
				return nil
			}
			allNotFound = allNotFound && errors.Is(err, errNotFound)
			log.Printf("unable to download file %v: %v", d.key, err)
			if d.eventDataReceivedSize > 0 {
				return err // the next mirror would append its file to the partial one
			}
			continue // try next mirror
		}
		return nil
	}
	if allNotFound {
		return fmt.Errorf("%w: unable to download file %v", errNotFound, d.key)
	}
	return fmt.Errorf("unable to download file %v", d.key)
}

func (d *Downloader) downloadFromUpstream(repoURL string, proxyURL *url.URL) error {
	upstreamURL := repoURL + d.urlPath

	baseCtx := context.Background()
	if config.DownloadTimeout > 0 {
		var cancel context.CancelFunc
		baseCtx, cancel = context.WithTimeout(baseCtx, time.Duration(config.DownloadTimeout)*time.Second)
		defer cancel()
	}

	// The watchdog guards every phase of the transfer: connecting,
	// receiving the response headers and receiving each next chunk of the
	// body must all make progress within downloadStallTimeout, otherwise
	// the request is cancelled. Without it a silently stalled upstream
	// wedges this Downloader forever and every client of the file blocks
	// in cond.Wait; config.DownloadTimeout alone does not help because it
	// only caps the total duration and defaults to unlimited.
	ctx, cancel := context.WithCancel(baseCtx)
	defer cancel()
	watchdog := time.AfterFunc(downloadStallTimeout, cancel)
	defer watchdog.Stop()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, upstreamURL, nil)
	if err != nil {
		return err
	}

	if stat, err := os.Stat(d.outputFileName); err == nil {
		req.Header.Set("If-Modified-Since", stat.ModTime().UTC().Format(http.TimeFormat))
	}

	// golang requests compression for all requests except HEAD
	// some servers return compressed data without Content-Length header info
	// disable compression as it useless for package data
	req.Header.Add("Accept-Encoding", "identity")
	req.Header.Set("User-Agent", config.UserAgent)

	log.Printf("downloading %v", upstreamURL)

	var client *http.Client
	if proxyURL != nil {
		proxy := http.ProxyURL(proxyURL)
		transport := &http.Transport{Proxy: proxy}
		client = &http.Client{Transport: transport}
	} else {
		client = http.DefaultClient
	}

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	// Headers received: give the first body chunk its own full budget.
	watchdog.Reset(downloadStallTimeout)

	downloadedFilesCounter.WithLabelValues(d.repoName, req.Host, strconv.Itoa(resp.StatusCode)).Inc()

	switch resp.StatusCode {
	case http.StatusOK:
		break
	case http.StatusNotModified:
		d.eventCond.L.Lock()
		d.eventNotModified = true
		d.eventCond.Broadcast()
		d.eventCond.L.Unlock()
		// either pacoloco or client has the latest version, no need to redownload it
		return nil
	case http.StatusNotFound:
		// Database signatures are optional: report a missing one as its own
		// error so the caller can stay quiet instead of treating an unsigned
		// repository as a broken mirror.
		if strings.HasSuffix(d.urlPath, ".db.sig") {
			return errSignatureNotFound
		}
		// The mirror positively says the file does not exist. Mark it so the
		// handler can answer 404 once every mirror agrees; a 404 next to a
		// mirror outage stays a 500 because the file may well exist.
		return fmt.Errorf("%w: unable to download url %s, status code is %d", errNotFound, upstreamURL, resp.StatusCode)
	default:
		return fmt.Errorf("unable to download url %s, status code is %d", upstreamURL, resp.StatusCode)
	}

	if lmStr := resp.Header.Get("Last-Modified"); lmStr != "" {
		if lm, err := http.ParseTime(lmStr); err == nil {
			d.modificationTime = lm
		}
	}

	if clStr := resp.Header.Get("Content-Length"); clStr != "" {
		if cl, err := strconv.ParseInt(clStr, 10, 64); err == nil {
			d.contentLength = cl
		}
	}

	d.eventCond.L.Lock()
	d.eventMetadataReceived = true
	d.eventCond.Broadcast()
	d.eventCond.L.Unlock()

	if err := d.copyToBufferFile(resp.Body, func() {
		watchdog.Reset(downloadStallTimeout)
	}); err != nil {
		return err
	}

	if d.contentLength > 0 && d.eventDataReceivedSize != d.contentLength {
		return fmt.Errorf("receiving file %v: Content-Length is %v while received body length is %v", upstreamURL, d.contentLength, d.eventDataReceivedSize)
	}

	if err := os.Rename(d.bufferFile.Name(), d.outputFileName); err != nil {
		return err
	}

	if !d.modificationTime.IsZero() {
		if err := os.Chtimes(d.outputFileName, time.Now(), d.modificationTime); err != nil {
			return err
		}
	}

	cacheSizeGauge.WithLabelValues(d.repoName).Add(float64(d.contentLength))
	cachePackageGauge.WithLabelValues(d.repoName).Inc()

	return nil
}

// copyToBufferFile streams the response body into the buffer file, calling
// keepalive after every received chunk so the caller's stall watchdog knows
// the transfer is making progress.
func (d *Downloader) copyToBufferFile(in io.ReadCloser, keepalive func()) error {
	out := d.bufferFile
	buff := make([]byte, 1024*1024)

	for {
		n, err := in.Read(buff)
		if n > 0 {
			if _, err2 := out.Write(buff[:n]); err2 != nil {
				return err2
			}
			// progress means the chunk is both received and persisted
			keepalive()

			d.eventCond.L.Lock()
			d.eventDataReceivedSize += int64(n)
			d.eventCond.Broadcast()
			d.eventCond.L.Unlock()
		}

		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func (d *Downloader) waitForCompletion() error {
	d.eventCond.L.Lock()
	for !d.eventDone {
		d.eventCond.Wait()
	}
	d.eventCond.L.Unlock()

	return d.eventError
}

func getDownloadReader(f *RequestedFile) (time.Time, io.ReadSeekCloser, error) {
	d, err := getDownloader(f)
	if err != nil {
		return time.Time{}, nil, err
	}
	if d == nil {
		// use cached file
		return time.Time{}, nil, nil
	}

	// Otherwise wait until the upstream response is usable. A cached mutable
	// file gets a short grace period for revalidation; if the mirror has not
	// produced headers or its first body bytes by then, serve the cached copy
	// while the Downloader keeps refreshing it. Without this fallback a stalled
	// upstream holds pacman's request past its own low-speed timeout even though
	// a complete cached database is available.
	serveStaleOnTimeout := forceCheckAtServer(f.fileName) && f.cachedFileExists()
	var timedOut bool
	var timeout *time.Timer
	if serveStaleOnTimeout {
		timeout = time.AfterFunc(cacheRevalidationTimeout, func() {
			d.eventCond.L.Lock()
			timedOut = true
			d.eventCond.Broadcast()
			d.eventCond.L.Unlock()
		})
		defer timeout.Stop()
	}

	d.eventCond.L.Lock()
	for {
		if d.eventNotModified || d.eventDone {
			break
		}
		if d.eventMetadataReceived && (!serveStaleOnTimeout || d.eventDataReceivedSize > 0) {
			break
		}
		if timedOut && serveStaleOnTimeout && d.eventDataReceivedSize == 0 {
			d.eventCond.L.Unlock()
			if f.cachedFileExists() {
				d.decrementUsage()
				return time.Time{}, nil, nil
			}
			d.eventCond.L.Lock()
		}
		d.eventCond.Wait()
	}
	// Snapshot the completion metadata under the condition lock. The download
	// goroutine may finish as soon as this lock is released; reading these
	// fields afterward races with its final status update.
	eventNotModified := d.eventNotModified
	eventDone := d.eventDone
	eventError := d.eventError
	eventMetadataReceived := d.eventMetadataReceived
	modificationTime := d.modificationTime
	d.eventCond.L.Unlock()

	if eventNotModified {
		// serve file from the local cache
		d.decrementUsage() // usage of 'd' ends here
		return time.Time{}, nil, nil
	}
	if eventDone && eventError != nil && f.cachedFileExists() {
		// A failed revalidation may have received partial response metadata or
		// body bytes. Discard that incomplete response and retain the last known
		// good cache entry rather than sending a corrupt database to pacman.
		d.decrementUsage()
		return time.Time{}, nil, nil
	}

	if eventMetadataReceived {
		r := &DownloadReader{
			downloader: d,
		}

		return modificationTime, r, nil
	}

	// we are done downloading without correctly received metadata, it is an error
	// end 'd' properly
	d.decrementUsage()
	// if cache exists, use that
	if f.cachedFileExists() {
		return time.Time{}, nil, nil
	}
	return time.Time{}, nil, eventError
}

type DownloadReader struct {
	downloader *Downloader
	offset     int64
}

func (d *DownloadReader) Close() error {
	d.downloader.decrementUsage()
	return nil
}

func (d *DownloadReader) Read(p []byte) (int, error) {
	// Snapshot the streaming state under the lock: the download goroutine
	// keeps mutating eventDataReceivedSize (and eventually eventDone)
	// concurrently, so they must not be re-read after unlocking.
	dl := d.downloader
	dl.eventCond.L.Lock()
	for !(dl.eventDataReceivedSize > d.offset || dl.eventDone) {
		dl.eventCond.Wait()
	}
	received := dl.eventDataReceivedSize
	done := dl.eventDone
	doneErr := dl.eventError
	dl.eventCond.L.Unlock()

	if received > d.offset {
		n, err := dl.bufferFile.ReadAt(p, d.offset)
		d.offset += int64(n)
		if err == io.EOF {
			// EOF on the bufferFile does not mean that we are done downloading
			// EOF must be sent only once the download is complete
			err = nil
		}
		return n, err
	} else if done && doneErr != nil {
		return 0, doneErr // the download failed, the data read so far is incomplete
	} else if done {
		return 0, io.EOF
	}

	return 0, fmt.Errorf("unknown read error")
}

func (d *DownloadReader) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekStart:
		d.offset = offset
	case io.SeekCurrent:
		d.offset += offset
	case io.SeekEnd:
		// note that we can call Seek method only after the metadata is received
		d.offset = d.downloader.contentLength
	default:
		return 0, fmt.Errorf("unknown whence parameter: %v", whence)
	}

	return d.offset, nil
}

// getDownloader returns a downloader that represents currently (and asynchronously) downloaded file
// if the function returns nil for downloader and error then it means no download happens and the cached file needs to be serverd.
// the caller of this function must invoke d.decreaseUsageCount() after done dealing with downloader
func getDownloader(f *RequestedFile) (*Downloader, error) {
	forceCheck := forceCheckAtServer(f.fileName)
	if f.cachedFileExists() && !forceCheck {
		return nil, nil
	}

	downloadersMutex.Lock()
	defer downloadersMutex.Unlock()

	// check in case the file was downloaded right before we've got the lock
	if f.cachedFileExists() && !forceCheck {
		return nil, nil
	}

	key := f.key()

	d, ok := downloaders[key]
	if !ok {
		bufferFile, err := os.Create(f.bufferFileName())
		if err != nil {
			return nil, err
		}

		m := &sync.Mutex{}
		cond := sync.NewCond(m)

		d = &Downloader{
			key:            key,
			urlPath:        f.urlPath(),
			outputFileName: f.cachedFilePath,
			bufferFile:     bufferFile,
			repoName:       f.repoName,
			repo:           config.Repos[f.repoName],
			eventCond:      cond,
		}
		d.usageCount++ // one downloader is in use by the caller
		downloaders[key] = d

		d.usageCount++ // one downloader is in use by download() function
		// start downloading the data asynchronously
		go func() {
			err := d.download()
			if err != nil {
				log.Println(err)
			}

			d.eventCond.L.Lock()
			d.eventDone = true
			d.eventError = err
			d.eventCond.Broadcast()
			d.eventCond.L.Unlock()

			d.decrementUsage()
		}()
	} else {
		d.usageCount++
	}

	return d, nil
}

type RequestedFile struct {
	repoName   string
	pathAtRepo string
	fileName   string

	cacheDir       string
	cachedFilePath string
}

func parseRequestURL(urlPath string) (*RequestedFile, error) {
	matches := pathRegex.FindStringSubmatch(urlPath)
	if len(matches) == 0 {
		return nil, fmt.Errorf("input url path '%v' does not match expected format", urlPath)
	}
	repoName := matches[1]
	pathAtRepo := matches[2]
	fileName := matches[3]

	cachePath := filepath.Join(config.CacheDir, "pkgs", repoName)
	cachedFilePath := filepath.Join(cachePath, fileName)

	return &RequestedFile{
		repoName:       repoName,
		pathAtRepo:     pathAtRepo,
		fileName:       fileName,
		cacheDir:       cachePath,
		cachedFilePath: cachedFilePath,
	}, nil
}

func (f *RequestedFile) getRepo() *Repo {
	return config.Repos[f.repoName]
}

// key used for downloaders map; each active Downloader is referenced by its
// key. The destination path is part of the identity: the same upstream path
// can be requested for different destinations at the same time (a client
// filling the package cache while the prefetcher fetches the db into its
// temporary directory), and such downloads must not share a Downloader
// because only the creator's outputFileName receives the downloaded file.
func (f *RequestedFile) key() string {
	return f.repoName + f.urlPath() + "->" + f.cachedFilePath
}

func (f *RequestedFile) urlPath() string {
	return f.pathAtRepo + "/" + f.fileName
}

// mkCacheDir creates cache directory if one does not exist
func (f *RequestedFile) mkCacheDir() error {
	return os.MkdirAll(f.cacheDir, os.ModePerm)
}

func (f *RequestedFile) cachedFileExists() bool {
	_, err := os.Stat(f.cachedFilePath)
	return err == nil
}

// temporary filename used to temporary contain the downloaded data
func (f *RequestedFile) bufferFileName() string {
	return filepath.Join(f.cacheDir, "."+f.fileName)
}

// Suffixes for mutable files. We need to check the files modification date at the server.
var forceCheckFiles = []string{".db", ".db.sig", ".files"}

func forceCheckAtServer(fileName string) bool {
	for _, e := range forceCheckFiles {
		if strings.HasSuffix(fileName, e) {
			return true
		}
	}
	return false
}
