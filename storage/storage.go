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
