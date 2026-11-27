package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/johannesboyne/gofakes3"
	"github.com/johannesboyne/gofakes3/backend/s3mem"
	"github.com/minio/minio-go/v7"
)

// TestS3Fake runs the scenario against an in-process gofakes3 server.
// TestS3FakeNoCopy runs the scenario on gofakes3 as it is, without
// UploadPartCopy: every split goes through the client after one warning.
func TestS3FakeNoCopy(t *testing.T) {
	backend := s3mem.New()
	if err := backend.CreateBucket("test"); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(gofakes3.New(backend, gofakes3.WithLogger(gofakes3.DiscardLog())).Server())
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	s, err := OpenS3(S3Config{Endpoint: u.Host, Insecure: true, Region: "us-east-1", AccessKey: "key", SecretKey: "secret", Bucket: "test"})
	if err != nil {
		t.Fatal(err)
	}
	var warnings []string
	s.Warn = func(msg string) { warnings = append(warnings, msg) }
	testBackend(t, s)
	if len(warnings) != 1 || !strings.Contains(warnings[0], "through the client") {
		t.Errorf("warnings: %q, want one about splitting through the client", warnings)
	}
}

func TestS3Fake(t *testing.T) {
	backend := s3mem.New()
	if err := backend.CreateBucket("test"); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(copyPartShim(backend, gofakes3.New(backend, gofakes3.WithLogger(gofakes3.DiscardLog())).Server()))
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	cfg := S3Config{Endpoint: u.Host, Insecure: true, Region: "us-east-1", AccessKey: "key", SecretKey: "secret", Bucket: "test", Prefix: "/back/ups/"}
	s, err := OpenS3(cfg)
	if err != nil {
		t.Fatal(err)
	}
	testBackend(t, s)
	// Another prefix in the same bucket is another storage.
	cfg.Prefix = "back/other"
	other, err := OpenS3(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if objs, err := other.List(context.Background(), ""); err != nil || len(objs) != 0 {
		t.Errorf("list of a sibling prefix: %v, %v", objs, err)
	}
	if objs, err := s.List(context.Background(), ""); err != nil || len(objs) == 0 || strings.HasPrefix(objs[0].Name, "back") {
		t.Errorf("names carry the storage prefix: %v, %v", objs, err)
	}
	// Errors say where, as the storage is written in the config.
	ctx := context.Background()
	if _, err := s.Get(ctx, "parts/missing", 0, -1); !errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), "s3://test/back/ups/parts/missing") {
		t.Errorf("get of a missing object: %v", err)
	}
	if err := s.Split(ctx, "parts/missing", 1, "parts/x", "parts/y"); !errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), "s3://test/back/ups/parts/missing") {
		t.Errorf("split of a missing object: %v", err)
	}
	cfg.Bucket, cfg.Prefix = "nope", "back/ups"
	missing, err := OpenS3(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := missing.List(ctx, ""); err == nil || !strings.Contains(err.Error(), "storage: list s3://nope/back/ups/: ") {
		t.Errorf("list in a missing bucket: %v", err)
	}
	if err := missing.Put(ctx, "meta", strings.NewReader("x"), 1); err == nil || !strings.Contains(err.Error(), "storage: put s3://nope/back/ups/meta: ") {
		t.Errorf("put into a missing bucket: %v", err)
	}
}

// TestS3Env runs the scenario against a real endpoint when
// SB_TEST_S3_ENDPOINT, SB_TEST_S3_BUCKET, SB_TEST_S3_ACCESS and
// SB_TEST_S3_SECRET are set, with SB_TEST_S3_INSECURE=1 for plain HTTP.
// It works under a fresh prefix and removes it afterwards.
func TestS3Env(t *testing.T) {
	endpoint := os.Getenv("SB_TEST_S3_ENDPOINT")
	if endpoint == "" {
		t.Skip("SB_TEST_S3_ENDPOINT is not set")
	}
	cfg := S3Config{
		Endpoint:  endpoint,
		Insecure:  os.Getenv("SB_TEST_S3_INSECURE") == "1",
		Region:    os.Getenv("SB_TEST_S3_REGION"),
		AccessKey: os.Getenv("SB_TEST_S3_ACCESS"),
		SecretKey: os.Getenv("SB_TEST_S3_SECRET"),
		Bucket:    os.Getenv("SB_TEST_S3_BUCKET"),
		Prefix:    fmt.Sprintf("simple-backuper-test-%d", time.Now().UnixNano()),
	}
	s, err := OpenS3(cfg)
	if err != nil {
		t.Fatal(err)
	}
	// SB_TEST_S3_MAKE_BUCKET=1 creates the bucket on a server just started
	// for the tests, which has none.
	if os.Getenv("SB_TEST_S3_MAKE_BUCKET") == "1" {
		ctx := context.Background()
		exists, err := s.c.BucketExists(ctx, cfg.Bucket)
		if err != nil {
			t.Fatal(err)
		}
		if !exists {
			if err := s.c.MakeBucket(ctx, cfg.Bucket, minio.MakeBucketOptions{Region: cfg.Region}); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Cleanup(func() {
		ctx := context.Background()
		objs, err := s.List(ctx, "")
		if err != nil {
			t.Error(err)
		}
		for _, o := range objs {
			if err := s.Delete(ctx, o.Name); err != nil {
				t.Error(err)
			}
		}
	})
	testBackend(t, s)
}

// copyPartShim adds UploadPartCopy, which gofakes3 lacks: it reads the
// source range from the backend, feeds it to the ordinary UploadPart
// handler and answers with the CopyPartResult document S3 would send.
func copyPartShim(backend gofakes3.Backend, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		src := r.Header.Get("X-Amz-Copy-Source")
		if r.Method != http.MethodPut || src == "" || r.URL.Query().Get("uploadId") == "" {
			next.ServeHTTP(w, r)
			return
		}
		src, err := url.PathUnescape(strings.TrimPrefix(src, "/"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		bucket, key, _ := strings.Cut(src, "/")
		var rng *gofakes3.ObjectRangeRequest
		if h := r.Header.Get("X-Amz-Copy-Source-Range"); h != "" {
			rng = &gofakes3.ObjectRangeRequest{}
			if _, err := fmt.Sscanf(h, "bytes=%d-%d", &rng.Start, &rng.End); err != nil {
				http.Error(w, "bad range "+h, http.StatusBadRequest)
				return
			}
		}
		obj, err := backend.GetObject(bucket, key, rng)
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		data, err := io.ReadAll(obj.Contents)
		obj.Contents.Close()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		plain := r.Clone(r.Context())
		for h := range plain.Header {
			if strings.HasPrefix(h, "X-Amz-Copy-Source") {
				plain.Header.Del(h)
			}
		}
		plain.Body = io.NopCloser(bytes.NewReader(data))
		plain.ContentLength = int64(len(data))
		plain.Header.Set("Content-Length", strconv.Itoa(len(data)))
		rec := httptest.NewRecorder()
		next.ServeHTTP(rec, plain)
		if rec.Code != http.StatusOK {
			w.WriteHeader(rec.Code)
			w.Write(rec.Body.Bytes())
			return
		}
		w.Header().Set("Content-Type", "application/xml")
		fmt.Fprintf(w, "<CopyPartResult><ETag>%s</ETag></CopyPartResult>", rec.Header().Get("ETag"))
	})
}

// TestS3Retries checks that every failed attempt but the last is told,
// with what it was about, and that a refusal of GET carries the server's
// reason rather than the bare "Access Denied." of an answer to HEAD.
func TestS3Retries(t *testing.T) {
	// The client waits between attempts; not here.
	unit, limit := minio.DefaultRetryUnit, minio.DefaultRetryCap
	minio.DefaultRetryUnit, minio.DefaultRetryCap = time.Millisecond, time.Millisecond
	t.Cleanup(func() { minio.DefaultRetryUnit, minio.DefaultRetryCap = unit, limit })
	backend := s3mem.New()
	if err := backend.CreateBucket("test"); err != nil {
		t.Fatal(err)
	}
	fake := gofakes3.New(backend, gofakes3.WithLogger(gofakes3.DiscardLog())).Server()
	var mu sync.Mutex
	failures := map[string]int{"/test/r/flaky": 2, "/test/r/db/1?partNumber=1": 1, "/test/r/dead": 100}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.URL.Path
		if p := r.URL.Query().Get("partNumber"); p != "" {
			key += "?partNumber=" + p
		}
		mu.Lock()
		fail := r.Method == http.MethodPut && failures[key] > 0
		if fail {
			failures[key]--
		}
		mu.Unlock()
		switch {
		case fail:
			w.WriteHeader(http.StatusServiceUnavailable)
		case key == "/test/r/denied": // to HEAD too, where the body goes unseen
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code><Message>Forbidden: No such key: GKnope</Message></Error>`)
		default:
			fake.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	s, err := OpenS3(S3Config{Endpoint: u.Host, Insecure: true, Region: "us-east-1", AccessKey: "key", SecretKey: "secret", Bucket: "test", Prefix: "r"})
	if err != nil {
		t.Fatal(err)
	}
	var told []string
	s.Retry = func(r Retry) {
		mu.Lock()
		told = append(told, r.String())
		mu.Unlock()
	}
	ctx := context.Background()
	if err := s.Put(ctx, "flaky", strings.NewReader("data"), 4); err != nil {
		t.Fatal(err)
	}
	if err := s.Put(ctx, "db/1", strings.NewReader("stream"), -1); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"storage: PUT s3://test/r/flaky: attempt 1 of 10 failed: HTTP 503 Service Unavailable",
		"storage: PUT s3://test/r/flaky: attempt 2 of 10 failed: HTTP 503 Service Unavailable",
		"storage: PUT s3://test/r/db/1, part 1: attempt 1 of 10 failed: HTTP 503 Service Unavailable",
	}
	if strings.Join(told, "\n") != strings.Join(want, "\n") {
		t.Errorf("told:\n%s\nwant:\n%s", strings.Join(told, "\n"), strings.Join(want, "\n"))
	}
	// A request failing every time: all its attempts but the last are
	// told, and the last one's error is the operation's.
	told = nil
	if err := s.Put(ctx, "dead", strings.NewReader("data"), 4); err == nil || !strings.Contains(err.Error(), "s3://test/r/dead") {
		t.Errorf("put that always fails: %v", err)
	}
	if len(told) != 9 || !strings.Contains(told[8], "attempt 9 of 10 failed") {
		t.Errorf("told %d times, the last %q; want 9, the last of attempt 9", len(told), told[len(told)-1])
	}
	told = nil
	if err := s.Put(ctx, "dead", strings.NewReader("data"), 4); err == nil || len(told) != 9 || !strings.Contains(told[0], "attempt 1 of 10") {
		t.Errorf("a new put of the same object counts from 1 again: %v, %q", err, told)
	}
	_, err = s.Get(ctx, "denied", 0, -1)
	if err == nil || !strings.Contains(err.Error(), "Forbidden: No such key: GKnope") || !strings.Contains(err.Error(), "s3://test/r/denied") {
		t.Errorf("get refused: %v, want the server's reason and the place", err)
	}
	r, err := s.Get(ctx, "flaky", 0, -1)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if got, err := io.ReadAll(r); err != nil || string(got) != "data" {
		t.Errorf("flaky reads back %q, %v", got, err)
	}
}

// TestS3NoAnswer checks the words for a server that takes a request and
// does not answer: the transport's ResponseHeaderTimeout.
func TestS3NoAnswer(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-release }))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) }) // runs first
	s := &S3{bucket: "test", prefix: "r/"}
	var told []Retry
	s.Retry = func(r Retry) { told = append(told, r) }
	w := &retryWatch{next: &http.Transport{ResponseHeaderTimeout: 50 * time.Millisecond}, s: s, failed: map[string]int{}}
	req, err := http.NewRequest(http.MethodPut, srv.URL+"/test/r/db/1?partNumber=3&uploadId=x", strings.NewReader("data"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.RoundTrip(req); err == nil {
		t.Fatal("no error from a server that does not answer")
	}
	want := Retry{Request: "PUT s3://test/r/db/1", Part: 3, Attempt: 1, Of: attempts, Why: "no answer from the server for 50ms"}
	if len(told) != 1 || told[0] != want {
		t.Errorf("told %+v, want %+v", told, want)
	}
}

// A bucket that does not exist is told apart, and created; a server that
// refuses gives its reason.
func TestS3MakeBucket(t *testing.T) {
	backend := s3mem.New()
	fake := gofakes3.New(backend, gofakes3.WithLogger(gofakes3.DiscardLog())).Server()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && strings.TrimSuffix(r.URL.Path, "/") == "/refused" {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code><Message>Key is not allowed to create buckets</Message></Error>`)
			return
		}
		fake.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	open := func(bucket string) *S3 {
		s, err := OpenS3(S3Config{Endpoint: u.Host, Insecure: true, Region: "us-east-1", AccessKey: "GKtest", SecretKey: "secret", Bucket: bucket, Prefix: "host"})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	ctx := context.Background()
	s := open("fresh")
	if _, err := s.List(ctx, ""); !errors.Is(err, ErrNoBucket) || !strings.Contains(err.Error(), "s3://fresh/host") {
		t.Fatalf("list of a missing bucket: %v", err)
	}
	if _, _, err := s.ListDir(ctx, ""); !errors.Is(err, ErrNoBucket) {
		t.Errorf("one level of a missing bucket: %v", err)
	}
	if err := s.MakeBucket(ctx); err != nil {
		t.Fatal(err)
	}
	if l, err := s.List(ctx, ""); err != nil || len(l) != 0 {
		t.Fatalf("list of the new bucket: %v, %v", l, err)
	}
	if err := s.Put(ctx, "meta", strings.NewReader("m"), 1); err != nil {
		t.Fatal(err)
	}
	err = open("refused").MakeBucket(ctx)
	for _, want := range []string{"refused", "GKtest", "Key is not allowed to create buckets"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("refused creation: %v, want it to mention %q", err, want)
		}
	}
	if strings.Contains(fmt.Sprint(err), "secret") {
		t.Errorf("the secret key in an error: %v", err)
	}
}

// cutWriter lets n bytes of a body through and then breaks the connection.
type cutWriter struct {
	http.ResponseWriter
	n int
}

func (w *cutWriter) Write(p []byte) (int, error) {
	if len(p) > w.n {
		w.ResponseWriter.Write(p[:w.n])
		w.ResponseWriter.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}
	w.n -= len(p)
	return w.ResponseWriter.Write(p)
}

// TestS3BodyResumed checks that a body whose connection breaks is read on
// from where it stopped, and that a body that never gets further fails
// with how far it got.
func TestS3BodyResumed(t *testing.T) {
	wait := resumeWait
	resumeWait = 0
	t.Cleanup(func() { resumeWait = wait })
	backend := s3mem.New()
	if err := backend.CreateBucket("test"); err != nil {
		t.Fatal(err)
	}
	fake := gofakes3.New(backend, gofakes3.WithLogger(gofakes3.DiscardLog())).Server()
	var mu sync.Mutex
	cuts, keep := 0, 0
	var ranges, told []string
	set := func(n, bytes int) {
		mu.Lock()
		cuts, keep, ranges, told = n, bytes, nil, nil
		mu.Unlock()
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		cut := r.Method == http.MethodGet && cuts > 0
		if cut {
			cuts--
		}
		if r.Method == http.MethodGet {
			ranges = append(ranges, r.Header.Get("Range"))
		}
		n := keep
		mu.Unlock()
		if cut {
			w = &cutWriter{w, n}
		}
		fake.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	s, err := OpenS3(S3Config{Endpoint: u.Host, Insecure: true, Region: "us-east-1", AccessKey: "key", SecretKey: "secret", Bucket: "test", Prefix: "r"})
	if err != nil {
		t.Fatal(err)
	}
	s.Retry = func(r Retry) {
		mu.Lock()
		told = append(told, r.String())
		mu.Unlock()
	}
	ctx := context.Background()
	data := make([]byte, 5000)
	for i := range data {
		data[i] = byte(i * 7)
	}
	if err := s.Put(ctx, "big", bytes.NewReader(data), int64(len(data))); err != nil {
		t.Fatal(err)
	}
	read := func(offset, length int64) ([]byte, error) {
		r, err := s.Get(ctx, "big", offset, length)
		if err != nil {
			return nil, err
		}
		defer r.Close()
		return io.ReadAll(r)
	}
	for _, c := range []struct {
		offset, length int64
		want           []byte
		ranges         string
	}{
		{0, -1, data, " bytes=1000- bytes=2000-"},
		{500, 3000, data[500:3500], "bytes=500-3499 bytes=1500-3499 bytes=2500-3499"},
		{100, -1, data[100:], "bytes=100- bytes=1100- bytes=2100-"},
	} {
		set(2, 1000)
		got, err := read(c.offset, c.length)
		if err != nil || !bytes.Equal(got, c.want) {
			t.Errorf("get at %d, %d bytes: %d bytes, %v; want the %d of the object", c.offset, c.length, len(got), err, len(c.want))
		}
		if strings.Join(ranges, " ") != c.ranges {
			t.Errorf("get at %d, %d bytes asked for %q, want %q", c.offset, c.length, ranges, c.ranges)
		}
		if len(told) != 2 || !strings.Contains(told[0], "GET s3://test/r/big: attempt 1 of 10 failed: after 1000 of") {
			t.Errorf("get at %d, %d bytes told %q", c.offset, c.length, told)
		}
	}
	// Breaks with bytes in between do not add up to a failure.
	set(12, 300)
	if got, err := read(0, -1); err != nil || !bytes.Equal(got, data) {
		t.Errorf("get cut 12 times: %d bytes, %v", len(got), err)
	}
	// A server that never sends a byte more: the error says how far it got.
	set(1000, 0)
	_, err = read(4500, -1)
	if err == nil || !strings.Contains(err.Error(), "s3://test/r/big: after 0 of 500 bytes") {
		t.Errorf("get never answered: %v", err)
	}
	if len(told) != attempts-1 || !strings.Contains(told[attempts-2], "attempt 9 of 10 failed") {
		t.Errorf("get never answered told %q", told)
	}
}
