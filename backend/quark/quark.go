// Package quark provides a native interface to Quark drive
// (drive.quark.cn), the Chinese consumer storage.
//
// It is a faithful port of the OpenList quark_uc driver. The upload flow
// streams parts straight to the Alibaba OSS endpoint obtained from the
// pre-upload call, so rclone progress reflects the real upload instead of
// ending at 100% while a webdav layer buffers the whole file.
package quark

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/rclone/rclone/backend/quark/api"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/config/configstruct"
	"github.com/rclone/rclone/fs/fshttp"
	"github.com/rclone/rclone/fs/hash"
	"github.com/rclone/rclone/lib/encoder"
	"github.com/rclone/rclone/lib/random"
	"golang.org/x/sync/singleflight"
)

const (
	apiURL  = "https://drive.quark.cn/1/clouddrive"
	referer = "https://pan.quark.cn/"
	pr      = "ucpro"

	// downloadSegmentSize is the length of each ranged GET issued against one
	// signed download URL. quark's CDN throttles long single-stream transfers
	// to roughly 100 KiB/s, while short ranges are served at full speed once
	// the signed URL has been exercised a few times. Sequential small segments
	// over one URL mirror OpenList's Downloader (Concurrency 3, PartSize 10MB)
	// and sustain multi-MiB/s throughput.
	downloadSegmentSize = 10 * 1024 * 1024

	// dirCacheTTL is how long a directory listing answers lookups. A copy
	// writes many small files into one directory, and without the cache every
	// upload reads the whole directory again to find the entry it just made.
	dirCacheTTL = 30 * time.Second

	// lookupPageSize is the page size of the newest-first probe that finds an
	// entry written a moment ago without reading the whole directory.
	lookupPageSize = 100

	// downloadPrefetch is how many consecutive files share one signing request.
	// A copy reads the files of a directory one after another.
	downloadPrefetch = 20

	// visibilityWait bounds how long an upload waits for its entry to appear in
	// the listing, which quark updates a moment after the commit.
	visibilityWait = 3 * time.Second

	// visibilityPoll is the interval between two listing probes of that wait.
	visibilityPoll = 200 * time.Millisecond

	// renameBackoffCap is the longest pause between two rename attempts, so a wait for
	// the index costs a handful of requests instead of one for each probe.
	renameBackoffCap = 2 * time.Second
)

// renameWait bounds how long a rename waits for the entry it names to settle, or
// for the entry that holds the name to leave. Both follow a commit by a moment, and
// a test lowers it to keep a refusal short.
var renameWait = 20 * time.Second

// Register with Fs
func init() {
	fs.Register(&fs.RegInfo{
		Name:        "quark",
		Description: "Quark Drive",
		NewFs:       NewFs,
		Options: []fs.Option{{
			Name:      "cookie",
			Help:      "The cookie used to log in, from your Quark account. It is rotated by rclone automatically when the API returns a new value.",
			Required:  true,
			Sensitive: true,
		}, {
			Name:    "root_folder_id",
			Help:    "ID of the root folder. Blank means the default \"My Drive\" folder id 0.",
			Default: "0",
		}, {
			Name:    "encoding",
			Help:    "The encoding for the backend. See the encoding section of the docs for more info.",
			Default: (encoder.Display | encoder.EncodeInvalidUtf8),
		}},
	})
}

// Options defines the configuration for this backend
type Options struct {
	Cookie       string               `config:"cookie"`
	RootFolderID string               `config:"root_folder_id"`
	Enc          encoder.MultiEncoder `config:"encoding"`
}

// Fs represents a remote Quark drive
type Fs struct {
	name     string
	root     string
	opt      Options
	features *fs.Features
	m        configmap.Mapper
	client   *api.Client

	mu     sync.Mutex
	dirIDs map[string]string      // remote dir path -> fid
	dirs   map[string]*dirListing // directory fid -> cached entries

	// listingFlight collapses concurrent reads of one directory listing, so a
	// burst of transfers in the same directory costs one read of it.
	listingFlight singleflight.Group
}

// NewFs constructs an Fs from the path, bucket:path
func NewFs(ctx context.Context, name, root string, m configmap.Mapper) (fs.Fs, error) {
	opt := new(Options)
	if err := configstruct.Set(m, opt); err != nil {
		return nil, err
	}
	if opt.Cookie == "" {
		return nil, fmt.Errorf("quark: the cookie option is required")
	}
	root = strings.Trim(root, "/")
	// Two http clients mirror OpenList's quark_uc setup. API and OSS upload
	// traffic may negotiate HTTP/2 (OpenList uses resty's default transport,
	// ForceAttemptHTTP2 on), but ranged CDN downloads must run HTTP/1.1:
	// quark's edge resets long HTTP/2 streams on the download hosts and Go
	// would multiplex concurrent streams onto one H2 connection, collapsing
	// them into a single throttle bucket (~1.4 MiB/s flat). OpenList's
	// downloader is a bare &http.Transport{} (HTTP/1.1-only) for the same
	// reason.
	httpClient := fshttp.NewClient(ctx)
	downloadClient := fshttp.NewClientCustom(ctx, func(t *http.Transport) {
		t.ForceAttemptHTTP2 = false
	})
	// fshttp stamps every request with "rclone/" (fs/fshttp/http.go RoundTrip
	// "Force user agent"), so quark's per-request User-Agent would be wiped.
	// A request filter is the one hook that runs after that stamping and lets
	// us send the quark PC client UA, which the API requires: /file/download
	// refuses large files with code 23018 unless the request carries it.
	installQuarkUA := func(hc *http.Client) {
		if tr, ok := hc.Transport.(*fshttp.Transport); ok {
			tr.SetRequestFilter(func(req *http.Request) {
				req.Header.Set("User-Agent", api.UserAgent)
			})
		}
	}
	installQuarkUA(httpClient)
	installQuarkUA(downloadClient)
	f := &Fs{
		name:   name,
		root:   root,
		opt:    *opt,
		m:      m,
		client: api.NewClient(ctx, httpClient, downloadClient, apiURL, referer, pr, opt.Cookie),
		dirIDs: map[string]string{},
	}
	f.client.SetCookiePersister(func() {
		newCookie := f.client.Cookie()
		if newCookie == f.opt.Cookie {
			return
		}
		f.m.Set("cookie", newCookie)
		config.SaveConfig()
	})
	f.features = (&fs.Features{
		ReadMimeType:            true,
		CanHaveEmptyDirectories: true,
		// The chunk writer streams each chunk exactly once without seeking,
		// so the core reads the source unbuffered with live progress.
		ChunkWriterDoesntSeek: true,
	}).Fill(ctx, f)

	// Resolve the root path (anchored at the drive root) to distinguish a
	// directory from a file. A root that can't be found is NOT an error:
	// rclone needs NewFs to succeed so it can create it on demand with
	// mkdir/copy; List reports "directory not found" instead. Only the file
	// case is returned as ErrorIsFile with the Fs pointing at the parent.
	if root != "" {
		switch _, err := f.resolvePath(ctx, root); err {
		case nil:
			// root is an existing directory - nothing to do
		case fs.ErrorDirNotFound:
			parent, leaf := splitRemote(root)
			if _, err2 := f.resolvePath(ctx, parent); err2 != nil {
				// the parent itself doesn't exist yet: leave the root
				// untouched so rclone creates the whole path lazily
				return f, nil
			}
			f.root = parent
			if leaf != "" {
				if _, err3 := f.newObject(ctx, leaf); err3 == nil {
					return f, fs.ErrorIsFile
				}
			}
			f.root = root
		default:
			return nil, err
		}
	}
	return f, nil
}

// Name of the remote (as passed into NewFs)
func (f *Fs) Name() string {
	return f.name
}

// Root of the remote (as passed into NewFs)
func (f *Fs) Root() string {
	return f.root
}

// String converts this Fs to a string
func (f *Fs) String() string {
	return fmt.Sprintf("Quark drive root '%s'", f.root)
}

// Features returns the optional features of this Fs
func (f *Fs) Features() *fs.Features {
	return f.features
}

// Precision returns the precision of this remote
func (f *Fs) Precision() time.Duration {
	return fs.ModTimeNotSupported
}

// Hashes returns the supported hash set
func (f *Fs) Hashes() hash.Set {
	return hash.NewHashSet()
}

// splitRemote returns the parent dir and leaf name of a remote path
func splitRemote(remote string) (dir, leaf string) {
	remote = strings.Trim(remote, "/")
	slash := strings.LastIndex(remote, "/")
	if slash == -1 {
		return "", remote
	}
	return remote[:slash], remote[slash+1:]
}

// dirListing is one directory's cached entries, keyed by the name quark stores.
// The listing is immutable once built: a change replaces it, so a reader holds a
// consistent snapshot without keeping the lock. A listing built from a page of
// the newest entries is not complete: it can answer for those names, but a name
// it does not hold may still exist further down the directory.
type dirListing struct {
	files    map[string]api.File
	order    []string // names in listing order, newest first
	complete bool     // every entry of the directory is present
	expires  time.Time
}

// slice returns the entries in listing order.
func (l *dirListing) slice() []api.File {
	files := make([]api.File, 0, len(l.order))
	for _, name := range l.order {
		files = append(files, l.files[name])
	}
	return files
}

// window returns the fids of up to n files from name onward in listing order, or
// nil when name is not part of the listing.
func (l *dirListing) window(name string, n int) []string {
	start := -1
	for i, other := range l.order {
		if other == name {
			start = i
			break
		}
	}
	if start < 0 {
		return nil
	}
	fids := make([]string, 0, n)
	for _, other := range l.order[start:] {
		file, ok := l.files[other]
		if !ok || !file.File {
			continue
		}
		fids = append(fids, file.Fid)
		if len(fids) == n {
			break
		}
	}
	return fids
}

// storeDir caches a listing, keeping the first entry of a repeated name.
func (f *Fs) storeDir(fid string, files []api.File, complete bool) {
	listing := &dirListing{
		files:    make(map[string]api.File, len(files)),
		order:    make([]string, 0, len(files)),
		complete: complete,
		expires:  time.Now().Add(dirCacheTTL),
	}
	for _, file := range files {
		if _, seen := listing.files[file.FileName]; seen {
			continue
		}
		listing.files[file.FileName] = file
		listing.order = append(listing.order, file.FileName)
	}
	f.mu.Lock()
	if f.dirs == nil {
		f.dirs = map[string]*dirListing{}
	}
	f.dirs[fid] = listing
	f.mu.Unlock()
}

// cachedDir returns the listing of a directory while it is still fresh.
func (f *Fs) cachedDir(fid string) (*dirListing, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	listing, ok := f.dirs[fid]
	if !ok || time.Now().After(listing.expires) {
		return nil, false
	}
	return listing, true
}

// mergeDir puts the entries of a page ahead of the cached ones, so a freshly
// probed entry replaces the stale one of the same name. The result stays as
// complete as the listing it extends.
func (f *Fs) mergeDir(fid string, files []api.File) {
	merged := append([]api.File(nil), files...)
	complete := false
	if listing, ok := f.cachedDir(fid); ok {
		merged = append(merged, listing.slice()...)
		complete = listing.complete
	}
	f.storeDir(fid, merged, complete)
}

// dropName removes one name from a cached listing.
func (f *Fs) dropName(fid, name string) {
	listing, ok := f.cachedDir(fid)
	if !ok {
		return
	}
	files := make([]api.File, 0, len(listing.order))
	for _, file := range listing.slice() {
		if file.FileName != name {
			files = append(files, file)
		}
	}
	f.storeDir(fid, files, listing.complete)
}

// putName writes one entry into a cached listing, or leaves the cache alone when
// the directory was never listed.
func (f *Fs) putName(fid string, file api.File) {
	listing, ok := f.cachedDir(fid)
	if !ok {
		return
	}
	f.storeDir(fid, append([]api.File{file}, listing.slice()...), listing.complete)
}

// listDir returns every entry of a directory, reading it once even when several
// transfers ask for it at the same time. A cached listing that holds only the
// newest page is not enough: a caller listing a directory needs all of it. A
// failed read is not cached, so the next caller retries.
func (f *Fs) listDir(ctx context.Context, fid string) ([]api.File, error) {
	if listing, ok := f.cachedDir(fid); ok && listing.complete {
		return listing.slice(), nil
	}
	loaded, err, _ := f.listingFlight.Do(fid, func() (interface{}, error) {
		if listing, ok := f.cachedDir(fid); ok && listing.complete {
			return listing.slice(), nil
		}
		files, err := f.client.GetFiles(ctx, fid)
		if err != nil {
			return nil, err
		}
		f.storeDir(fid, files, true)
		return files, nil
	})
	if err != nil {
		return nil, err
	}
	files, ok := loaded.([]api.File)
	if !ok {
		return nil, fmt.Errorf("quark: unexpected listing type %T", loaded)
	}
	return files, nil
}

// lookup returns the entry named name inside a directory. A fresh cache answers
// without a request; otherwise the newest page is probed first, because an entry
// written a moment ago is at its head, and the whole directory is read only when
// the name is older than that page.
func (f *Fs) lookup(ctx context.Context, fid, name string, fresh bool) (api.File, error) {
	if file, found := f.cachedEntry(fid, name); found {
		return file, nil
	}
	if !fresh && f.cacheSettles(fid) {
		return api.File{}, fs.ErrorObjectNotFound
	}
	file, found, err := f.probeNewest(ctx, fid, name)
	if err != nil {
		return api.File{}, err
	}
	if found {
		return file, nil
	}
	return f.scanDir(ctx, fid, name)
}

// cachedEntry returns the entry a fresh listing holds for name.
func (f *Fs) cachedEntry(fid, name string) (api.File, bool) {
	listing, ok := f.cachedDir(fid)
	if !ok {
		return api.File{}, false
	}
	file, found := listing.files[name]
	return file, found
}

// cacheSettles reports whether the cached listing holds every entry of the
// directory, so a name it lacks does not exist.
func (f *Fs) cacheSettles(fid string) bool {
	listing, ok := f.cachedDir(fid)
	return ok && listing.complete
}

// probeNewest looks for name on the newest page of a directory.
func (f *Fs) probeNewest(ctx context.Context, fid, name string) (api.File, bool, error) {
	page, _, err := f.client.ListPage(ctx, fid, 1, lookupPageSize)
	if err != nil {
		return api.File{}, false, err
	}
	file, found := findFile(page, name)
	if found {
		f.mergeDir(fid, page)
	}
	return file, found, nil
}

// scanDir reads a whole directory and returns the entry named name.
func (f *Fs) scanDir(ctx context.Context, fid, name string) (api.File, error) {
	files, err := f.listDir(ctx, fid)
	if err != nil {
		return api.File{}, err
	}
	if file, found := findFile(files, name); found {
		return file, nil
	}
	return api.File{}, fs.ErrorObjectNotFound
}

// forgetObject drops a removed or moved object from its cached listing.
func (f *Fs) forgetObject(ctx context.Context, o *Object) {
	dir, leaf := splitRemote(o.remote)
	fid, err := f.resolveDir(ctx, dir)
	if err != nil {
		return
	}
	f.dropName(fid, f.opt.Enc.FromStandardName(leaf))
}

// rememberObject adds an object to the cached listing of its directory.
func (f *Fs) rememberObject(ctx context.Context, o *Object) {
	dir, leaf := splitRemote(o.remote)
	fid, err := f.resolveDir(ctx, dir)
	if err != nil {
		return
	}
	file := o.info
	file.FileName = f.opt.Enc.FromStandardName(leaf)
	f.putName(fid, file)
}

// placeObject puts an entry under a name in its directory's cached listing,
// dropping any entry that held the same fid under another name.
func (f *Fs) placeObject(ctx context.Context, remote, fid string, size int64) {
	dir, leaf := splitRemote(remote)
	id, err := f.resolveDir(ctx, dir)
	if err != nil {
		return
	}
	listing, ok := f.cachedDir(id)
	if !ok {
		return
	}
	name := f.opt.Enc.FromStandardName(leaf)
	files := make([]api.File, 0, len(listing.order)+1)
	files = append(files, api.File{Fid: fid, FileName: name, Size: size, File: true})
	for _, file := range listing.slice() {
		if file.Fid == fid || file.FileName == name {
			continue
		}
		files = append(files, file)
	}
	f.storeDir(id, files, listing.complete)
}

// forgetDir drops the listing of a removed directory and its name from the
// listing of its parent.
func (f *Fs) forgetDir(ctx context.Context, dir, fid string) {
	f.mu.Lock()
	delete(f.dirs, fid)
	f.mu.Unlock()
	parent, leaf := splitRemote(dir)
	if leaf == "" {
		return
	}
	parentID, err := f.resolveDir(ctx, parent)
	if err != nil {
		return
	}
	f.dropName(parentID, f.opt.Enc.FromStandardName(leaf))
}

// purgeDirs drops the resolved directory ids and the cached listings
func (f *Fs) purgeDirs() {
	f.mu.Lock()
	f.dirIDs = map[string]string{}
	f.dirs = map[string]*dirListing{}
	f.mu.Unlock()
}

// dirKey returns the drive-root-anchored path for a dir relative to the
// root of this Fs. "" (the empty remote path) is the root of this Fs.
func (f *Fs) dirKey(dir string) string {
	return strings.Trim(path.Join(strings.Trim(f.root, "/"), strings.Trim(dir, "/")), "/")
}

// resolveDir returns the fid for a remote dir path ("" = the root of this
// Fs) relative to the root of this Fs. Nothing is created.
func (f *Fs) resolveDir(ctx context.Context, dir string) (string, error) {
	return f.resolvePath(ctx, f.dirKey(dir))
}

// resolveDirCreate returns the fid for a remote dir path, creating any
// missing ancestors first so uploads can target not-yet-existing trees.
func (f *Fs) resolveDirCreate(ctx context.Context, dir string) (string, error) {
	id, err := f.resolveDir(ctx, dir)
	if err == nil {
		return id, nil
	}
	if err != fs.ErrorDirNotFound {
		return "", err
	}
	if err := f.Mkdir(ctx, dir); err != nil {
		return "", err
	}
	return f.resolveDir(ctx, dir)
}

// setDirID records the fid of a path, building the map when it is still empty.
func (f *Fs) setDirID(path, id string) {
	f.mu.Lock()
	if f.dirIDs == nil {
		f.dirIDs = map[string]string{}
	}
	f.dirIDs[path] = id
	f.mu.Unlock()
}

// resolvePath returns the fid for a dir path anchored at the drive root
// ("" = root folder). Resulting ids are cached. Nothing is created.
func (f *Fs) resolvePath(ctx context.Context, full string) (string, error) {
	full = strings.Trim(full, "/")
	f.mu.Lock()
	if id, ok := f.dirIDs[full]; ok {
		f.mu.Unlock()
		return id, nil
	}
	f.mu.Unlock()
	if full == "" {
		id := f.opt.RootFolderID
		f.setDirID("", id)
		return id, nil
	}
	parent, leaf := splitRemote(full)
	parentID, err := f.resolvePath(ctx, parent)
	if err != nil {
		return "", err
	}
	id, err := f.findDirChild(ctx, parentID, f.opt.Enc.FromStandardName(leaf))
	if err != nil {
		return "", err
	}
	f.setDirID(full, id)
	return id, nil
}

// findDirChild returns the fid of the directory entry named name inside
// parentID, or fs.ErrorDirNotFound
func (f *Fs) findDirChild(ctx context.Context, parentID, name string) (string, error) {
	file, err := f.lookup(ctx, parentID, name, false)
	if errors.Is(err, fs.ErrorObjectNotFound) {
		return "", fs.ErrorDirNotFound
	}
	if err != nil {
		return "", err
	}
	if file.File {
		return "", fs.ErrorDirNotFound
	}
	return file.Fid, nil
}

// List the objects and directories in dir into entries
func (f *Fs) List(ctx context.Context, dir string) (entries fs.DirEntries, err error) {
	id, err := f.resolveDir(ctx, dir)
	if err != nil {
		return nil, err
	}
	files, err := f.listDir(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("quark: list %q: %w", dir, err)
	}
	base := strings.Trim(dir, "/")
	for i := range files {
		file := &files[i]
		name := f.opt.Enc.ToStandardName(file.FileName)
		remote := name
		if base != "" {
			remote = base + "/" + name
		}
		if file.File {
			entries = append(entries, newObject(f, remote, *file))
		} else {
			entries = append(entries, fs.NewDir(remote, time.UnixMilli(file.UpdatedAt)))
		}
	}
	return entries, nil
}

// newObject returns an Object for remote or fs.ErrorObjectNotFound.
//
// The error return is fs.Object, not *Object, deliberately. A nil *Object
// boxed into the interface is not == nil, so a caller that nil-checks the
// object instead of the error -- union's upstream.WrapObject does exactly
// that -- wraps a nil and only panics much later inside Size(). Returning
// the interface keeps "not found" a true nil. Every upstream rclone backend
// (azureblob, b2, s3, drive, local, mega) uses this shape.
func (f *Fs) newObject(ctx context.Context, remote string) (fs.Object, error) {
	return f.objectAt(ctx, remote, false)
}

// objectAt returns the object at remote. fresh forces the lookup past the cached
// listing, for an entry an upload has just created.
func (f *Fs) objectAt(ctx context.Context, remote string, fresh bool) (fs.Object, error) {
	dir, leaf := splitRemote(remote)
	if leaf == "" {
		return nil, fs.ErrorObjectNotFound
	}
	parentID, err := f.resolveDir(ctx, dir)
	if err != nil {
		// A missing parent means the object cannot exist either. Report
		// object-not-found so rclone's copy flow proceeds and creates the
		// directory on demand; resolveDirCreate handles it at upload time.
		return nil, fs.ErrorObjectNotFound
	}
	file, err := f.lookup(ctx, parentID, f.opt.Enc.FromStandardName(leaf), fresh)
	if errors.Is(err, fs.ErrorObjectNotFound) {
		return nil, fs.ErrorObjectNotFound
	}
	if err != nil {
		return nil, err
	}
	if !file.File {
		return nil, fs.ErrorIsDir
	}
	return newObject(f, remote, file), nil
}

// NewObject finds the Object at remote.
func (f *Fs) NewObject(ctx context.Context, remote string) (fs.Object, error) {
	return f.newObject(ctx, remote)
}

// Mkdir creates the directory if it doesn't exist, creating parents as
// needed. dir is relative to the root of this Fs; "" means the root itself.
func (f *Fs) Mkdir(ctx context.Context, dir string) error {
	full := strings.Trim(path.Join(strings.Trim(f.root, "/"), strings.Trim(dir, "/")), "/")
	if full == "" {
		return nil
	}
	parts := strings.Split(full, "/")
	cur := ""
	for _, part := range parts {
		if part == "" {
			continue
		}
		next := strings.Trim(strings.Join([]string{cur, part}, "/"), "/")
		if _, err := f.resolvePath(ctx, next); err == nil {
			cur = next
			continue
		} else if err != fs.ErrorDirNotFound {
			return err
		}
		parentID, err := f.resolvePath(ctx, cur)
		if err != nil {
			return err
		}
		fid, err := f.client.MakeDir(ctx, part, parentID)
		if err != nil {
			if api.IsDirExists(err) {
				// Another transfer created it first. Resolve it and keep
				// walking the chain, so the levels below are created too.
				if _, err := f.resolvePath(ctx, next); err == nil {
					cur = next
					continue
				}
			}
			return fmt.Errorf("quark: mkdir %q: %w", next, err)
		}
		f.setDirID(next, fid)
		f.putName(parentID, api.File{Fid: fid, FileName: part, File: false})
		cur = next
	}
	return nil
}

// Rmdir removes the directory if it is empty
func (f *Fs) Rmdir(ctx context.Context, dir string) error {
	id, err := f.resolveDir(ctx, dir)
	if err != nil {
		return err
	}
	if err := f.client.Delete(ctx, id); err != nil {
		return fmt.Errorf("quark: rmdir %q: %w", dir, err)
	}
	f.forgetDir(ctx, dir, id)
	return nil
}

// Purge removes the directory dir and all its contents. Quark deletes a
// folder (and everything under it) server-side in a single call.
func (f *Fs) Purge(ctx context.Context, dir string) error {
	id, err := f.resolveDir(ctx, dir)
	if err != nil {
		return err
	}
	if err := f.client.Delete(ctx, id); err != nil {
		return fmt.Errorf("quark: purge %q: %w", dir, err)
	}
	f.forgetDir(ctx, dir, id)
	return nil
}

// DirCacheFlush resets the directory cache - used in testing
func (f *Fs) DirCacheFlush() {
	f.purgeDirs()
}

// Move moves src to this remote, or within this remote
func (f *Fs) Move(ctx context.Context, src fs.Object, remote string) (fs.Object, error) {
	o, ok := src.(*Object)
	if !ok {
		return nil, fmt.Errorf("quark: can't move non-quark object %T", src)
	}

	if err := f.moveEntry(ctx, o, remote); err != nil {
		return nil, err
	}

	f.forgetObject(ctx, o)
	oo := *o
	oo.remote = remote
	f.rememberObject(ctx, &oo)
	return &oo, nil
}

// moveEntry renames the object inside its folder, or moves it to another folder and names
// it there, depending on where the two paths point.
func (f *Fs) moveEntry(ctx context.Context, o *Object, remote string) error {
	srcDir, srcLeaf := splitRemote(o.remote)
	dstDir, dstLeaf := splitRemote(remote)

	if o.fs == f && srcDir == dstDir {
		// Both paths are relative to this root, so a rename is all that is left.
		return f.renameEntry(ctx, o, srcLeaf, dstLeaf)
	}

	// The two paths are relative to their own roots, so the same string can mean a
	// different folder on each side and comparing them would read a cross-root move as
	// "the file is already there": no API call and a success for a transfer that never
	// happened. A fid names a folder anywhere in the account, so each side resolves its
	// own path and the folder ids are what /file/move compares.
	srcID, err := o.fs.resolveDir(ctx, srcDir)
	if err != nil {
		return err
	}
	dstID, err := f.resolveDir(ctx, dstDir)
	if err != nil {
		return err
	}
	if srcID != dstID {
		if err := f.client.Move(ctx, o.info.Fid, dstID); err != nil {
			return fmt.Errorf("quark: move %q: %w", o, err)
		}
	}
	return f.renameEntry(ctx, o, srcLeaf, dstLeaf)
}

// renameEntry gives the object another name in its folder, when the name changes.
func (f *Fs) renameEntry(ctx context.Context, o *Object, from, to string) error {
	if from == to {
		return nil
	}
	if err := f.client.Rename(ctx, o.info.Fid, f.opt.Enc.FromStandardName(to)); err != nil {
		return fmt.Errorf("quark: rename %q: %w", o, err)
	}
	return nil
}

// DirMove moves a directory
func (f *Fs) DirMove(ctx context.Context, srcFs fs.Fs, srcRemote, dstRemote string) error {
	if srcFs != f {
		return fs.ErrorCantDirMove
	}
	srcID, err := f.resolveDir(ctx, srcRemote)
	if err != nil {
		return err
	}
	srcDir, _ := splitRemote(srcRemote)
	dstDir, dstLeaf := splitRemote(dstRemote)
	leaf := f.opt.Enc.FromStandardName(dstLeaf)
	if err := f.client.Rename(ctx, srcID, leaf); err != nil {
		return fmt.Errorf("quark: dir rename %q: %w", srcRemote, err)
	}
	if srcDir != dstDir {
		dstDirID, err := f.resolveDir(ctx, dstDir)
		if err != nil {
			return err
		}
		if err := f.client.Move(ctx, srcID, dstDirID); err != nil {
			return fmt.Errorf("quark: dir move %q: %w", srcRemote, err)
		}
		f.dropName(dstDirID, leaf)
	}
	f.forgetDir(ctx, srcRemote, srcID)
	if dstDirID, err := f.resolveDir(ctx, dstDir); err == nil {
		f.putName(dstDirID, api.File{Fid: srcID, FileName: leaf, File: false})
	}
	return nil
}

// About gets quota information
func (f *Fs) About(ctx context.Context) (*fs.Usage, error) {
	m, err := f.client.Member(ctx)
	if err != nil {
		return nil, err
	}
	return &fs.Usage{
		Total: fs.NewUsageValue(m.Data.TotalCapacity),
		Used:  fs.NewUsageValue(m.Data.UseCapacity),
	}, nil
}

// Object describes a file
type Object struct {
	fs     *Fs
	remote string
	info   api.File
}

func newObject(f *Fs, remote string, info api.File) *Object {
	return &Object{fs: f, remote: remote, info: info}
}

// Fs returns read only access to the Fs that this object is part of
func (o *Object) Fs() fs.Info {
	return o.fs
}

// Remote returns the remote path
func (o *Object) Remote() string {
	return o.remote
}

// String returns a description of the Object
func (o *Object) String() string {
	return o.remote
}

// ModTime returns the time the object was modified
//
// This is the server assigned updated_at. Quark has no endpoint to set the
// modification time, which is why the backend reports ModTimeNotSupported
// precision: this value is informational only and never used for decisions.
func (o *Object) ModTime(ctx context.Context) time.Time {
	return time.UnixMilli(o.info.UpdatedAt)
}

// Size returns the size of the object
func (o *Object) Size() int64 {
	return o.info.Size
}

// Storable says whether this object can be stored
func (o *Object) Storable() bool {
	return true
}

// SetModTime sets the metadata on the object to set the modification date
func (o *Object) SetModTime(ctx context.Context, t time.Time) error {
	return fs.ErrorCantSetModTime
}

// Hash returns the SHA-, MD5- or MurmurHash3 sum of a file
func (o *Object) Hash(ctx context.Context, ty hash.Type) (string, error) {
	return "", hash.ErrUnsupported
}

// ID returns the ID of the Object if known, or "" if it does not exist
func (o *Object) ID(ctx context.Context) (string, error) {
	return o.info.Fid, nil
}

// MimeType returns the MIME type of an object
func (o *Object) MimeType(ctx context.Context) string {
	return mime.TypeByExtension(path.Ext(o.remote))
}

// Remove this object
func (o *Object) Remove(ctx context.Context) error {
	if err := o.fs.client.Delete(ctx, o.info.Fid); err != nil {
		return fmt.Errorf("quark: delete %q: %w", o.remote, err)
	}
	o.fs.forgetObject(ctx, o)
	return nil
}

// Update uploads new content for an existing object. Quark cannot modify a file
// in place: an upload whose name is taken is stored beside it as "name(1)" and
// the previous entry is trashed, so the new version is uploaded under a temporary
// name and takes the canonical one once the old entry is gone. A failed upload
// leaves the previous version untouched.
func (o *Object) Update(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) error {
	size := src.Size()
	if size < 0 {
		return fmt.Errorf("quark: cannot update object %q with unknown size", o.remote)
	}
	temp := tempRemote(o.remote)
	fid, err := o.fs.uploadUnique(ctx, temp, size, fs.MimeType(ctx, src), in)
	if err != nil {
		return err
	}
	return o.fs.replaceEntry(ctx, o, fid, size)
}

// tempRemote returns a name beside remote that no other transfer shares. The
// extension is dropped so a leftover of an interrupted update is never read as
// the metadata of the folder it sits in.
func tempRemote(remote string) string {
	dir, _ := splitRemote(remote)
	name := "rclone-tmp-" + random.String(12) + ".tmp"
	if dir == "" {
		return name
	}
	return dir + "/" + name
}

// replaceEntry gives remote the bytes an upload committed under a temporary name,
// whose fid the server named. The previous entry moves aside first: quark refuses a
// name that an entry still holds, and leaves the name empty when that entry is
// removed, so removing it before the rename would lose the file if the rename then
// failed. The moved-aside entry is removed once remote carries the new bytes, and
// put back if that rename fails.
func (f *Fs) replaceEntry(ctx context.Context, o *Object, fid string, size int64) error {
	canonical := o.remote
	dir, leaf := splitRemote(canonical)
	name := f.opt.Enc.FromStandardName(leaf)
	aside := trashName()

	if err := f.renameCommitted(ctx, o.info.Fid, aside); err != nil {
		return fmt.Errorf("quark: move the previous %q aside: %w", canonical, err)
	}
	if err := f.renameCommitted(ctx, fid, name); err != nil {
		if back := f.renameCommitted(ctx, o.info.Fid, name); back != nil {
			return fmt.Errorf("quark: name the committed %q: %w; the previous entry stays under %q", canonical, err, aside)
		}
		return fmt.Errorf("quark: name the committed %q: %w; %s", canonical, err, f.describeHolder(ctx, dir, name))
	}
	f.forgetObject(ctx, o)
	if err := f.client.Delete(ctx, o.info.Fid); err != nil && !api.IsAlreadyGone(err) {
		fs.Debugf(canonical, "quark: the replaced entry stays under %q: %v", aside, err)
	}
	f.placeObject(ctx, canonical, fid, size)
	o.info.Fid = fid
	o.info.Size = size
	o.info.FileName = name
	o.info.UpdatedAt = time.Now().UnixMilli()
	return nil
}

// trashName returns the name an entry is moved to while it waits to be removed.
// The extension marks it as residue, which a reader of a day folder skips.
func trashName() string {
	return "rclone-old-" + random.String(12) + ".tmp"
}

// describeHolder reports which entry the server says holds a name a rename could not
// take. The fid and the size separate a name still held by the entry the replacement
// moved away from one an outside writer took.
func (f *Fs) describeHolder(ctx context.Context, dir, name string) string {
	dirID, err := f.resolveDir(ctx, dir)
	if err != nil {
		return "the name could not be read back"
	}
	page, _, err := f.client.ListPage(ctx, dirID, 1, lookupPageSize)
	if err != nil {
		return fmt.Sprintf("the name could not be read back: %v", err)
	}
	holder, held := findFile(page, name)
	if !held {
		return "no entry of the newest page holds the name"
	}
	return fmt.Sprintf("the name holds %s with %d bytes", holder.Fid, holder.Size)
}

// renameCommitted gives a fid a name, retrying while the server finishes committing
// the entry it names or the removal of the entry that held it. quark reports a name
// still in use with codeNameConflict, which clears once the index catches up, so the
// retry backs off up to renameWait instead of spending the same interval on every
// attempt.
func (f *Fs) renameCommitted(ctx context.Context, fid, name string) error {
	deadline := time.Now().Add(renameWait)
	delay := visibilityPoll
	for {
		err := f.client.Rename(ctx, fid, name)
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
		if delay < renameBackoffCap {
			delay *= 2
		}
	}
}

// Open opens the file for read. The requested span is served as a chain of
// small ranged GETs (see downloadSegmentSize) over one signed URL cached per
// fid, so the CDN never throttles the transfer to its cold rate.
func (o *Object) Open(ctx context.Context, options ...fs.OpenOption) (io.ReadCloser, error) {
	start := int64(0)
	end := o.info.Size - 1
	for _, option := range options {
		switch x := option.(type) {
		case *fs.RangeOption:
			start = x.Start
			if x.End >= 0 {
				end = x.End
			}
		case *fs.SeekOption:
			start = x.Offset
		}
	}
	signedURL, err := o.fs.downloadURL(ctx, o)
	if err != nil {
		return nil, err
	}
	return &segmentDownload{ctx: ctx, o: o, url: signedURL, offset: start, end: end}, nil
}

// downloadURL returns a signed URL for o. When the directory listing is cached it
// signs a window of consecutive entries in one request, because a copy reads the
// files of a directory one after another.
func (f *Fs) downloadURL(ctx context.Context, o *Object) (string, error) {
	if url, ok := f.client.CachedDownloadURL(o.info.Fid); ok {
		return url, nil
	}
	fids := []string{o.info.Fid}
	dir, leaf := splitRemote(o.remote)
	if id, err := f.resolveDir(ctx, dir); err == nil {
		if listing, ok := f.cachedDir(id); ok {
			if window := listing.window(f.opt.Enc.FromStandardName(leaf), downloadPrefetch); len(window) > 0 {
				fids = window
			}
		}
	}
	urls, err := f.client.DownloadURLs(ctx, fids)
	if err != nil {
		return "", err
	}
	url := urls[o.info.Fid]
	if url == "" && len(fids) > 1 {
		// The server answers one entry per fid it still holds, so a prefetched
		// fid that is gone leaves the batch shorter than the request and the
		// entries can no longer be matched by position.
		urls, err = f.client.DownloadURLs(ctx, []string{o.info.Fid})
		if err != nil {
			return "", err
		}
		url = urls[o.info.Fid]
	}
	if url == "" {
		return "", fmt.Errorf("quark: no download url for %q", o.remote)
	}
	return url, nil
}

// segmentDownload serves the byte span [offset, end] of a quark object by
// chaining small ranged GETs over a single signed download URL. Keeping one
// URL per file lets it warm up: quark's CDN serves short ranges at full speed
// once a signature has been used a few times, instead of the ~100 KiB/s rate
// it enforces on cold long-lived transfers.
type segmentDownload struct {
	ctx      context.Context
	o        *Object
	url      string // signed download URL (replaced when re-signed after a 4xx)
	offset   int64  // absolute offset of the next byte to serve
	end      int64  // absolute end of the requested span (inclusive)
	body     io.ReadCloser
	segStart int64 // absolute start of the current segment
	segEnd   int64 // absolute end of the current segment
}

// Read serves the next bytes, starting the next segment when the current
// ranged response is exhausted.
func (r *segmentDownload) Read(p []byte) (int, error) {
	for {
		if r.body == nil {
			if r.offset > r.end {
				return 0, io.EOF
			}
			r.segStart = r.offset
			r.segEnd = min(r.offset+downloadSegmentSize-1, r.end, r.o.info.Size-1)
			res, url, err := r.o.downloadSegment(r.ctx, r.url, r.segStart, r.segEnd)
			if err != nil {
				return 0, err
			}
			r.body = res.Body
			r.url = url
		}
		n, err := r.body.Read(p)
		if n > 0 {
			r.offset += int64(n)
			if err == io.EOF {
				err = nil
			}
			return n, err
		}
		_ = r.body.Close()
		r.body = nil
		if err != io.EOF {
			return 0, err
		}
		if r.offset <= r.segEnd {
			return 0, fmt.Errorf("quark: download segment %d-%d truncated at byte %d", r.segStart, r.segEnd, r.offset)
		}
	}
}

// Close aborts the active segment response.
func (r *segmentDownload) Close() error {
	if r.body != nil {
		return r.body.Close()
	}
	return nil
}

// downloadSegment issues one ranged GET over a signed download URL. A 4xx
// answer (for example a stale or cold signature) drops the cached URL, signs a
// fresh one and retries the segment once; any other status that is not 206
// means the server ignored the Range and is reported as fs.ErrorRangeIgnored.
func (o *Object) downloadSegment(ctx context.Context, url string, start, end int64) (*http.Response, string, error) {
	headers := make(http.Header)
	headers.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
	for attempt := 0; ; attempt++ {
		res, err := o.fs.client.Download(ctx, url, headers)
		if err != nil {
			return nil, "", err
		}
		if res.StatusCode != http.StatusPartialContent {
			_, _ = io.Copy(io.Discard, res.Body)
			_ = res.Body.Close()
			if res.StatusCode >= 400 && res.StatusCode < 500 && attempt == 0 {
				o.fs.client.DropDownloadURL(o.info.Fid)
				fresh, err := o.fs.client.DownloadURL(ctx, o.info.Fid)
				if err != nil {
					return nil, "", err
				}
				url = fresh
				continue
			}
			return nil, "", fs.ErrorRangeIgnored
		}
		return res, url, nil
	}
}
