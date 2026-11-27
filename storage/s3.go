package storage

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// S3Config locates a storage in an S3-compatible service.
type S3Config struct {
	Endpoint  string // host[:port], no scheme
	Insecure  bool   // plain HTTP, for local test servers
	Region    string // may be empty, then looked up
	AccessKey string
	SecretKey string
	Bucket    string
	Prefix    string // directory inside the bucket, may be empty
}

// S3 is a Backend over an S3 bucket prefix.
type S3 struct {
	c      *minio.Client
	bucket string
	prefix string // "" or "dir/"
	keyID  string // the access key, for messages; not the secret
	// Warn is told, once, when the server refuses to copy a byte range
	// and splits go through the client. nil prints to stderr.
	Warn func(msg string)
	// Retry is told about every failed attempt of a request that the
	// client sends again. nil prints to stderr.
	Retry  func(Retry)
	warned sync.Once
	sent   atomic.Int64 // bytes of request bodies, see Sent
}

// Retry is a failed attempt of a request that the client sends again. It
// does so by itself, up to attempts times, and without a word a server
// that does not answer looks like a hung program for as many minutes.
type Retry struct {
	Request string // what the request was about: "PUT s3://bucket/prefix/db/1"
	Part    int    // the part of a multipart upload, 0 for none
	Attempt int    // the attempt that failed, counted from 1
	Of      int    // attempts in all
	Why     string
}

func (r Retry) String() string {
	part := ""
	if r.Part > 0 {
		part = fmt.Sprintf(", part %d", r.Part)
	}
	return fmt.Sprintf("storage: %s%s: attempt %d of %d failed: %s", r.Request, part, r.Attempt, r.Of, r.Why)
}

// partSize is the size of multipart upload parts for streams of unknown
// length. The client buffers one part in memory.
const partSize = 16 << 20

// attempts is how many times the client sends a request that fails in a
// way worth another try: no answer, a broken connection, a 5xx.
const attempts = 10

// OpenS3 prepares a client; nothing is sent until the first operation.
func OpenS3(cfg S3Config) (*S3, error) {
	tr, err := minio.DefaultTransport(!cfg.Insecure)
	if err != nil {
		return nil, fmt.Errorf("storage: s3 endpoint %s: %w", cfg.Endpoint, err)
	}
	watch := &retryWatch{next: tr, failed: map[string]int{}}
	c, err := minio.New(cfg.Endpoint, &minio.Options{
		Creds:      credentials.NewStaticV4(cfg.AccessKey, cfg.SecretKey, ""),
		Secure:     !cfg.Insecure,
		Region:     cfg.Region,
		Transport:  watch,
		MaxRetries: attempts,
	})
	if err != nil {
		return nil, fmt.Errorf("storage: s3 endpoint %s: %w", cfg.Endpoint, err)
	}
	prefix := strings.Trim(cfg.Prefix, "/")
	if prefix != "" {
		prefix += "/"
	}
	s := &S3{c: c, bucket: cfg.Bucket, prefix: prefix, keyID: cfg.AccessKey}
	watch.s = s
	return s, nil
}

// retryWatch is the transport of the client. It counts the failed
// attempts of each request and tells Retry about all but the last, whose
// error the operation returns. A failure is what the client tries again
// on: no response at all, or a status of retryStatus.
type retryWatch struct {
	next *http.Transport
	s    *S3

	mu     sync.Mutex
	failed map[string]int // by method, URL and range
}

// retryStatus are the statuses the client tries again on, as in
// retryableHTTPStatusCodes of minio-go.
var retryStatus = map[int]bool{408: true, 429: true, 499: true, 500: true, 502: true, 503: true, 504: true, 520: true}

func (w *retryWatch) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil && req.Body != http.NoBody {
		req = req.Clone(req.Context())
		req.Body = countedBody{counted{req.Body, &w.s.sent}, req.Body}
	}
	resp, err := w.next.RoundTrip(req)
	why := ""
	switch {
	case req.Context().Err() != nil: // the caller gave up: no other attempt
	case err != nil:
		why = err.Error()
		// The transport's words for its ResponseHeaderTimeout.
		if strings.Contains(why, "timeout awaiting response headers") {
			why = fmt.Sprintf("no answer from the server for %v", w.next.ResponseHeaderTimeout)
		}
	case retryStatus[resp.StatusCode]:
		why = "HTTP " + resp.Status
	}
	key := req.Method + " " + req.URL.String() + " " + req.Header.Get("Range")
	w.mu.Lock()
	n := 0
	if why != "" {
		n = w.failed[key] + 1
		w.failed[key] = n
	}
	if why == "" || n >= attempts {
		delete(w.failed, key)
	}
	w.mu.Unlock()
	if why != "" && n < attempts {
		what, part := w.s.request(req)
		w.s.retry(Retry{Request: what, Part: part, Attempt: n, Of: attempts, Why: why})
	}
	return resp, err
}

// Sent is the bytes of request bodies the transport has taken so far:
// the content of objects and of their parts, again for each attempt. They
// are in the socket's buffers by then, so it runs ahead of the network by
// at most their size.
func (s *S3) Sent() int64 { return s.sent.Load() }

// request says what req is about the way errors do, with s3:// names,
// and which part of a multipart upload it sends.
func (s *S3) request(req *http.Request) (string, int) {
	q := req.URL.Query()
	part, _ := strconv.Atoi(q.Get("partNumber"))
	// The bucket is the first element of the path, or in the host name.
	key := strings.TrimPrefix(strings.TrimPrefix(req.URL.Path, "/"), s.bucket+"/")
	if key == "" && q.Has("list-type") {
		return "list s3://" + s.bucket + "/" + q.Get("prefix"), part
	}
	return req.Method + " s3://" + s.bucket + "/" + key, part
}

func (s *S3) retry(r Retry) {
	if s.Retry != nil {
		s.Retry(r)
		return
	}
	fmt.Fprintln(os.Stderr, r)
}

func (s *S3) key(name string) (string, error) {
	if err := checkName(name); err != nil {
		return "", err
	}
	return s.prefix + name, nil
}

// at is where an object is, as a storage is written in the config, for
// messages: s3://bucket/prefix/name.
func (s *S3) at(name string) string { return "s3://" + s.bucket + "/" + s.prefix + name }

func isNoSuchKey(err error) bool {
	code := minio.ToErrorResponse(err).Code
	return code == "NoSuchKey" || code == "NotFound"
}

func (s *S3) Put(ctx context.Context, name string, r io.Reader, size int64) error {
	key, err := s.key(name)
	if err != nil {
		return err
	}
	// The payload is not signed: over HTTPS the client does not sign it
	// anyway, and over plain HTTP the streamed signature wraps the body in
	// aws-chunked encoding, which some clones do not decode. Content is
	// verified by hash when read back.
	opts := minio.PutObjectOptions{PartSize: partSize, DisableContentSha256: true}
	if _, err := s.c.PutObject(ctx, s.bucket, key, r, size, opts); err != nil {
		return fmt.Errorf("storage: put %s: %w", s.at(name), err)
	}
	return nil
}

func (s *S3) Get(ctx context.Context, name string, offset, length int64) (io.ReadCloser, error) {
	key, err := s.key(name)
	if err != nil {
		return nil, err
	}
	if length == 0 {
		return io.NopCloser(bytes.NewReader(nil)), nil
	}
	var opts minio.GetObjectOptions
	switch {
	case offset == 0 && length < 0:
	case length < 0:
		err = opts.SetRange(offset, 0)
	default:
		err = opts.SetRange(offset, offset+length-1)
	}
	if err != nil {
		return nil, fmt.Errorf("storage: get %s at %d, %d bytes: %w", s.at(name), offset, length, err)
	}
	body, size, etag, err := s.open(ctx, name, key, opts)
	if err != nil {
		return nil, err
	}
	end := int64(-1)
	if length > 0 {
		end = offset + length - 1
	}
	return &resumed{s: s, ctx: ctx, name: name, key: key, body: body, from: offset, end: end, size: size, etag: etag}, nil
}

// open sends the GET of an object or of a range of it, and returns the
// body with its length and the ETag of the object.
func (s *S3) open(ctx context.Context, name, key string, opts minio.GetObjectOptions) (io.ReadCloser, int64, string, error) {
	// One GET, so that a missing object fails here. Not the HEAD that
	// GetObject starts with: the answer to it has no body, and a refusal
	// comes as a bare "Access Denied." whatever the server's reason.
	body, info, _, err := minio.Core{Client: s.c}.GetObject(ctx, s.bucket, key, opts)
	if err != nil {
		if isNoSuchKey(err) {
			return nil, 0, "", notFound(s.at(name))
		}
		return nil, 0, "", fmt.Errorf("storage: get %s, range %q: %w", s.at(name), opts.Header().Get("Range"), err)
	}
	return body, info.Size, info.ETag, nil
}

// resumeWait is the pause before asking again for the rest of a body that
// broke off, times the attempt. A variable for the tests.
var resumeWait = time.Second

// resumed is the body of a GET that outlives its connection. The client
// sends a request again until the answer starts, and no further: a
// connection reset in the middle of a body would otherwise fail a read of
// hours. When the body breaks off, resumed asks for the rest of the range
// from where it stopped, of the same object by its ETag, up to attempts
// times in a row without a byte read.
type resumed struct {
	s         *S3
	ctx       context.Context
	name, key string
	body      io.ReadCloser
	from, end int64 // the range asked for; end < 0: to the end of the object
	size      int64 // of the body as first answered
	etag      string
	pos       int64 // bytes read
	failed    int   // attempts in a row that read nothing
}

func (r *resumed) Read(p []byte) (int, error) {
	for {
		if r.body == nil {
			if err := r.reopen(); err != nil {
				return 0, err
			}
		}
		n, err := r.body.Read(p)
		r.pos += int64(n)
		if n > 0 {
			r.failed = 0
		}
		// An end before the length the answer promised is a break too.
		if err == nil || err == io.EOF && r.pos >= r.size || r.ctx.Err() != nil {
			return n, err
		}
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		r.body.Close()
		r.body = nil
		if r.failed++; r.failed >= attempts {
			return n, fmt.Errorf("storage: get %s: after %d of %d bytes: %w", r.s.at(r.name), r.pos, r.size, err)
		}
		r.s.retry(Retry{Request: "GET s3://" + r.s.bucket + "/" + r.key, Attempt: r.failed, Of: attempts,
			Why: fmt.Sprintf("after %d of %d bytes: %v", r.pos, r.size, err)})
		if n > 0 {
			return n, nil
		}
	}
}

// reopen asks for what is left of the range.
func (r *resumed) reopen() error {
	select {
	case <-time.After(resumeWait * time.Duration(r.failed)):
	case <-r.ctx.Done():
		return r.ctx.Err()
	}
	var opts minio.GetObjectOptions
	start := r.from + r.pos
	var err error
	if r.end < 0 {
		err = opts.SetRange(start, 0)
	} else {
		err = opts.SetRange(start, r.end)
	}
	if err == nil && r.etag != "" {
		err = opts.SetMatchETag(r.etag)
	}
	if err != nil {
		return fmt.Errorf("storage: get %s from byte %d: %w", r.s.at(r.name), start, err)
	}
	body, size, _, err := r.s.open(r.ctx, r.name, r.key, opts)
	if err != nil {
		return err
	}
	if size != r.size-r.pos {
		body.Close()
		return fmt.Errorf("storage: get %s from byte %d: the server answered with %d bytes, want the %d left", r.s.at(r.name), start, size, r.size-r.pos)
	}
	r.body = body
	return nil
}

func (r *resumed) Close() error {
	if r.body == nil {
		return nil
	}
	return r.body.Close()
}

func (s *S3) Delete(ctx context.Context, name string) error {
	key, err := s.key(name)
	if err != nil {
		return err
	}
	if err := s.c.RemoveObject(ctx, s.bucket, key, minio.RemoveObjectOptions{}); err != nil && !isNoSuchKey(err) {
		return fmt.Errorf("storage: delete %s: %w", s.at(name), err)
	}
	return nil
}

func (s *S3) List(ctx context.Context, prefix string) ([]Object, error) {
	var out []Object
	for info := range s.c.ListObjects(ctx, s.bucket, minio.ListObjectsOptions{Prefix: s.prefix + prefix, Recursive: true}) {
		if info.Err != nil {
			return nil, s.listError(prefix, info.Err)
		}
		out = append(out, Object{Name: strings.TrimPrefix(info.Key, s.prefix), Size: info.Size})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (s *S3) listError(prefix string, err error) error {
	if minio.ToErrorResponse(err).Code == "NoSuchBucket" {
		return fmt.Errorf("storage: list %s: %w: %w", s.at(prefix), ErrNoBucket, err)
	}
	return fmt.Errorf("storage: list %s: %w", s.at(prefix), err)
}

// ListDir lists with the delimiter "/". A common prefix comes as an entry
// whose name ends with the delimiter; so does an object named prefix
// itself, which is no directory.
func (s *S3) ListDir(ctx context.Context, prefix string) ([]Object, []string, error) {
	var objs []Object
	var dirs []string
	for info := range s.c.ListObjects(ctx, s.bucket, minio.ListObjectsOptions{Prefix: s.prefix + prefix}) {
		if info.Err != nil {
			return nil, nil, s.listError(prefix, info.Err)
		}
		name := strings.TrimPrefix(info.Key, s.prefix)
		if name != prefix && strings.HasSuffix(name, "/") {
			dirs = append(dirs, name)
		} else {
			objs = append(objs, Object{Name: name, Size: info.Size})
		}
	}
	sort.Slice(objs, func(i, j int) bool { return objs[i].Name < objs[j].Name })
	sort.Strings(dirs)
	return objs, dirs, nil
}

// MakeBucket creates the bucket in the region of the config.
func (s *S3) MakeBucket(ctx context.Context) error {
	if err := s.c.MakeBucket(ctx, s.bucket, minio.MakeBucketOptions{}); err != nil {
		return fmt.Errorf("storage: create bucket %s with key %s: %w", s.bucket, s.keyID, err)
	}
	return nil
}

// Split composes each half from a byte range of src on the server:
// multipart uploads of UploadPartCopy, which the client cuts into parts of
// at most 5 GiB itself. A server that refuses, because it lacks the call
// or dislikes the object (Garage keeps tiny objects inline and will not
// copy from them), gets the half through the client instead, with one
// warning per run: it costs a download of up to the part and nothing in
// correctness, a failed compose leaves no object behind.
func (s *S3) Split(ctx context.Context, src string, offset int64, dstA, dstB string) error {
	srcKey, err := s.key(src)
	if err != nil {
		return err
	}
	info, err := s.c.StatObject(ctx, s.bucket, srcKey, minio.StatObjectOptions{})
	if isNoSuchKey(err) {
		return notFound(s.at(src))
	}
	if minio.ToErrorResponse(err).StatusCode == http.StatusForbidden {
		// The answer to HEAD has no body to give the reason in.
		return fmt.Errorf("storage: split %s: %w (an answer to HEAD gives no reason: the server may not know the key %s, or the key may not read bucket %s)", s.at(src), err, s.keyID, s.bucket)
	}
	if err != nil {
		return fmt.Errorf("storage: split %s: %w", s.at(src), err)
	}
	if offset <= 0 || offset >= info.Size {
		return fmt.Errorf("storage: split %s at %d: object has %d bytes", s.at(src), offset, info.Size)
	}
	for _, h := range []struct {
		name       string
		start, end int64 // inclusive
	}{{dstA, 0, offset - 1}, {dstB, offset, info.Size - 1}} {
		key, err := s.key(h.name)
		if err != nil {
			return err
		}
		from := minio.CopySrcOptions{Bucket: s.bucket, Object: srcKey, MatchRange: true, Start: h.start, End: h.end}
		_, err = s.c.ComposeObject(ctx, minio.CopyDestOptions{Bucket: s.bucket, Object: key}, from)
		if err != nil && ctx.Err() == nil {
			s.warnOnce(fmt.Sprintf("storage: the server did not copy a byte range of %s (%v); the splits it refuses go through the client, downloading up to a part each time", s.at(src), err))
			err = s.copyRange(ctx, src, h.start, h.end-h.start+1, h.name)
		}
		if err != nil {
			return fmt.Errorf("storage: split %s into %s: %w", s.at(src), h.name, err)
		}
	}
	return nil
}

func (s *S3) warnOnce(msg string) {
	s.warned.Do(func() {
		if s.Warn != nil {
			s.Warn(msg)
			return
		}
		fmt.Fprintln(os.Stderr, msg)
	})
}

// copyRange copies a byte range of an object into a new object through
// the client.
func (s *S3) copyRange(ctx context.Context, src string, offset, length int64, dst string) error {
	r, err := s.Get(ctx, src, offset, length)
	if err != nil {
		return err
	}
	defer r.Close()
	return s.Put(ctx, dst, r, length)
}
