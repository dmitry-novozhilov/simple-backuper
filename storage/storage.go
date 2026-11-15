// Package storage is the object storage behind a backup (spec, section 7):
// a flat namespace of objects under one prefix with the few operations the
// tool needs. S3 and its clones are the target; a local directory serves
// tests and experiments.
//
// Object names are relative paths with "/", such as "parts/<id>". Nothing
// here knows what the objects mean.
package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"sync/atomic"
)

// Object is an entry of a listing.
type Object struct {
	Name string
	Size int64
}

// ErrNotFound is wrapped by Get and Split when the object is missing.
var ErrNotFound = errors.New("object not found")

// Backend is what the commands need from a storage.
type Backend interface {
	// Put writes an object, replacing one of the same name. size is the
	// number of bytes r yields, or -1 if unknown in advance.
	Put(ctx context.Context, name string, r io.Reader, size int64) error
	// Get reads length bytes of an object from offset; length -1 means
	// up to the end. A missing object is ErrNotFound.
	Get(ctx context.Context, name string, offset, length int64) (io.ReadCloser, error)
	// Delete removes an object. A missing object is not an error.
	Delete(ctx context.Context, name string) error
	// List returns the objects whose names start with prefix, sorted by
	// name.
	List(ctx context.Context, prefix string) ([]Object, error)
	// Split copies the first offset bytes of src to dstA and the rest to
	// dstB without the data passing through the client. src stays.
	Split(ctx context.Context, src string, offset int64, dstA, dstB string) error
}

// ErrNoBucket is the error of a listing of an S3 storage whose bucket does
// not exist.
var ErrNoBucket = errors.New("the bucket does not exist")

// BucketMaker is a backend whose container may be missing: init creates
// it.
type BucketMaker interface {
	MakeBucket(ctx context.Context) error
}

// DirLister is a backend that lists one level of names, as S3 does with
// the delimiter "/": the objects right under prefix, which is "" or ends
// with "/", and the directories there, each as its prefix with the "/".
// A directory that holds nothing may come too, from a file system. A
// check lists by it what is outside the prefixes of parts.
type DirLister interface {
	ListDir(ctx context.Context, prefix string) (objects []Object, dirs []string, err error)
}

// Counter is a backend that counts the bytes it has sent: the content of
// objects put, again for each attempt. The progress display takes the
// send rate from it.
type Counter interface {
	Sent() int64
}

// counted counts what is read through it into n.
type counted struct {
	io.Reader
	n *atomic.Int64
}

func (c counted) Read(p []byte) (int, error) {
	k, err := c.Reader.Read(p)
	c.n.Add(int64(k))
	return k, err
}

// countedBody is counted for a request body, which must stay a closer.
type countedBody struct {
	counted
	io.Closer
}

// checkName rejects names that are not clean relative paths.
func checkName(name string) error {
	if name == "" || name == "." || name == ".." || path.Clean(name) != name ||
		strings.HasPrefix(name, "/") || strings.HasPrefix(name, "../") {
		return fmt.Errorf("storage: bad object name %q", name)
	}
	return nil
}

func notFound(name string) error {
	return fmt.Errorf("storage: %w: %s", ErrNotFound, name)
}
