package quark

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/rclone/rclone/backend/quark/api"
	"github.com/rclone/rclone/fs"
	fshash "github.com/rclone/rclone/fs/hash"
)

// uploadPartRetry uploads a single part, retrying re-readable bodies up to 3
// attempts like the reference driver.
func (f *Fs) uploadPartRetry(ctx context.Context, pre api.UpPreResp, mimeType string, partNumber int, size int64, body *bytes.Reader) (string, error) {
	var lastErr error
	for attempt := 1; attempt <= 3; attempt++ {
		if attempt > 1 {
			if _, err := body.Seek(0, io.SeekStart); err != nil {
				return "", err
			}
		}
		etag, err := f.client.UploadPart(ctx, pre, mimeType, partNumber, size, body)
		if err == nil {
			return etag, nil
		}
		lastErr = err
		fs.Debugf(pre.Data.TaskId, "quark: part %d attempt %d failed: %v", partNumber, attempt, err)
		time.Sleep(time.Second)
	}
	return "", lastErr
}

// commitContent registers the content hashes, commits the parts and returns the fid
// the server created for them. It does not settle the name: the caller knows which
// name the upload asked for.
func (f *Fs) commitContent(ctx context.Context, pre api.UpPreResp, md5Sum, sha1Sum string, etags []string) (string, error) {
	finished, created, err := f.client.UploadHash(ctx, pre, md5Sum, sha1Sum)
	if err != nil {
		return "", err
	}
	if finished {
		fs.Debugf(pre.Data.TaskId, "quark: content already present, instant-deduped")
		return created, nil
	}
	if err := f.client.UploadCommit(ctx, pre, etags); err != nil {
		return "", fmt.Errorf("quark: upload commit: %w", err)
	}
	if err := f.client.UploadFinish(ctx, pre); err != nil {
		return "", fmt.Errorf("quark: upload finish: %w", err)
	}
	return pre.Data.Fid, nil
}

// uploadCommit commits the parts of a task and settles the name they were sent under.
func (f *Fs) uploadCommit(ctx context.Context, remote string, size int64, pre api.UpPreResp, md5Sum, sha1Sum string, etags []string) error {
	fid, err := f.commitContent(ctx, pre, md5Sum, sha1Sum, etags)
	if err != nil {
		return err
	}
	return f.settleName(ctx, remote, size, fid)
}

// settleName makes remote hold the entry an upload created. Quark stores it with a suffix
// when the name was taken, and moves the previous entry to the trash, so the name the
// caller asked for ends up free while the bytes sit beside it as "name(1)".
//
// created is the fid an instant upload returned, or empty when the bytes were uploaded.
// The entry appears in the listing a moment after the commit, so the lookup is repeated
// for a short while instead of waiting a fixed second before the first one. Everything
// here runs after the bytes are committed, so no failure can lose an upload.
func (f *Fs) settleName(ctx context.Context, remote string, size int64, created string) error {
	dir, leaf := splitRemote(remote)
	dirID, err := f.resolveDir(ctx, dir)
	if errors.Is(err, fs.ErrorDirNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	name := f.opt.Enc.FromStandardName(leaf)
	page, err := f.waitListing(ctx, dirID, name, size, created)
	if err != nil {
		return err
	}

	current, held := findFile(page, name)
	if held && current.Size == size && (created == "" || created == current.Fid) {
		return nil
	}
	ours, err := f.findCommitted(ctx, dirID, name, size, created, page)
	if err != nil {
		return err
	}
	if ours == "" {
		return nil
	}
	if held && current.Fid != ours {
		if err := f.dropEntry(ctx, dirID, remote, current); err != nil {
			return err
		}
	}
	if err := f.renameCommitted(ctx, ours, name); err != nil {
		return fmt.Errorf("quark: name the committed %q: %w", remote, err)
	}
	f.placeObject(ctx, remote, ours, size)
	return nil
}

// findCommitted returns the fid of the entry an upload created: the fid the server
// named for it, or a suffixed sibling holding size bytes. Only the instant-dedupe
// answer leaves the fid unknown, and then the newest page answers the common case
// while a directory written by many concurrent transfers needs the whole listing,
// because the entry can sit below a hundred newer ones.
func (f *Fs) findCommitted(ctx context.Context, dirID, name string, size int64, created string, page []api.File) (string, error) {
	if created != "" {
		return created, nil
	}
	if fid := findSuffixed(page, name, size); fid != "" {
		return fid, nil
	}
	files, err := f.listDir(ctx, dirID)
	if err != nil {
		return "", err
	}
	return findSuffixed(files, name, size), nil
}

// waitListing returns the first page of a directory once it shows the entry an upload
// created, and the last page read when the wait runs out.
func (f *Fs) waitListing(ctx context.Context, dirID, name string, size int64, created string) ([]api.File, error) {
	deadline := time.Now().Add(visibilityWait)
	for {
		page, _, err := f.client.ListPage(ctx, dirID, 1, lookupPageSize)
		if err != nil {
			return nil, err
		}
		f.mergeDir(dirID, page)
		if entrySettled(page, name, size, created) || time.Now().After(deadline) {
			return page, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(visibilityPoll):
		}
	}
}

// entrySettled reports whether a page shows the bytes an upload committed: the name
// holding size bytes, or the fid an instant upload created.
func entrySettled(page []api.File, name string, size int64, created string) bool {
	if created != "" {
		if _, found := findFid(page, created); found {
			return true
		}
	}
	current, held := findFile(page, name)
	return held && current.Size == size
}

// dropEntry removes the entry an upload replaced.
func (f *Fs) dropEntry(ctx context.Context, dirID, remote string, entry api.File) error {
	if err := f.client.Delete(ctx, entry.Fid); err != nil && !api.IsAlreadyGone(err) {
		return fmt.Errorf("quark: remove the previous %q: %w", remote, err)
	}
	f.dropName(dirID, entry.FileName)
	return nil
}

// findFid returns the entry of a page holding a fid.
func findFid(page []api.File, fid string) (api.File, bool) {
	for _, file := range page {
		if file.Fid == fid {
			return file, true
		}
	}
	return api.File{}, false
}

// findFile returns the entry named name.
func findFile(files []api.File, name string) (api.File, bool) {
	for _, file := range files {
		if file.FileName == name {
			return file, true
		}
	}
	return api.File{}, false
}

// findSuffixed returns the fid of the entry an upload created beside a taken name: a
// sibling called "name(n)ext" that holds size bytes.
func findSuffixed(files []api.File, name string, size int64) string {
	stem := strings.TrimSuffix(name, path.Ext(name))
	suffix := path.Ext(name)
	for _, file := range files {
		if !file.File || file.Size != size || !strings.HasPrefix(file.FileName, stem+"(") || !strings.HasSuffix(file.FileName, ")"+suffix) {
			continue
		}
		return file.Fid
	}
	return ""
}

// sourceHashes returns the md5 and sha1 of the source object when it can
// provide both without us having to read the stream, and ok=false otherwise.
// quark looks the content up by md5+sha1 together, so the instant-dedupe
// pre-check only makes sense when both are present.
//
// A source that implements fs.MultiHasher hands both over from a single read,
// which halves the disk traffic of a local source; anything else is asked one
// hash type at a time.
func sourceHashes(ctx context.Context, src fs.ObjectInfo) (md5Sum, sha1Sum string, ok bool) {
	if src == nil {
		return "", "", false
	}
	fs.Infof(src, "quark: computing source hashes to check if the upload already exists")
	want := fshash.NewHashSet(fshash.MD5, fshash.SHA1)
	if mh, isMulti := src.(fs.MultiHasher); isMulti {
		hashes, err := mh.MultiHash(ctx, want)
		if err == nil {
			md5Sum, sha1Sum = hashes[fshash.MD5], hashes[fshash.SHA1]
			if md5Sum != "" && sha1Sum != "" {
				return md5Sum, sha1Sum, true
			}
		}
	}
	md5Sum, err := src.Hash(ctx, fshash.MD5)
	if err != nil || md5Sum == "" {
		return "", "", false
	}
	sha1Sum, err = src.Hash(ctx, fshash.SHA1)
	if err != nil || sha1Sum == "" {
		return "", "", false
	}
	return md5Sum, sha1Sum, true
}

// dedupePrecheck asks the server whether the source content already exists,
// using the hashes the source provides. finished=false means either the source
// could not provide both hashes (no pre-check possible) or it is a miss and the
// upload must proceed. finished=true means quark has the content already: the
// entry was created instantly by that response (秒传) and the upload must be
// skipped entirely.
func (f *Fs) dedupePrecheck(ctx context.Context, src fs.ObjectInfo, pre api.UpPreResp) (finished bool, created string, err error) {
	md5Sum, sha1Sum, ok := sourceHashes(ctx, src)
	if !ok {
		return false, "", nil
	}
	finished, created, err = f.client.UploadHash(ctx, pre, md5Sum, sha1Sum)
	if err != nil {
		return false, "", err
	}
	if finished {
		fs.Infof(pre.Data.TaskId, "quark: content already present, instant-deduped (source hash)")
	}
	return finished, created, nil
}

// newUploadTask creates the destination directory if needed and asks the server
// for an upload task for remote.
func (f *Fs) newUploadTask(ctx context.Context, remote string, size int64, formatType string) (api.UpPreResp, error) {
	dir, leaf := splitRemote(remote)
	parentID, err := f.resolveDirCreate(ctx, dir)
	if err != nil {
		return api.UpPreResp{}, err
	}
	pre, err := f.client.UploadPre(ctx, f.opt.Enc.FromStandardName(leaf), parentID, size, formatType)
	if err != nil {
		return api.UpPreResp{}, fmt.Errorf("quark: upload pre %q: %w", remote, err)
	}
	return pre, nil
}

// uploadStream uploads size bytes from in as a new file at remote and settles the
// name it was sent under.
func (f *Fs) uploadStream(ctx context.Context, remote string, size int64, formatType string, in io.Reader) error {
	fid, err := f.uploadUnique(ctx, remote, size, formatType, in)
	if err != nil {
		return err
	}
	return f.settleName(ctx, remote, size, fid)
}

// uploadUnique uploads size bytes from in as a new file at remote and returns the fid
// the server created, without settling the name. A caller that chose a name no other
// transfer shares has nothing to settle.
func (f *Fs) uploadUnique(ctx context.Context, remote string, size int64, formatType string, in io.Reader) (string, error) {
	pre, err := f.newUploadTask(ctx, remote, size, formatType)
	if err != nil {
		return "", err
	}
	return f.uploadPartsAndCommit(ctx, remote, size, pre, formatType, in)
}

// uploadPartsAndCommit streams size bytes from in as parts of the pre upload
// task, hashing inline as they stream, and commits the completed upload. It returns
// the fid of the entry the server created and leaves the name to the caller.
func (f *Fs) uploadPartsAndCommit(ctx context.Context, remote string, size int64, pre api.UpPreResp, formatType string, in io.Reader) (string, error) {
	partSize := int64(pre.Metadata.PartSize)
	if partSize <= 0 {
		return "", fmt.Errorf("quark: pre response has bad part size %d", pre.Metadata.PartSize)
	}
	w := newChunkWriter(f, remote, size, pre, formatType, false, numPartsFor(size, partSize))
	if size > 0 {
		etags, err := w.uploadParts(ctx, size, partSize, in)
		if err != nil {
			return "", err
		}
		fs.Debugf(remote, "quark: uploaded %d parts (%d bytes)", len(etags), size)
	}
	return f.commitContent(ctx, pre, w.sumMD5(), w.sumSHA1(), w.etags)
}

// Put uploads the object to the remote. When the source can provide both hashes
// the server is asked up front: a hit creates the entry instantly and skips the
// transfer entirely (秒传) instead of uploading first and deduping afterwards.
func (f *Fs) Put(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) (fs.Object, error) {
	size := src.Size()
	if size < 0 {
		return nil, fmt.Errorf("quark: cannot upload a stream of unknown size")
	}
	remote := src.Remote()
	formatType := fs.MimeType(ctx, src)
	pre, err := f.newUploadTask(ctx, remote, size, formatType)
	if err != nil {
		return nil, err
	}
	finished, created, err := f.dedupePrecheck(ctx, src, pre)
	if err != nil {
		return nil, err
	}
	if finished {
		// the entry was created by the instant-dedupe response; settleName makes
		// it visible to the lookup below.
		if err := f.settleName(ctx, remote, src.Size(), created); err != nil {
			return nil, err
		}
		return f.NewObject(ctx, remote)
	}
	fid, err := f.uploadPartsAndCommit(ctx, remote, size, pre, formatType, in)
	if err != nil {
		return nil, fmt.Errorf("quark: upload commit %q: %w", remote, err)
	}
	if err := f.settleName(ctx, remote, size, fid); err != nil {
		return nil, err
	}
	return f.NewObject(ctx, remote)
}

// PutStream uploads the object with unknown size, spooling to a temp file
func (f *Fs) PutStream(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) (fs.Object, error) {
	tmp, err := os.CreateTemp("", "rclone-quark-*")
	if err != nil {
		return nil, fmt.Errorf("quark: temp file: %w", err)
	}
	defer func() {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
	}()
	size, err := io.Copy(tmp, in)
	if err != nil {
		return nil, fmt.Errorf("quark: spool stream: %w", err)
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return nil, fmt.Errorf("quark: rewind stream: %w", err)
	}
	if err := f.uploadStream(ctx, src.Remote(), size, fs.MimeType(ctx, src), tmp); err != nil {
		return nil, err
	}
	return f.NewObject(ctx, src.Remote())
}

// chunkWriter implements fs.ChunkWriter for the multipart OSS upload.
// Downloads run in parallel (ChunkWriterInfo.Concurrency) while a pump
// uploads finished parts strictly in chunk order: the OSS endpoint rejects
// out-of-order part numbers, so WriteChunk only stores and the pump uploads
// consecutive available parts.
type chunkWriter struct {
	f        *Fs
	remote   string
	size     int64
	pre      api.UpPreResp
	mimeType string
	deduped  bool   // content already exists: chunks are consumed and discarded
	created  string // fid of the entry an instant upload made, when deduped
	upload   func(ctx context.Context, idx int, buf []byte) (string, error)

	mu      sync.Mutex
	etags   []string // etag per part, indexed by chunkNumber
	md5Sum  hash.Hash
	sha1Sum hash.Hash
	// Pump state for ordered upload over parallel downloads.
	bufs       [][]byte   // downloaded bodies indexed by chunkNumber (nil = absent)
	nextUpload int        // next chunk index the pump must upload
	buffered   int        // bufs currently held
	failErr    error      // first pump failure, returned to bound waiters
	upMu       sync.Mutex // single-pumper: one ordered upload run at a time
	pumpCond   *sync.Cond // wakes bound waiters on drain or failure
}

// maxBufferedParts caps downloaded-but-unuploaded chunks per file. The core
// launches chunks in index order, so the missing head is always already
// launched and always arrives to drain; the bound only caps pathological
// head droughts.
const maxBufferedParts = 8

// newChunkWriter builds a writer for numParts parts, sizing the etag and
// body tables and arming the hash turnstile.
func newChunkWriter(f *Fs, remote string, size int64, pre api.UpPreResp, mimeType string, deduped bool, numParts int) *chunkWriter {
	w := &chunkWriter{
		f:        f,
		remote:   remote,
		pre:      pre,
		mimeType: mimeType,
		deduped:  deduped,
		etags:    make([]string, numParts),
		bufs:     make([][]byte, numParts),
		md5Sum:   md5.New(),
		sha1Sum:  sha1.New(),
		upload: func(ctx context.Context, idx int, buf []byte) (string, error) {
			return f.uploadPartRetry(ctx, pre, mimeType, idx+1, int64(len(buf)), bytes.NewReader(buf))
		},
	}
	w.pumpCond = sync.NewCond(&w.mu)
	return w
}

// numPartsFor sizes the etag table: how many partSize pieces cover size.
func numPartsFor(size, partSize int64) int {
	return int((size + partSize - 1) / partSize)
}

// AlreadyExists implements fs.ChunkWriterAlreadyExistser: when the dedupe
// pre-check hit, the object already exists on quark, so multiThreadCopy skips
// reading the source and writing chunks entirely.
func (w *chunkWriter) AlreadyExists() bool {
	return w.deduped
}

// OpenChunkWriter returns a chunk writer for the OSS multipart upload. When the
// source can provide both hashes the server is asked before any chunk is read:
// a hit creates the entry instantly and the writer runs in discard mode so no
// part is ever uploaded (秒传), the core's chunk reads still count as progress.
func (f *Fs) OpenChunkWriter(ctx context.Context, remote string, src fs.ObjectInfo, options ...fs.OpenOption) (fs.ChunkWriterInfo, fs.ChunkWriter, error) {
	if src.Size() <= 0 {
		return fs.ChunkWriterInfo{}, nil, fmt.Errorf("quark: OpenChunkWriter requires a positive size")
	}
	formatType := fs.MimeType(ctx, src)
	pre, err := f.newUploadTask(ctx, remote, src.Size(), formatType)
	if err != nil {
		return fs.ChunkWriterInfo{}, nil, err
	}
	partSize := int64(pre.Metadata.PartSize)
	if partSize <= 0 {
		return fs.ChunkWriterInfo{}, nil, fmt.Errorf("quark: pre response has bad part size %d", pre.Metadata.PartSize)
	}
	deduped, created, err := f.dedupePrecheck(ctx, src, pre)
	if err != nil {
		return fs.ChunkWriterInfo{}, nil, err
	}
	if deduped {
		// The entry exists already; the core skips the transfer, so the name must point
		// at it before the writer reports so.
		if err := f.settleName(ctx, remote, src.Size(), created); err != nil {
			return fs.ChunkWriterInfo{}, nil, err
		}
	}
	w := newChunkWriter(f, remote, src.Size(), pre, formatType, deduped, numPartsFor(src.Size(), partSize))
	w.created = created
	return fs.ChunkWriterInfo{
		ChunkSize:   partSize,
		Concurrency: 4,
	}, w, nil
}

// readChunkFull consumes one chunk strictly forward in a single pass with
// no seeks, so the core may hand a live network stream instead of a
// seekable pool buffer (ChunkWriterDoesntSeek).
func readChunkFull(reader io.Reader) ([]byte, error) {
	buf, err := io.ReadAll(reader)
	if err != nil {
		return nil, fmt.Errorf("quark: read chunk: %w", err)
	}
	return buf, nil
}

// WriteChunk downloads one chunk of the object. chunkNumber starts at 0. The
// reader is consumed strictly forward in a single pass (no seeks), which is
// what lets the core stream the source unbuffered with live progress. The
// bytes are stored for the ordered pump, which uploads parts sequentially;
// WriteChunk only blocks past maxBufferedParts.
func (w *chunkWriter) WriteChunk(ctx context.Context, chunkNumber int, reader io.ReadSeeker) (int64, error) {
	if w.deduped {
		// the entry already exists; consume the chunk so the core's accounting
		// and read loop keep working, but never upload a part.
		return io.Copy(io.Discard, reader)
	}
	buf, err := readChunkFull(reader)
	if err != nil {
		return 0, err
	}
	if len(buf) == 0 {
		return 0, nil
	}
	n := int64(len(buf))
	if err := w.stageAndPump(ctx, chunkNumber, buf); err != nil {
		return 0, err
	}
	return n, nil
}

// stageAndPump stores a downloaded chunk and runs the ordered pump, blocking
// past maxBufferedParts until earlier parts drain.
func (w *chunkWriter) stageAndPump(ctx context.Context, chunkNumber int, buf []byte) error {
	w.mu.Lock()
	if w.failErr != nil {
		err := w.failErr
		w.mu.Unlock()
		return err
	}
	w.bufs[chunkNumber] = buf
	w.buffered++
	w.mu.Unlock()
	w.upMu.Lock()
	err := w.pump(ctx)
	w.upMu.Unlock()
	if err != nil {
		return err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	for w.buffered > maxBufferedParts && w.failErr == nil {
		w.pumpCond.Wait()
	}
	return w.failErr
}

// pump uploads every consecutive available part in chunk order. Only one
// pump runs at a time; arrivals that find no consecutive part return at once.
func (w *chunkWriter) pump(ctx context.Context) error {
	for {
		w.mu.Lock()
		if w.failErr != nil {
			err := w.failErr
			w.mu.Unlock()
			return err
		}
		if w.nextUpload >= len(w.bufs) || w.bufs[w.nextUpload] == nil {
			w.mu.Unlock()
			return nil
		}
		idx := w.nextUpload
		buf := w.bufs[idx]
		w.mu.Unlock()
		etag, err := w.upload(ctx, idx, buf)
		w.mu.Lock()
		if err != nil {
			if w.failErr == nil {
				w.failErr = err
			}
			w.pumpCond.Broadcast()
			w.mu.Unlock()
			return err
		}
		w.bufs[idx] = nil
		_, _ = w.md5Sum.Write(buf)
		_, _ = w.sha1Sum.Write(buf)
		w.etags[idx] = etag
		w.nextUpload++
		w.buffered--
		w.pumpCond.Broadcast()
		w.mu.Unlock()
	}
}

// uploadParts streams size bytes from in in partSize chunks, hashing each part
// inline as it streams and uploading it. The etags accumulate on the writer so
// it stays commit-ready whether finished through Close or committed directly.
func (w *chunkWriter) uploadParts(ctx context.Context, size, partSize int64, in io.Reader) ([]string, error) {
	buf := make([]byte, partSize)
	remaining := size
	part := 1
	for remaining > 0 {
		read := partSize
		if remaining < read {
			read = remaining
		}
		n, err := io.ReadFull(in, buf[:read])
		if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
			return nil, fmt.Errorf("quark: read part: %w", err)
		}
		if n == 0 {
			return nil, fmt.Errorf("quark: source ended before declared size %d", size)
		}
		chunk := buf[:n]
		_, _ = w.md5Sum.Write(chunk)
		_, _ = w.sha1Sum.Write(chunk)
		etag, err := w.f.uploadPartRetry(ctx, w.pre, w.mimeType, part, int64(n), bytes.NewReader(chunk))
		if err != nil {
			return nil, err
		}
		w.mu.Lock()
		w.etags[part-1] = etag
		w.mu.Unlock()
		remaining -= int64(n)
		part++
	}
	return w.etags, nil
}

// Close commits the completed upload. In dedupe mode the entry was already
// created and settled by the pre-check, so there is nothing left to do.
func (w *chunkWriter) Close(ctx context.Context) error {
	if w.deduped {
		return nil
	}
	return w.f.uploadCommit(ctx, w.remote, w.size, w.pre, w.sumMD5(), w.sumSHA1(), w.etags)
}

// Abort discards the upload. The orphaned OSS parts are cleaned up by the
// server, so there is nothing to cancel remotely.
func (w *chunkWriter) Abort(ctx context.Context) error {
	fs.Debugf(w.pre.Data.TaskId, "quark: aborted upload of %s", w.pre.Data.ObjKey)
	return nil
}

// sumMD5 hex-encodes the running md5 of the uploaded content
func (w *chunkWriter) sumMD5() string {
	return hex.EncodeToString(w.md5Sum.Sum(nil))
}

// sumSHA1 hex-encodes the running sha1 of the uploaded content
func (w *chunkWriter) sumSHA1() string {
	return hex.EncodeToString(w.sha1Sum.Sum(nil))
}

// check interfaces
var (
	_ fs.Fs              = (*Fs)(nil)
	_ fs.Object          = (*Object)(nil)
	_ fs.Mover           = (*Fs)(nil)
	_ fs.DirMover        = (*Fs)(nil)
	_ fs.OpenChunkWriter = (*Fs)(nil)
	_ fs.PutStreamer     = (*Fs)(nil)
	_ fs.Abouter         = (*Fs)(nil)
	_ fs.ChunkWriter     = (*chunkWriter)(nil)
)
