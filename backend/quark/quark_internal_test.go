package quark

import (
	"bytes"
	"context"
	"crypto/md5"

	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rclone/rclone/backend/quark/api"
	"github.com/rclone/rclone/fs"
	fshash "github.com/rclone/rclone/fs/hash"
	"github.com/rclone/rclone/fs/object"
	"github.com/rclone/rclone/lib/encoder"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSplitRemote(t *testing.T) {
	for _, tc := range []struct {
		in            string
		wantDir, want string
	}{
		{in: "", wantDir: "", want: ""},
		{in: "file.txt", wantDir: "", want: "file.txt"},
		{in: "dir/file.txt", wantDir: "dir", want: "file.txt"},
		{in: "/a/b/c.txt", wantDir: "a/b", want: "c.txt"},
	} {
		dir, leaf := splitRemote(tc.in)
		assert.Equal(t, tc.wantDir, dir, tc.in)
		assert.Equal(t, tc.want, leaf, tc.in)
	}
}

func TestCookieRotation(t *testing.T) {
	old := "__pus=ab; __puus=xyz"
	rotated := api.RotateCookie(old, map[string]string{"__puus": "NEW"})
	assert.Contains(t, rotated, "__puus=NEW")
	assert.False(t, strings.Contains(rotated, "__puus=xyz"))
	assert.Contains(t, rotated, "__pus=ab")
}

func TestNameEncoding(t *testing.T) {
	enc := encoder.MultiEncoder(encoder.Display | encoder.EncodeInvalidUtf8)
	// Quark accepts most characters; standard escaping must survive a roundtrip
	for _, name := range []string{"simple.txt", "ünïcode file.txt", "per%cent.txt", "sym(bol)file.txt"} {
		got := enc.ToStandardName(enc.FromStandardName(name))
		assert.Equal(t, name, got, name)
	}
	// path separators are not legal file names and are always escaped
	escaped := enc.FromStandardName("a/b.txt")
	assert.Equal(t, "a／b.txt", escaped)
}

func TestResolveRootCache(t *testing.T) {
	f := &Fs{
		dirIDs: map[string]string{},
		opt:    Options{RootFolderID: "0"},
	}
	id, err := f.resolveDir(context.Background(), "")
	require.NoError(t, err)
	assert.Equal(t, "0", id)
	assert.Equal(t, "0", f.dirIDs[""])
}

// testCDN is a fake quark API + CDN. /file/download signs a download URL that
// points back at /obj, which honors Range requests. It records every signing
// and every Range header so tests can pin URL reuse and segmentation.
type testCDN struct {
	data        []byte
	ignoreRange bool // answer 200 with the whole body instead of 206 ranges
	failFirst   bool // reject the first /obj request with 403 (stale signature)

	mu       sync.Mutex
	signings int
	ranges   []string
}

func (c *testCDN) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/file/download"):
			c.recordSigning()
			io.WriteString(w, `{"status":200,"code":0,"data":[{"download_url":"http://`+r.Host+`/obj"}]}`)
		case r.URL.Path == "/obj":
			c.serveObject(w, r)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
}

// recordSigning counts a download URL signing request.
func (c *testCDN) recordSigning() {
	c.mu.Lock()
	c.signings++
	c.mu.Unlock()
}

// serveObject serves c.data honoring Range requests, replaying the edge
// behaviors the tests pin down: failFirst rejects the first /obj request
// with 403 and ignoreRange answers 200 with the whole body.
func (c *testCDN) serveObject(w http.ResponseWriter, r *http.Request) {
	failFirst := c.failFirst
	c.mu.Lock()
	c.ranges = append(c.ranges, r.Header.Get("Range"))
	first := len(c.ranges) == 1
	c.mu.Unlock()
	if failFirst && first {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if c.ignoreRange {
		w.Header().Set("Content-Length", strconv.Itoa(len(c.data)))
		_, _ = w.Write(c.data)
		return
	}
	var start, end int64
	if _, err := fmt.Sscanf(strings.TrimPrefix(r.Header.Get("Range"), "bytes="), "%d-%d", &start, &end); err != nil || start < 0 {
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		return
	}
	if end > int64(len(c.data)-1) {
		end = int64(len(c.data) - 1)
	}
	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(c.data)))
	w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
	w.WriteHeader(http.StatusPartialContent)
	_, _ = w.Write(c.data[start : end+1])
}

func (c *testCDN) signingCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.signings
}

func (c *testCDN) allRanges() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.ranges...)
}

// newRangeTestObject wires an Object to a testCDN through a real-ish client so
// Open exercises the full API signing + segmented download path.
func newRangeTestObject(t *testing.T, cdn *testCDN) (*Object, *api.Client) {
	srv := httptest.NewServer(cdn.handler())
	t.Cleanup(srv.Close)
	client := api.NewClient(context.Background(), srv.Client(), srv.Client(), srv.URL+"/1/clouddrive", "https://pan.quark.cn", "ucpro", "")
	o := &Object{
		fs:     &Fs{client: client},
		remote: "big.mkv",
		info:   api.File{Fid: "abc", Size: int64(len(cdn.data))},
	}
	return o, client
}

// TestOpenSegmentsFullSpan pins that a full-file read is served as a chain of
// <=10 MiB ranged GETs over one signed URL.
func TestOpenSegmentsFullSpan(t *testing.T) {
	data := bytes.Repeat([]byte{0xAB}, 25*1024*1024)
	cdn := &testCDN{data: data}
	o, _ := newRangeTestObject(t, cdn)

	rc, err := o.Open(context.Background())
	require.NoError(t, err)
	got, err := io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())

	assert.Equal(t, data, got)
	assert.Equal(t, []string{
		"bytes=0-10485759",
		"bytes=10485760-20971519",
		"bytes=20971520-26214399",
	}, cdn.allRanges(), "the span must be served as 10MiB segments")
	assert.Equal(t, 1, cdn.signingCount(), "one signed URL must serve every segment")
}

// TestOpenSegmentsPartialSpan pins that a requested sub-range maps to exact
// segment GETs starting at the offset.
func TestOpenSegmentsPartialSpan(t *testing.T) {
	data := bytes.Repeat([]byte{0xCD}, 30*1024*1024)
	cdn := &testCDN{data: data}
	o, _ := newRangeTestObject(t, cdn)

	rc, err := o.Open(context.Background(), &fs.RangeOption{Start: 3 * 1024 * 1024, End: 22*1024*1024 - 1})
	require.NoError(t, err)
	got, err := io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())

	assert.Equal(t, data[3*1024*1024:22*1024*1024], got)
	assert.Equal(t, []string{
		"bytes=3145728-13631487",
		"bytes=13631488-23068671",
	}, cdn.allRanges())
}

// TestOpenReusesSignedURL pins that concurrent chunk opens of one object share
// a single signed URL (the whole point of the URL cache).
func TestOpenReusesSignedURL(t *testing.T) {
	data := bytes.Repeat([]byte{0x11}, 5*1024*1024)
	cdn := &testCDN{data: data}
	o, _ := newRangeTestObject(t, cdn)

	rc1, err := o.Open(context.Background())
	require.NoError(t, err)
	rc2, err := o.Open(context.Background())
	require.NoError(t, err)
	defer rc1.Close()
	defer rc2.Close()

	assert.Equal(t, 1, cdn.signingCount(), "concurrent chunk opens must share one signed URL")
}

// TestOpenResignsOnStaleURL pins that a 4xx from the CDN drops the cached URL
// and re-signs exactly once instead of failing the transfer.
func TestOpenResignsOnStaleURL(t *testing.T) {
	data := bytes.Repeat([]byte{0x77}, 12*1024*1024)
	cdn := &testCDN{data: data, failFirst: true}
	o, _ := newRangeTestObject(t, cdn)

	rc, err := o.Open(context.Background())
	require.NoError(t, err)
	got, err := io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())

	assert.Equal(t, data, got)
	assert.Equal(t, 2, cdn.signingCount(), "a rejected URL must drop the cache and re-sign once")
	assert.Equal(t, 3, len(cdn.allRanges()), "1 rejected GET + 2 good segments")
}

// TestOpenRangeIgnored pins that a 200 answer to a Range request surfaces
// fs.ErrorRangeIgnored (rclone then falls back to a non-multithreaded copy).
func TestOpenRangeIgnored(t *testing.T) {
	data := bytes.Repeat([]byte{0x42}, 2*1024*1024)
	cdn := &testCDN{data: data, ignoreRange: true}
	o, _ := newRangeTestObject(t, cdn)

	rc, err := o.Open(context.Background())
	require.NoError(t, err)
	defer rc.Close()
	buf := make([]byte, 1024)
	_, err = rc.Read(buf)
	assert.Equal(t, fs.ErrorRangeIgnored, err, "a 200 answer to a Range request must surface ErrorRangeIgnored")
}

// TestDownloadURLIsCachedPerFid pins the client-level URL cache: same fid
// reuses the signature, DropDownloadURL forces a fresh signing.
func TestDownloadURLIsCachedPerFid(t *testing.T) {
	cdn := &testCDN{data: []byte("x")}
	srv := httptest.NewServer(cdn.handler())
	t.Cleanup(srv.Close)
	client := api.NewClient(context.Background(), srv.Client(), srv.Client(), srv.URL+"/1/clouddrive", "https://pan.quark.cn", "ucpro", "")

	u1, err := client.DownloadURL(context.Background(), "fid-1")
	require.NoError(t, err)
	u2, err := client.DownloadURL(context.Background(), "fid-1")
	require.NoError(t, err)
	assert.Equal(t, u1, u2)
	assert.Equal(t, 1, cdn.signingCount())

	client.DropDownloadURL("fid-1")
	u3, err := client.DownloadURL(context.Background(), "fid-1")
	require.NoError(t, err)
	assert.Equal(t, u1, u3)
	assert.Equal(t, 2, cdn.signingCount(), "dropping the cache must force a fresh signing")
}

// TestUploadCommitDedupeVisible pins that the instant-dedupe path waits the
// visibility throttle before returning, so the object is findable right after
// the commit. The upload edge creates the entry asynchronously: the fake
// /file/sort only lists the file 500 ms after the hash check, while the full
// commit path already slept 1 s. Without the throttle on the dedupe branch the
// lookup fails with "failed to find object after copy".
func TestUploadCommitDedupeVisible(t *testing.T) {
	type apiState struct {
		mu       sync.Mutex
		hashTime time.Time
	}
	st := &apiState{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/file/upload/pre"):
			io.WriteString(w, `{"status":200,"code":0,"data":{"task_id":"t1","upload_id":"up1","obj_key":"o1","upload_url":"x","fid":"f1","bucket":"b","auth_info":"a"},"metadata":{"part_size":4194304}}`)
		case strings.Contains(r.URL.Path, "/file/update/hash"):
			st.mu.Lock()
			st.hashTime = time.Now()
			st.mu.Unlock()
			io.WriteString(w, `{"status":200,"code":0,"data":{"finish":true,"fid":"f1"}}`)
		case strings.Contains(r.URL.Path, "/file/sort"):
			st.mu.Lock()
			visible := !st.hashTime.IsZero() && time.Since(st.hashTime) >= 500*time.Millisecond
			st.mu.Unlock()
			list := "[]"
			if visible {
				list = `[{"fid":"f1","file_name":"dup.bin","size":12,"file":true}]`
			}
			data := `{"status":200,"code":0,"data":{"list":` + list + `},"metadata":{"_size":100,"_page":1,"_count":0,"_total":0,"way":"normal"}}`
			io.WriteString(w, data)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ctx, _ := fs.AddConfig(context.Background())
	client := api.NewClient(ctx, srv.Client(), srv.Client(), srv.URL+"/1/clouddrive", "https://pan.quark.cn", "ucpro", "")
	f := &Fs{
		client: client,
		dirIDs: map[string]string{},
		opt:    Options{RootFolderID: "0"},
	}

	pre, err := f.client.UploadPre(ctx, "dup.bin", "0", 12, "text/plain")
	require.NoError(t, err)

	require.NoError(t, f.uploadCommit(ctx, "dup.bin", 12, pre, "d41d8cd98f00b204e9800998ecf8427e", "da39a3ee5e6b4b0d3255bfef95601890afd80709", []string{"etag1"}))

	o, err := f.NewObject(ctx, "dup.bin")
	require.NoError(t, err, "object must be findable immediately after an instant-deduped commit")
	assert.Equal(t, int64(12), o.Size())
}

// newUploadAPIFake is a fake quark upload API: pre + hash pretending a task.
// Every OSS-flavored endpoint (auth/commit/finish) fails loudly so any
// accidental network to them trips the test. The listing advertises one object
// so NewObject succeeds after an instant-dedupe.
func newUploadAPIFake(t *testing.T, hashFinish bool, hashCount *int) (*Fs, context.Context) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/file/upload/pre"):
			io.WriteString(w, `{"status":200,"code":0,"data":{"task_id":"t1","upload_id":"up1","obj_key":"o1","upload_url":"x","fid":"f1","bucket":"b","auth_info":"a"},"metadata":{"part_size":4194304}}`)
		case strings.Contains(r.URL.Path, "/file/update/hash"):
			if hashCount != nil {
				*hashCount++
			}
			finish := "false"
			if hashFinish {
				finish = "true"
			}
			io.WriteString(w, `{"status":200,"code":0,"data":{"finish":`+finish+`,"fid":"f1"}}`)
		case strings.Contains(r.URL.Path, "/file/sort"):
			io.WriteString(w, `{"status":200,"code":0,"data":{"list":[{"fid":"f1","file_name":"dup.bin","size":12,"file":true}]},"metadata":{"_size":100,"_page":1,"_count":0,"_total":0,"way":"normal"}}`)
		default:
			t.Errorf("unexpected upload API call: %s", r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	t.Cleanup(srv.Close)
	ctx, _ := fs.AddConfig(context.Background())
	client := api.NewClient(ctx, srv.Client(), srv.Client(), srv.URL+"/1/clouddrive", "https://pan.quark.cn", "ucpro", "")
	f := &Fs{
		client: client,
		dirIDs: map[string]string{},
		opt:    Options{RootFolderID: "0"},
	}
	return f, ctx
}

func dupSrc() fs.ObjectInfo {
	return object.NewStaticObjectInfo("dup.bin", time.Now(), 12, true, map[fshash.Type]string{
		fshash.MD5:  "bf13fc19e5151ac57d4252e0e0f87abe",
		fshash.SHA1: "3ab6543c08a75f292a5ecedac87ec41642d12166",
	}, nil)
}

func noHashSrc() fs.ObjectInfo {
	return object.NewStaticObjectInfo("dup.bin", time.Now(), 12, true, nil, nil)
}

// TestPutReplacesTheNameAnInstantUploadFound pins the replacement contract: a quark
// instant upload creates a second entry beside a file of the same name, so Put removes the
// previous entry and gives the committed one its name.
func TestPutReplacesTheNameAnInstantUploadFound(t *testing.T) {
	var mu sync.Mutex
	var deleted, renamed []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch {
		case strings.Contains(r.URL.Path, "/file/upload/pre"):
			io.WriteString(w, `{"status":200,"code":0,"data":{"task_id":"t1","fid":"f1"},"metadata":{"part_size":4194304}}`)
		case strings.Contains(r.URL.Path, "/file/update/hash"):
			io.WriteString(w, `{"status":200,"code":0,"data":{"finish":true,"fid":"f1"}}`)
		case strings.Contains(r.URL.Path, "/file/delete"):
			mu.Lock()
			deleted = append(deleted, string(body))
			mu.Unlock()
			io.WriteString(w, `{"status":200,"code":0,"data":{}}`)
		case strings.Contains(r.URL.Path, "/file/rename"):
			mu.Lock()
			renamed = append(renamed, string(body))
			mu.Unlock()
			io.WriteString(w, `{"status":200,"code":0,"data":{}}`)
		case strings.Contains(r.URL.Path, "/file/sort"):
			// The name holds the previous entry, which the instant upload did not replace.
			io.WriteString(w, `{"status":200,"code":0,"data":{"list":[{"fid":"f0","file_name":"dup.bin","size":12,"file":true}]},"metadata":{"_size":100,"_page":1,"_count":0,"_total":0,"way":"normal"}}`)
		default:
			t.Errorf("unexpected upload API call: %s", r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	ctx, _ := fs.AddConfig(context.Background())
	client := api.NewClient(ctx, srv.Client(), srv.Client(), srv.URL+"/1/clouddrive", "https://pan.quark.cn", "ucpro", "")
	f := &Fs{client: client, dirIDs: map[string]string{}, opt: Options{RootFolderID: "0"}}

	var reads int64
	counted := &readCounter{r: bytes.NewReader([]byte("hello world!")), n: &reads}
	_, err := f.Put(ctx, counted, dupSrc())
	require.NoError(t, err)

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, deleted, 1, "the previous entry must leave so the committed one takes the name")
	assert.Contains(t, deleted[0], `"f0"`)
	require.Len(t, renamed, 1, "the committed entry must take the name of the file")
	assert.Contains(t, renamed[0], `"f1"`)
	assert.Contains(t, renamed[0], "dup.bin")
}

// readCounter counts how many bytes a wrapped reader actually provided, to
// prove a stream was (or was not) consumed.
type readCounter struct {
	r io.Reader
	n *int64
}

func (rc *readCounter) Read(p []byte) (int, error) {
	n, err := rc.r.Read(p)
	if rc.n != nil {
		*rc.n += int64(n)
	}
	return n, err
}

// TestPutPrecheckInstantDedupe pins that Put asks the server with the
// source-provided hashes BEFORE touching the stream: on a hit the entry is
// created instantly, no part is uploaded, the source stream is never read and
// the object comes back from a fresh lookup.
func TestPutPrecheckInstantDedupe(t *testing.T) {
	var hashCount int
	f, ctx := newUploadAPIFake(t, true, &hashCount)

	var reads int64
	counted := &readCounter{r: bytes.NewReader([]byte("hello world!")), n: &reads}
	o, err := f.Put(ctx, counted, dupSrc())
	require.NoError(t, err)
	assert.Equal(t, int64(12), o.Size())
	assert.Equal(t, int64(0), reads, "the source stream must never be read on a dedupe hit")
	assert.Equal(t, 1, hashCount, "update/hash runs exactly once, as the pre-check")
}

// TestOpenChunkWriterPrecheckDedupe pins that OpenChunkWriter runs the
// pre-check before any chunk is handed in and, on a hit, returns a writer that
// consumes and discards chunks without ever uploading a part.
func TestOpenChunkWriterPrecheckDedupe(t *testing.T) {
	var hashCount int
	f, ctx := newUploadAPIFake(t, true, &hashCount)

	info, w, err := f.OpenChunkWriter(ctx, "dup.bin", dupSrc())
	require.NoError(t, err)
	cw, ok := w.(*chunkWriter)
	require.True(t, ok, "OpenChunkWriter must return a *chunkWriter")
	assert.True(t, cw.deduped, "on a hit the writer must run in dedupe mode")
	alreadyExists, ok := w.(fs.ChunkWriterAlreadyExistser)
	require.True(t, ok, "the chunk writer must implement fs.ChunkWriterAlreadyExistser")
	assert.True(t, alreadyExists.AlreadyExists(), "a dedupe-hit writer must report AlreadyExists so the core skips the transfer")
	assert.Equal(t, int64(4194304), info.ChunkSize)

	n, err := w.WriteChunk(ctx, 0, bytes.NewReader([]byte("hello world!")))
	require.NoError(t, err)
	assert.Equal(t, int64(12), n, "the chunk must be consumed so the read loop keeps working")
	require.NoError(t, w.Close(ctx))

	assert.Equal(t, 1, hashCount, "the pre-check is the only hash round trip")
}

// TestOpenChunkWriterPrecheckMiss pins that on a miss (or when the source has
// no hashes) OpenChunkWriter is NOT in dedupe mode and the upload proceeds
// through the normal writer.
func TestOpenChunkWriterPrecheckMiss(t *testing.T) {
	// miss with source hashes: the pre-check runs once, then a normal writer
	var hashCount int
	f, ctx := newUploadAPIFake(t, false, &hashCount)
	_, w, err := f.OpenChunkWriter(ctx, "dup.bin", dupSrc())
	require.NoError(t, err)
	assert.False(t, w.(*chunkWriter).deduped, "a miss must keep the normal upload path")
	assert.False(t, w.(fs.ChunkWriterAlreadyExistser).AlreadyExists(), "a miss must not report AlreadyExists or the core would skip a real upload")
	assert.Equal(t, 1, hashCount)

	// source without hashes: the pre-check is skipped entirely
	var noHashCount int
	f2, ctx2 := newUploadAPIFake(t, true, &noHashCount)
	_, w2, err := f2.OpenChunkWriter(ctx2, "dup.bin", noHashSrc())
	require.NoError(t, err)
	assert.False(t, w2.(*chunkWriter).deduped)
	assert.Equal(t, 0, noHashCount, "a hash-less source must skip the pre-check entirely")
}

// seekHostileReader fails any Seek: readChunkFull must consume a chunk in one
// forward pass so the core may stream live network readers unbuffered.
type seekHostileReader struct {
	io.Reader
	seeks int
}

func (r *seekHostileReader) Seek(offset int64, whence int) (int64, error) {
	r.seeks++
	return 0, fmt.Errorf("seek not supported")
}

// TestReadChunkFullNoSeek pins the ChunkWriterDoesntSeek contract: a full
// chunk is consumed without a single seek.
func TestReadChunkFullNoSeek(t *testing.T) {
	data := []byte("chunk-data-12345")
	r := &seekHostileReader{Reader: bytes.NewReader(data)}
	buf, err := readChunkFull(r)
	require.NoError(t, err)
	assert.Equal(t, data, buf)
	assert.Equal(t, 0, r.seeks, "chunk reads must never seek")
}

// TestPumpUploadsInOrder pins the ordered-pump contract: parts staged out of
// order upload strictly ascending, hash exactly like a sequential pass and
// land etags by position, so the commit matches a single-stream upload.
func TestPumpUploadsInOrder(t *testing.T) {
	const parts = 4
	chunks := make([][]byte, parts)
	var sequential []byte
	for i := range chunks {
		chunks[i] = []byte(fmt.Sprintf("part-%d-payload-", i) + strings.Repeat("x", 1000+i))
		sequential = append(sequential, chunks[i]...)
	}
	wantMD5 := md5.Sum(sequential)

	w := newChunkWriter(nil, "x.bin", 12, api.UpPreResp{}, "", false, parts)
	var mu sync.Mutex
	var order []int
	w.upload = func(ctx context.Context, idx int, buf []byte) (string, error) {
		mu.Lock()
		order = append(order, idx)
		mu.Unlock()
		assert.Equal(t, chunks[idx], buf)
		return fmt.Sprintf("etag-%d", idx), nil
	}
	ctx := context.Background()
	var wg sync.WaitGroup
	// Stage in reverse from goroutines; uploads must still run 0,1,2,3.
	for i := parts - 1; i >= 0; i-- {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			require.NoError(t, w.stageAndPump(ctx, idx, chunks[idx]))
		}(i)
	}
	wg.Wait()

	assert.Equal(t, []int{0, 1, 2, 3}, order, "parts must upload in chunk order")
	assert.Equal(t, wantMD5[:], w.md5Sum.Sum(nil), "pumped parts must hash like a sequential pass")
	for i := 0; i < parts; i++ {
		assert.Equal(t, fmt.Sprintf("etag-%d", i), w.etags[i], "etags must land by chunk position")
	}
	assert.Equal(t, 0, w.buffered)
	assert.Equal(t, parts, w.nextUpload)
}

// TestPumpBoundDrains pins the memory bound: past maxBufferedParts a stage
// blocks until the missing head arrives and drains.
func TestPumpBoundDrains(t *testing.T) {
	const parts = 10
	w := newChunkWriter(nil, "x.bin", 12, api.UpPreResp{}, "", false, parts)
	var mu sync.Mutex
	var order []int
	w.upload = func(ctx context.Context, idx int, buf []byte) (string, error) {
		mu.Lock()
		order = append(order, idx)
		mu.Unlock()
		return fmt.Sprintf("etag-%d", idx), nil
	}
	ctx := context.Background()
	payload := func(i int) []byte { return fmt.Appendf(nil, "p%d", i) }
	// Stage 1..8 without the head: buffered but nothing uploads.
	for i := 1; i <= 8; i++ {
		require.NoError(t, w.stageAndPump(ctx, i, payload(i)))
	}
	// The 9th stage must block past the bound until the head drains.
	blocked := make(chan error, 1)
	go func() { blocked <- w.stageAndPump(ctx, 9, payload(9)) }()
	select {
	case err := <-blocked:
		t.Fatalf("stage past the bound returned early: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	// The head arrives and drains everything in order.
	require.NoError(t, w.stageAndPump(ctx, 0, payload(0)))
	select {
	case err := <-blocked:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("bound waiter never woke after the head drained")
	}
	assert.Equal(t, []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9}, order)
	assert.Equal(t, 0, w.buffered)
}

// TestPumpFailureWakes pins failure liveness: a failed part wakes bound
// waiters with an error instead of hanging them.
func TestPumpFailureWakes(t *testing.T) {
	const parts = 10
	w := newChunkWriter(nil, "x.bin", 12, api.UpPreResp{}, "", false, parts)
	w.upload = func(ctx context.Context, idx int, buf []byte) (string, error) {
		if idx == 0 {
			return "", fmt.Errorf("boom")
		}
		return fmt.Sprintf("etag-%d", idx), nil
	}
	ctx := context.Background()
	payload := func(i int) []byte { return fmt.Appendf(nil, "p%d", i) }
	for i := 1; i <= 8; i++ {
		require.NoError(t, w.stageAndPump(ctx, i, payload(i)))
	}
	blocked := make(chan error, 1)
	go func() { blocked <- w.stageAndPump(ctx, 9, payload(9)) }()
	// The head fails: both its own stage and the bound waiter must error out.
	err := w.stageAndPump(ctx, 0, payload(0))
	require.Error(t, err)
	select {
	case err := <-blocked:
		require.Error(t, err, "a bound waiter must wake with the pump failure")
	case <-time.After(10 * time.Second):
		t.Fatal("bound waiter hung on a failed pump")
	}
}

// countingSrc counts the per-type Hash calls the pre-check makes on it.
type countingSrc struct {
	fs.ObjectInfo
	mu    sync.Mutex
	hashN int
}

func (s *countingSrc) Hash(ctx context.Context, ty fshash.Type) (string, error) {
	s.mu.Lock()
	s.hashN++
	s.mu.Unlock()
	return s.ObjectInfo.Hash(ctx, ty)
}

func (s *countingSrc) hashesAsked() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hashN
}

// multiHashSrc serves both hashes from a single MultiHash call, the way a
// local source does after one read of the file.
type multiHashSrc struct {
	countingSrc
	multiN   int
	multiSet fshash.Set
}

func (s *multiHashSrc) MultiHash(ctx context.Context, set fshash.Set) (map[fshash.Type]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.multiN++
	s.multiSet = set
	return map[fshash.Type]string{
		fshash.MD5:  "bf13fc19e5151ac57d4252e0e0f87abe",
		fshash.SHA1: "3ab6543c08a75f292a5ecedac87ec41642d12166",
	}, nil
}

const (
	wantMD5  = "bf13fc19e5151ac57d4252e0e0f87abe"
	wantSHA1 = "3ab6543c08a75f292a5ecedac87ec41642d12166"
)

// TestSourceHashesPrefersMultiHash pins that a fs.MultiHasher source is asked
// for both hashes in one call, sparing the source a second read of the content.
func TestSourceHashesPrefersMultiHash(t *testing.T) {
	src := &multiHashSrc{countingSrc: countingSrc{ObjectInfo: dupSrc()}}

	md5Sum, sha1Sum, ok := sourceHashes(context.Background(), src)
	assert.True(t, ok, "both hashes were available")
	assert.Equal(t, wantMD5, md5Sum)
	assert.Equal(t, wantSHA1, sha1Sum)
	assert.Equal(t, 1, src.multiN, "the source must be asked once through MultiHash")
	assert.Equal(t, 0, src.hashesAsked(), "MultiHash must spare the per-type Hash calls")
	assert.True(t, src.multiSet.Contains(fshash.MD5) && src.multiSet.Contains(fshash.SHA1),
		"the pre-check must ask for both types in the same call")
}

// TestSourceHashesFallsBackWithoutMultiHash pins the fallback for a source that
// does not implement the interface: it is asked one type at a time.
func TestSourceHashesFallsBackWithoutMultiHash(t *testing.T) {
	src := &countingSrc{ObjectInfo: dupSrc()}

	md5Sum, sha1Sum, ok := sourceHashes(context.Background(), src)
	assert.True(t, ok, "both hashes were available")
	assert.Equal(t, wantMD5, md5Sum)
	assert.Equal(t, wantSHA1, sha1Sum)
	assert.Equal(t, 2, src.hashesAsked(), "a plain source is asked once per type")
}

// partialMultiHashSrc serves only MD5 from MultiHash, like a local Fs
// configured with --local-hashes md5.
type partialMultiHashSrc struct {
	countingSrc
	multiN int
}

func (s *partialMultiHashSrc) MultiHash(ctx context.Context, set fshash.Set) (map[fshash.Type]string, error) {
	s.multiN++
	return map[fshash.Type]string{fshash.MD5: wantMD5}, nil
}

// TestSourceHashesPartialMultiHashFallsBack pins that a source which serves
// only part of the requested set is completed with per-type Hash calls rather
// than being taken as a hit with a missing digest.
func TestSourceHashesPartialMultiHashFallsBack(t *testing.T) {
	src := &partialMultiHashSrc{countingSrc: countingSrc{ObjectInfo: dupSrc()}}

	md5Sum, sha1Sum, ok := sourceHashes(context.Background(), src)
	assert.True(t, ok, "the fallback must still produce both hashes")
	assert.Equal(t, wantMD5, md5Sum)
	assert.Equal(t, wantSHA1, sha1Sum)
	assert.Equal(t, 1, src.multiN, "MultiHash is tried once")
	assert.Equal(t, 2, src.hashesAsked(), "the missing digests are fetched per type")
}

// listingFake serves the listing and download endpoints of one directory. It
// counts requests so tests can pin how many the backend spends on a lookup,
// and caps a page when cap > 0 to mimic a server that answers with fewer
// entries than asked.
type listingFake struct {
	files    []api.File
	preFail  bool
	delay    time.Duration
	failPage int

	mu       sync.Mutex
	cap      int
	requests int
	sizes    []string
	signings int
	batches  [][]string
	preNames []string
	deleted  []string
	renamed  []renameCall
	ops      []string
	// failRenameFid counts, for one fid, the renames the server refuses with 23008
	// before it accepts them; -1 refuses every rename of that fid.
	failRenameFid map[string]int
}

// renameCall records one /file/rename request.
type renameCall struct {
	fid  string
	name string
}

func (lf *listingFake) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/file/sort"):
			lf.servePage(w, r)
		case strings.HasSuffix(r.URL.Path, "/file/download"):
			lf.serveDownload(w, r)
		case strings.HasSuffix(r.URL.Path, "/file/upload/pre"):
			lf.servePre(w, r)
		case strings.HasSuffix(r.URL.Path, "/file/delete"):
			lf.serveDelete(w, r)
		case strings.HasSuffix(r.URL.Path, "/file/rename"):
			lf.serveRename(w, r)
		case strings.HasSuffix(r.URL.Path, "/file"):
			io.WriteString(w, `{"status":200,"code":0,"data":{"fid":"dir1"}}`)
		case r.URL.Path == "/obj":
			w.Header().Set("Content-Range", "bytes 0-3/4")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("data"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
}

// servePre records the name of an upload task and refuses it when the test wants
// the upload to fail.
func (lf *listingFake) servePre(w http.ResponseWriter, r *http.Request) {
	var body struct {
		FileName string `json:"file_name"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	lf.mu.Lock()
	lf.preNames = append(lf.preNames, body.FileName)
	fail := lf.preFail
	lf.mu.Unlock()
	if fail {
		io.WriteString(w, `{"status":400,"code":0,"message":"upload refused"}`)
		return
	}
	io.WriteString(w, `{"status":200,"code":0,"data":{"task_id":"t1","upload_id":"up1","obj_key":"o1","upload_url":"x","fid":"new","bucket":"b","auth_info":"a"},"metadata":{"part_size":4194304}}`)
}

func (lf *listingFake) serveDelete(w http.ResponseWriter, r *http.Request) {
	var body struct {
		FileList []string `json:"filelist"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	lf.mu.Lock()
	for _, fid := range body.FileList {
		lf.deleted = append(lf.deleted, fid)
		lf.ops = append(lf.ops, "delete:"+fid)
		for i, file := range lf.files {
			if file.Fid == fid {
				lf.files = append(lf.files[:i], lf.files[i+1:]...)
				break
			}
		}
	}
	lf.mu.Unlock()
	io.WriteString(w, `{"status":200,"code":0}`)
}

func (lf *listingFake) serveRename(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Fid      string `json:"fid"`
		FileName string `json:"file_name"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)

	lf.mu.Lock()
	defer lf.mu.Unlock()
	if left, ok := lf.failRenameFid[body.Fid]; ok {
		if left != 0 {
			if left > 0 {
				lf.failRenameFid[body.Fid] = left - 1
			}
			lf.ops = append(lf.ops, "refused:"+body.Fid+":"+body.FileName)
			io.WriteString(w, `{"status":400,"code":23008,"message":"file is downloading[同名冲突]"}`)
			return
		}
	}
	lf.renamed = append(lf.renamed, renameCall{fid: body.Fid, name: body.FileName})
	lf.ops = append(lf.ops, "rename:"+body.Fid+":"+body.FileName)
	for i := range lf.files {
		if lf.files[i].Fid == body.Fid {
			lf.files[i].FileName = body.FileName
			break
		}
	}
	io.WriteString(w, `{"status":200,"code":0}`)
}

func (lf *listingFake) servePage(w http.ResponseWriter, r *http.Request) {
	page, _ := strconv.Atoi(r.URL.Query().Get("_page"))
	if page < 1 {
		page = 1
	}
	size, _ := strconv.Atoi(r.URL.Query().Get("_size"))

	lf.mu.Lock()
	lf.requests++
	lf.sizes = append(lf.sizes, strconv.Itoa(size))
	if lf.cap > 0 && (size <= 0 || size > lf.cap) {
		size = lf.cap
	}
	total := len(lf.files)
	fail := lf.failPage > 0
	if fail {
		lf.failPage--
	}
	delay := lf.delay
	lf.mu.Unlock()
	if delay > 0 {
		time.Sleep(delay)
	}
	if fail {
		// 400 is not retried by the client, so one failing page is one failure.
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"status":400,"code":31001,"message":"permission denied"}`)
		return
	}

	start := (page - 1) * size
	end := start + size
	if start > total {
		start = total
	}
	if end > total {
		end = total
	}
	list, err := json.Marshal(lf.files[start:end])
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	fmt.Fprintf(w, `{"status":200,"code":0,"data":{"list":%s},"metadata":{"_size":%d,"_page":%d,"_count":%d,"_total":%d}}`,
		list, size, page, end-start, total)
}

func (lf *listingFake) serveDownload(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Fids []string `json:"fids"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	lf.mu.Lock()
	lf.signings++
	lf.batches = append(lf.batches, append([]string(nil), body.Fids...))
	lf.mu.Unlock()

	entries := make([]string, 0, len(body.Fids))
	for _, fid := range body.Fids {
		entries = append(entries, fmt.Sprintf(`{"download_url":"http://%s/obj?fid=%s"}`, r.Host, fid))
	}
	fmt.Fprintf(w, `{"status":200,"code":0,"data":[%s]}`, strings.Join(entries, ","))
}

func (lf *listingFake) requestCount() int {
	lf.mu.Lock()
	defer lf.mu.Unlock()
	return lf.requests
}

func (lf *listingFake) signingCount() int {
	lf.mu.Lock()
	defer lf.mu.Unlock()
	return lf.signings
}

func (lf *listingFake) lastBatch() []string {
	lf.mu.Lock()
	defer lf.mu.Unlock()
	if len(lf.batches) == 0 {
		return nil
	}
	return lf.batches[len(lf.batches)-1]
}

// fakeFiles builds n files named f00, f01, ... with four bytes each.
func fakeFiles(n int) []api.File {
	files := make([]api.File, 0, n)
	for i := 0; i < n; i++ {
		files = append(files, api.File{
			Fid:      fmt.Sprintf("f%02d", i),
			FileName: fmt.Sprintf("f%02d.json", i),
			Size:     4,
			File:     true,
		})
	}
	return files
}

// newListingFs wires an Fs to a fake listing API.
func newListingFs(t *testing.T, lf *listingFake) *Fs {
	t.Helper()
	srv := httptest.NewServer(lf.handler())
	t.Cleanup(srv.Close)
	ctx, _ := fs.AddConfig(context.Background())
	client := api.NewClient(ctx, srv.Client(), srv.Client(), srv.URL+"/1/clouddrive", "https://pan.quark.cn", "ucpro", "")
	return &Fs{
		client: client,
		dirIDs: map[string]string{},
		opt:    Options{RootFolderID: "0"},
	}
}

// TestListKeepsEveryEntryWhenTheServerCapsThePage pins that pagination advances
// by the entries the server returned, not by the size asked for: a server that
// answers with fewer entries than requested must not truncate the listing.
func TestListKeepsEveryEntryWhenTheServerCapsThePage(t *testing.T) {
	lf := &listingFake{files: fakeFiles(10), cap: 3}
	f := newListingFs(t, lf)

	entries, err := f.List(context.Background(), "")
	require.NoError(t, err)
	assert.Len(t, entries, 10, "every entry of the directory must be listed")
}

// TestListAsksForTheLargestPageTheServerTakes pins the page size at the largest
// the server accepts: a day folder of thousands of entries costs one request per
// two thousand instead of one per hundred.
func TestListAsksForTheLargestPageTheServerTakes(t *testing.T) {
	lf := &listingFake{files: fakeFiles(10)}
	f := newListingFs(t, lf)

	_, err := f.List(context.Background(), "")
	require.NoError(t, err)

	lf.mu.Lock()
	defer lf.mu.Unlock()
	require.NotEmpty(t, lf.sizes)
	assert.Equal(t, "2000", lf.sizes[0])
}

// TestNewObjectUsesTheCachedListing pins that a lookup after a listing costs no
// request: a copy lists the destination once and then writes many files into it.
func TestNewObjectUsesTheCachedListing(t *testing.T) {
	lf := &listingFake{files: fakeFiles(10)}
	f := newListingFs(t, lf)
	ctx := context.Background()

	_, err := f.List(ctx, "")
	require.NoError(t, err)
	before := lf.requestCount()

	o, err := f.NewObject(ctx, "f03.json")
	require.NoError(t, err)
	assert.Equal(t, int64(4), o.Size())
	assert.Equal(t, before, lf.requestCount(), "the cached listing must answer the lookup")
}

// TestRemoveKeepsTheDirectoryListing pins that a delete drops one name from the
// listing instead of discarding it, so the rest of a directory stays cached.
func TestRemoveKeepsTheDirectoryListing(t *testing.T) {
	lf := &listingFake{files: fakeFiles(10)}
	f := newListingFs(t, lf)
	ctx := context.Background()

	_, err := f.List(ctx, "")
	require.NoError(t, err)
	before := lf.requestCount()

	o, err := f.NewObject(ctx, "f00.json")
	require.NoError(t, err)
	require.NoError(t, o.Remove(ctx))

	_, err = f.NewObject(ctx, "f01.json")
	require.NoError(t, err, "a sibling must stay cached after a delete")
	_, err = f.NewObject(ctx, "f00.json")
	assert.ErrorIs(t, err, fs.ErrorObjectNotFound, "the deleted name must leave the cache")
	assert.Equal(t, before, lf.requestCount())
}

// TestUploadCommitReturnsAsSoonAsVisible pins that a commit does not wait a
// fixed second: the entry is already listed, so the lookup settles at once.
func TestUploadCommitReturnsAsSoonAsVisible(t *testing.T) {
	f, ctx := newUploadAPIFake(t, true, nil)
	pre, err := f.client.UploadPre(ctx, "dup.bin", "0", 12, "text/plain")
	require.NoError(t, err)

	started := time.Now()
	require.NoError(t, f.uploadCommit(ctx, "dup.bin", 12, pre,
		"d41d8cd98f00b204e9800998ecf8427e", "da39a3ee5e6b4b0d3255bfef95601890afd80709", []string{"etag1"}))
	assert.Less(t, time.Since(started), 300*time.Millisecond, "a visible entry must not cost a fixed wait")
}

// TestMkdirDoesNotWaitAfterCreating pins that creating a directory returns as
// soon as the server names it: the fid it returns is all the caller needs.
func TestMkdirDoesNotWaitAfterCreating(t *testing.T) {
	lf := &listingFake{}
	f := newListingFs(t, lf)

	started := time.Now()
	require.NoError(t, f.Mkdir(context.Background(), "newdir"))
	assert.Less(t, time.Since(started), 300*time.Millisecond)
}

// TestDownloadSignsOneBatchForConsecutiveFiles pins that the files a copy reads
// one after another share a single signing request instead of one each.
func TestDownloadSignsOneBatchForConsecutiveFiles(t *testing.T) {
	lf := &listingFake{files: fakeFiles(10)}
	f := newListingFs(t, lf)
	ctx := context.Background()

	_, err := f.List(ctx, "")
	require.NoError(t, err)

	for _, name := range []string{"f00.json", "f01.json"} {
		o, err := f.NewObject(ctx, name)
		require.NoError(t, err)
		rc, err := o.Open(ctx)
		require.NoError(t, err)
		_, err = io.ReadAll(rc)
		require.NoError(t, err)
		require.NoError(t, rc.Close())
	}

	assert.Equal(t, 1, lf.signingCount(), "consecutive files must share one signing request")
	assert.Greater(t, len(lf.lastBatch()), 1, "the batch must carry the following files")
}

// TestPartialListingDoesNotReportNotFound pins that a page of the newest entries
// answers for the names it holds but never claims the rest of the directory is
// missing: an upload caches that page, and the next lookup must still reach the
// entries below it.
func TestPartialListingDoesNotReportNotFound(t *testing.T) {
	lf := &listingFake{files: fakeFiles(150)}
	f := newListingFs(t, lf)
	ctx := context.Background()

	f.mergeDir("0", fakeFiles(10))

	o, err := f.NewObject(ctx, "f140.json")
	require.NoError(t, err, "a name below the cached page must still be found")
	assert.Equal(t, int64(4), o.Size())

	before := lf.requestCount()
	_, err = f.NewObject(ctx, "missing.json")
	assert.ErrorIs(t, err, fs.ErrorObjectNotFound)
	assert.Equal(t, before, lf.requestCount(), "a complete listing must answer a miss")
}

// TestUpdateUploadsUnderATemporaryName pins that a rewrite never sends the
// canonical name: quark stores an upload beside a taken name as "name(1)" and
// trashes the previous entry, so the canonical one must stay free until the
// commit.
func TestUpdateUploadsUnderATemporaryName(t *testing.T) {
	lf := &listingFake{
		files:   []api.File{{Fid: "old", FileName: "dup.json", Size: 12, File: true}},
		preFail: true,
	}
	f := newListingFs(t, lf)
	ctx := context.Background()

	o, err := f.NewObject(ctx, "dup.json")
	require.NoError(t, err)
	err = o.Update(ctx, strings.NewReader("new"), object.NewStaticObjectInfo("dup.json", time.Now(), 3, true, nil, nil))
	require.Error(t, err)

	lf.mu.Lock()
	defer lf.mu.Unlock()
	require.Len(t, lf.preNames, 1)
	assert.NotEqual(t, "dup.json", lf.preNames[0], "the canonical name must stay free during the upload")
	assert.True(t, strings.HasSuffix(lf.preNames[0], ".tmp"), lf.preNames[0])
}

// TestUpdateKeepsTheOldVersionWhenTheUploadFails pins that the previous entry is
// deleted only after the new bytes are committed.
func TestUpdateKeepsTheOldVersionWhenTheUploadFails(t *testing.T) {
	lf := &listingFake{
		files:   []api.File{{Fid: "old", FileName: "dup.json", Size: 12, File: true}},
		preFail: true,
	}
	f := newListingFs(t, lf)
	ctx := context.Background()

	o, err := f.NewObject(ctx, "dup.json")
	require.NoError(t, err)
	err = o.Update(ctx, strings.NewReader("new"), object.NewStaticObjectInfo("dup.json", time.Now(), 3, true, nil, nil))
	require.Error(t, err)

	lf.mu.Lock()
	defer lf.mu.Unlock()
	assert.Empty(t, lf.deleted, "a failed upload must not remove the version it replaced")
	assert.Len(t, lf.files, 1)
	assert.Equal(t, "old", lf.files[0].Fid)
}

// lowerRenameWait shortens the rename budget for a test that pins a refusal.
func lowerRenameWait(t *testing.T, wait time.Duration) {
	t.Helper()
	previous := renameWait
	renameWait = wait
	t.Cleanup(func() { renameWait = previous })
}

// TestReplaceEntryDeletesTheOldAndNamesTheCommitted pins the order that keeps
// quark from creating a suffixed twin and keeps the canonical name from ever going
// empty, and that the cache ends up holding the new entry under that name.
func TestReplaceEntryDeletesTheOldAndNamesTheCommitted(t *testing.T) {
	lf := &listingFake{files: []api.File{
		{Fid: "old", FileName: "dup.json", Size: 12, File: true},
		{Fid: "new", FileName: "rclone-tmp-abc.tmp", Size: 3, File: true},
	}}
	f := newListingFs(t, lf)
	ctx := context.Background()

	o, err := f.NewObject(ctx, "dup.json")
	require.NoError(t, err)
	listings := lf.requestCount()
	require.NoError(t, f.replaceEntry(ctx, o.(*Object), "new", 3))
	assert.Equal(t, listings, lf.requestCount(), "replacing a version must not list the directory")

	lf.mu.Lock()
	require.Len(t, lf.ops, 3)
	assert.Regexp(t, `^rename:old:rclone-old-[a-z0-9]+\.tmp$`, lf.ops[0], "the previous entry moves aside first")
	assert.Equal(t, "rename:new:dup.json", lf.ops[1])
	assert.Equal(t, "delete:old", lf.ops[2], "the previous entry leaves once the name carries the new bytes")
	lf.mu.Unlock()

	fresh, err := f.NewObject(ctx, "dup.json")
	require.NoError(t, err)
	assert.Equal(t, int64(3), fresh.Size())
	assert.Equal(t, "new", fresh.(*Object).info.Fid, "the object must report the committed fid")
}

// TestReplaceEntryRetriesANameConflict pins that a name the server still reports as
// taken is retried instead of failing the file: the index follows a commit by a
// moment, and giving up loses the version it replaced.
func TestReplaceEntryRetriesANameConflict(t *testing.T) {
	lf := &listingFake{
		files: []api.File{
			{Fid: "old", FileName: "dup.json", Size: 12, File: true},
			{Fid: "new", FileName: "rclone-tmp-abc.tmp", Size: 3, File: true},
		},
		failRenameFid: map[string]int{"new": 2},
	}
	f := newListingFs(t, lf)
	ctx := context.Background()

	o, err := f.NewObject(ctx, "dup.json")
	require.NoError(t, err)
	require.NoError(t, f.replaceEntry(ctx, o.(*Object), "new", 3))

	lf.mu.Lock()
	defer lf.mu.Unlock()
	refused := 0
	for _, op := range lf.ops {
		if strings.HasPrefix(op, "refused:new:dup.json") {
			refused++
		}
	}
	assert.Equal(t, 2, refused, "each refusal must be retried")
	assert.Contains(t, lf.ops, "delete:old")
}

// TestReplaceEntryPutsTheOldEntryBackWhenTheNameStaysTaken pins the rollback: when the
// committed entry never takes the name, the previous entry returns to it instead of
// staying under a residue name with the folder holding no file at that name.
func TestReplaceEntryPutsTheOldEntryBackWhenTheNameStaysTaken(t *testing.T) {
	lowerRenameWait(t, 300*time.Millisecond)
	lf := &listingFake{
		files: []api.File{
			{Fid: "old", FileName: "dup.json", Size: 12, File: true},
			{Fid: "new", FileName: "rclone-tmp-abc.tmp", Size: 3, File: true},
		},
		failRenameFid: map[string]int{"new": -1},
	}
	f := newListingFs(t, lf)
	ctx := context.Background()

	o, err := f.NewObject(ctx, "dup.json")
	require.NoError(t, err)
	err = f.replaceEntry(ctx, o.(*Object), "new", 3)
	require.Error(t, err)

	lf.mu.Lock()
	defer lf.mu.Unlock()
	assert.Contains(t, lf.ops, "rename:old:dup.json", "the previous entry must return to the canonical name")
	for _, op := range lf.ops {
		assert.False(t, strings.HasPrefix(op, "delete:"), "a name that stays taken must not lose the previous entry")
	}
}

// TestSettleNameReplacesAnEntryOfTheSameSize pins the decision that a size alone
// cannot make: a previous version of the same length is not the committed entry, so
// the canonical name has to be taken by the new fid. Comparing sizes only would
// leave the old bytes in place and hide the new ones behind a suffixed name.
func TestSettleNameReplacesAnEntryOfTheSameSize(t *testing.T) {
	lf := &listingFake{files: []api.File{
		{Fid: "f0", FileName: "dup.json", Size: 12, File: true},
	}}
	f := newListingFs(t, lf)

	require.NoError(t, f.settleName(context.Background(), "dup.json", 12, "f1"))

	lf.mu.Lock()
	defer lf.mu.Unlock()
	assert.Equal(t, []string{"f0"}, lf.deleted)
	require.Len(t, lf.renamed, 1)
	assert.Equal(t, "f1", lf.renamed[0].fid)
	assert.Equal(t, "dup.json", lf.renamed[0].name)
}

// TestSettleNameLeavesTheCommittedEntryAlone pins that a commit whose fid already
// owns the name costs no delete and no rename.
func TestSettleNameLeavesTheCommittedEntryAlone(t *testing.T) {
	lf := &listingFake{files: []api.File{
		{Fid: "f1", FileName: "dup.json", Size: 12, File: true},
	}}
	f := newListingFs(t, lf)

	require.NoError(t, f.settleName(context.Background(), "dup.json", 12, "f1"))

	lf.mu.Lock()
	defer lf.mu.Unlock()
	assert.Empty(t, lf.deleted)
	assert.Empty(t, lf.renamed)
}

// TestConcurrentListReadsTheDirectoryOnce pins that a burst of transfers in one
// directory costs one read of it: every caller waits for the same load instead of
// spending its own pages.
func TestConcurrentListReadsTheDirectoryOnce(t *testing.T) {
	lf := &listingFake{files: fakeFiles(10), delay: 100 * time.Millisecond}
	f := newListingFs(t, lf)
	ctx := context.Background()

	const callers = 32
	var wg sync.WaitGroup
	start := make(chan struct{})
	entries := make([][]fs.DirEntry, callers)
	errs := make([]error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			entries[i], errs[i] = f.List(ctx, "")
		}(i)
	}
	close(start)
	wg.Wait()

	for i := range errs {
		require.NoError(t, errs[i])
		assert.Len(t, entries[i], 10)
	}
	assert.Equal(t, 1, lf.requestCount(), "every caller must share one read of the directory")
}

// TestListIgnoresAPartialListing pins that a listing holding only the newest page
// never answers List: a directory listing has to be whole.
func TestListIgnoresAPartialListing(t *testing.T) {
	lf := &listingFake{files: fakeFiles(10)}
	f := newListingFs(t, lf)
	ctx := context.Background()

	f.mergeDir("0", fakeFiles(3))

	entries, err := f.List(ctx, "")
	require.NoError(t, err)
	assert.Len(t, entries, 10, "a partial listing must not answer a directory listing")
}

// TestFailedListIsNotCached pins that a failed read leaves the next caller free to
// retry instead of serving an error for the rest of the cache lifetime.
func TestFailedListIsNotCached(t *testing.T) {
	lf := &listingFake{files: fakeFiles(10), failPage: 1}
	f := newListingFs(t, lf)
	ctx := context.Background()

	_, err := f.List(ctx, "")
	require.Error(t, err)

	entries, err := f.List(ctx, "")
	require.NoError(t, err)
	assert.Len(t, entries, 10)
}

// TestDescribeHolder names the entry that keeps a name from being taken, so a refused
// rename reports the state the server holds instead of only the refusal.
func TestDescribeHolder(t *testing.T) {
	lf := &listingFake{files: []api.File{
		{Fid: "stranger", FileName: "dup.json", Size: 900, File: true},
	}}
	f := newListingFs(t, lf)

	got := f.describeHolder(context.Background(), "", "dup.json")
	assert.Equal(t, "the name holds stranger with 900 bytes", got)

	got = f.describeHolder(context.Background(), "", "absent.json")
	assert.Equal(t, "no entry of the newest page holds the name", got)
}
